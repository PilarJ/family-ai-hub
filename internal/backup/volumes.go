package backup

// Data of local apps: a sibling archive of the database backup, under the same
// key. Each directory of the source is one app's volume, "<id>--<slug>". What is
// inside was written by the app and is not trusted: links are stored as links,
// and everything is read and written through os.Root, so none leads outside.

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"filippo.io/age"

	"familyhub/internal/i18n"
)

var volumeName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}--[a-z][a-z0-9]{0,23}$`)

// What an app can make of names alone is limited too: a chain of directories or
// millions of empty files would stall the backup and fill the disk.
var (
	maxDepth   = 64     // names below the volume
	maxEntries = 200000 // of one volume
)

var errTooBig = errors.New(i18n.T("svazek aplikace je větší, než je dovoleno"))

// Skipped is a volume the archive does not hold: "limit" for too big, "error"
// for one that could not be read whole.
type Skipped struct{ Volume, Why string }

// leftOut records a Skipped in the archive, as "skipped/<volume>".
const leftOut = "skipped"

// PackVolumes writes the volumes under from into an encrypted archive. A volume
// with more than limit bytes (0 means no limit; names and headers count), too
// deep or with too many entries, or one that cannot be read is
// left out, recorded in the archive and returned: one app never costs the
// others their backup.
func PackVolumes(recipient, out, from string, limit int64) (skipped []Skipped, err error) {
	to, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		return nil, errors.New(i18n.T("neplatný veřejný klíč příjemce (očekává se age1...)"))
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(out), ".backup-*")
	if err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	defer tmp.Close()
	enc, err := age.Encrypt(tmp, to)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(enc)
	for _, e := range entries {
		if !e.IsDir() || !volumeName.MatchString(e.Name()) {
			return nil, fmt.Errorf(i18n.T("%q není svazek aplikace"), e.Name())
		}
		why, part := readVolume(filepath.Join(from, e.Name()), e.Name(), filepath.Dir(out), limit)
		if why != "" {
			skipped = append(skipped, Skipped{e.Name(), why})
			h := &tar.Header{Typeflag: tar.TypeReg, Name: leftOut + "/" + e.Name(), Mode: 0o600, Size: int64(len(why))}
			if err = tw.WriteHeader(h); err == nil {
				_, err = io.WriteString(tw, why)
			}
		} else {
			err = part.appendTo(tw)
		}
		if err != nil {
			return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
		}
	}
	if err := errors.Join(tw.Close(), enc.Close(), tmp.Chmod(0o600), syncFile(tmp), tmp.Close()); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	if err := os.Rename(tmp.Name(), out); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	return skipped, nil
}

// volumePart is one volume packed into a file of its own, under a key that
// exists only in memory. Only a complete one goes into the archive.
type volumePart struct {
	file *os.File
	key  *age.X25519Identity
}

func readVolume(dir, name, tmpDir string, limit int64) (why string, part *volumePart) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "error", nil
	}
	defer root.Close()
	part, err = packPart(root, name, tmpDir, limit)
	switch {
	case errors.Is(err, errTooBig):
		return "limit", nil
	case err != nil:
		return "error", nil
	}
	return "", part
}

func packPart(root *os.Root, name, tmpDir string, limit int64) (part *volumePart, err error) {
	key, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(tmpDir, ".backup-*")
	if err != nil {
		return nil, err
	}
	// Unlinked at once: nothing is left behind however the program ends.
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	enc, err := age.Encrypt(f, key.Recipient())
	if err == nil {
		tw := tar.NewWriter(enc)
		err = packVolume(tw, root, name, limit)
		if err == nil {
			err = errors.Join(tw.Close(), enc.Close())
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &volumePart{f, key}, nil
}

func (p *volumePart) appendTo(tw *tar.Writer) error {
	defer p.file.Close()
	if _, err := p.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	plain, err := age.Decrypt(p.file, p.key)
	if err != nil {
		return err
	}
	tr := tar.NewReader(plain)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
}

// walk visits everything under top. It uses the methods of os.Root and not
// root.FS(), which refuses names that are not UTF-8, and a handle of each
// directory, so that no step costs more for being deep. It stops at the first
// sign of too much.
func walk(top *os.Root, visit func(dir *os.Root, base, p string, info fs.FileInfo) error) error {
	entries := 0
	var down func(dir *os.Root, base, p string, depth int) error
	down = func(dir *os.Root, base, p string, depth int) error {
		info, err := dir.Lstat(base)
		if err != nil {
			return err
		}
		if err := visit(dir, base, p, info); err != nil || !info.IsDir() {
			return err
		}
		sub, err := dir.OpenRoot(base)
		if err != nil {
			return err
		}
		defer sub.Close()
		names, err := dirNames(sub, maxEntries-entries)
		if err != nil {
			return err
		}
		if len(names) > 0 && depth >= maxDepth {
			return errTooBig
		}
		entries += len(names)
		for _, name := range names {
			if err := down(sub, name, path.Join(p, name), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return down(top, ".", ".", 0)
}

// dirNames lists a directory, at most so many names.
func dirNames(dir *os.Root, atMost int) ([]string, error) {
	d, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	var names []string
	for {
		batch, err := d.Readdirnames(1000)
		if names = append(names, batch...); len(names) > atMost {
			return nil, errTooBig
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(names)
	return names, nil
}

// headerSize is what one entry costs beside its names and content.
const headerSize = 512

// packVolume stores directories, plain files and links; sockets, pipes and
// devices are not data. It gives up as soon as the limit is passed.
func packVolume(tw *tar.Writer, root *os.Root, name string, limit int64) error {
	var total int64
	return walk(root, func(dir *os.Root, base, p string, info fs.FileInfo) error {
		link := ""
		var err error
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if link, err = dir.Readlink(base); err != nil {
				return err
			}
		case !info.IsDir() && !info.Mode().IsRegular():
			return nil
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = path.Join(name, p)
		if info.IsDir() {
			h.Name += "/"
		}
		h.Uname, h.Gname = "", ""
		total += headerSize + int64(len(h.Name)+len(link))
		if info.Mode().IsRegular() {
			total += h.Size
		}
		if limit > 0 && total > limit {
			return errTooBig
		}
		if !info.Mode().IsRegular() {
			return tw.WriteHeader(h)
		}
		// Opened before the header: an unreadable file leaves no half entry.
		f, err := dir.OpenFile(base, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		// No more than was counted, however the file grows meanwhile.
		_, err = io.CopyN(tw, f, h.Size)
		return err
	})
}

// eachEntry decrypts an archive and calls do for every entry. The end of the
// encrypted stream is checked, so a cut file does not pass. It returns the
// volumes recorded as left out.
func eachEntry(identityFile, in string, do func(volume, rest string, h *tar.Header, body io.Reader) error) (missing []Skipped, err error) {
	key, err := os.Open(identityFile)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	identities, err := age.ParseIdentities(key)
	if err != nil {
		return nil, errors.New(i18n.T("obnovovací klíč nelze přečíst"))
	}
	f, err := os.Open(in)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	plain, err := age.Decrypt(f, identities...)
	if err != nil {
		return nil, errors.New(i18n.T("zálohu dat aplikací nelze otevřít: jiný klíč nebo poškozený soubor"))
	}
	tr := tar.NewReader(plain)
	entries := map[string]int{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf(i18n.T("záloha dat aplikací je poškozená: %w"), err)
		}
		volume, rest, _ := strings.Cut(strings.TrimSuffix(h.Name, "/"), "/")
		if rest == "" {
			rest = "."
		}
		if volume == leftOut && volumeName.MatchString(rest) && h.Typeflag == tar.TypeReg {
			why, err := io.ReadAll(io.LimitReader(tr, 16))
			if err != nil || string(why) != "limit" && string(why) != "error" {
				return nil, fmt.Errorf(i18n.T("záloha dat aplikací obsahuje neplatný záznam %q"), h.Name)
			}
			missing = append(missing, Skipped{rest, string(why)})
			continue
		}
		if !volumeName.MatchString(volume) || !filepath.IsLocal(rest) {
			return nil, fmt.Errorf(i18n.T("záloha dat aplikací obsahuje neplatné jméno %q"), h.Name)
		}
		if entries[volume]++; entries[volume] > maxEntries+1 || rest != "." && strings.Count(rest, "/") >= maxDepth {
			return nil, fmt.Errorf(i18n.T("záloha dat aplikací obsahuje u svazku %s víc položek nebo úrovní, než je dovoleno"), volume)
		}
		if err := do(volume, rest, h, tr); err != nil {
			return nil, err
		}
	}
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return nil, fmt.Errorf(i18n.T("záloha dat aplikací je poškozená: %w"), err)
	}
	return missing, nil
}

// VolumeNames reads the whole archive and returns the apps it holds.
func VolumeNames(identityFile, in string) ([]string, error) {
	var names []string
	_, err := eachEntry(identityFile, in, func(volume, _ string, _ *tar.Header, body io.Reader) error {
		if !slices.Contains(names, volume) {
			names = append(names, volume)
		}
		_, err := io.Copy(io.Discard, body)
		return err
	})
	return names, err
}

// VolumesMissing returns what the archive was written without.
func VolumesMissing(identityFile, in string) ([]Skipped, error) {
	return eachEntry(identityFile, in, func(_, _ string, _ *tar.Header, body io.Reader) error {
		_, err := io.Copy(io.Discard, body)
		return err
	})
}

// The data of a restore are unpacked beside the old content and take its place
// only when the restore is certain, in steps that can be repeated.
const (
	stagedDir = ".familyhub-restore" // unpacked, not yet in place
	newDir    = ".familyhub-new"     // being moved into place
	oldDir    = ".familyhub-old"     // what it replaces
)

func reserved(name string) bool { return name == stagedDir || name == newDir || name == oldDir }

// UnpackVolumes unpacks the archive's content beside that of the volumes under
// to, of all of them or of those named in only. SwitchVolumes puts it in place.
func UnpackVolumes(identityFile, in, to string, only ...string) error {
	names, err := VolumeNames(identityFile, in)
	if err != nil {
		return err
	}
	if len(only) > 0 {
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(only, n) })
	}
	// All are asked first: a refusal leaves every volume as it was.
	for _, name := range names {
		if err := unfinished(filepath.Join(to, name)); err != nil {
			return fmt.Errorf(i18n.T("svazek aplikace %s: %w"), name, err)
		}
	}
	roots := map[string]*os.Root{}
	defer func() {
		for _, r := range roots {
			r.Close()
		}
	}()
	for _, name := range names {
		root, err := stage(filepath.Join(to, name))
		if err != nil {
			return fmt.Errorf(i18n.T("svazek aplikace %s: %w"), name, err)
		}
		roots[name] = root
	}
	_, err = eachEntry(identityFile, in, func(volume, rest string, h *tar.Header, body io.Reader) error {
		first, _, _ := strings.Cut(rest, "/")
		if roots[volume] == nil || reserved(first) {
			return nil // not asked for, or a name of the steps here
		}
		return unpackEntry(roots[volume], rest, h, body)
	})
	return err
}

// unfinished refuses a volume that holds content not yet in its place: it may be
// all there is of an earlier restore's data.
func unfinished(volume string) error {
	for _, name := range []string{stagedDir, newDir} {
		_, err := os.Lstat(filepath.Join(volume, name))
		if err == nil {
			return errors.New(i18n.T("předchozí přepnutí dat není dokončené"))
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// stage opens an empty directory for the new content of one volume. A caller
// that has no switch pending discards first (DiscardVolumes); what a finished
// one could not delete goes.
func stage(volume string) (*os.Root, error) {
	if err := unfinished(volume); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := errors.Join(root.RemoveAll(oldDir),
		root.Mkdir(stagedDir, 0o700)); err != nil {
		return nil, err
	}
	return root.OpenRoot(stagedDir)
}

// eachVolume runs do on every volume mounted under to.
func eachVolume(to string, do func(root *os.Root) error) error {
	entries, err := os.ReadDir(to)
	if err != nil {
		return err
	}
	for _, e := range entries {
		root, err := os.OpenRoot(filepath.Join(to, e.Name()))
		if err != nil {
			return err
		}
		err = do(root)
		if err := errors.Join(err, root.Close()); err != nil {
			return fmt.Errorf(i18n.T("svazek aplikace %s: %w"), e.Name(), err)
		}
	}
	return nil
}

// DiscardVolumes drops what UnpackVolumes staged, and what an app left under the
// names of the steps. Never for volumes a switch is pending on.
func DiscardVolumes(to string) error {
	return eachVolume(to, func(root *os.Root) error {
		return errors.Join(root.RemoveAll(stagedDir), root.RemoveAll(newDir))
	})
}

// SwitchVolumes puts the staged content in place of the old one. Cut off
// anywhere, it is finished by calling it again.
func SwitchVolumes(to string) error {
	return eachVolume(to, switchVolume)
}

func switchVolume(root *os.Root) error {
	// Only "no such entry" counts as absent: taken for absent, the next step
	// would delete what it replaces.
	there := func(name string) (bool, error) {
		_, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	staged, err := there(stagedDir)
	if err != nil {
		return err
	}
	if staged {
		// The old content aside first; only then does the new one start to move.
		if err := root.Mkdir(oldDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		names, err := dirNames(root, math.MaxInt)
		if err != nil {
			return err
		}
		for _, name := range names {
			if !reserved(name) {
				if err := root.Rename(name, oldDir+"/"+name); err != nil {
					return err
				}
			}
		}
		if err := root.Rename(stagedDir, newDir); err != nil {
			return err
		}
	}
	moving, err := there(newDir)
	if err != nil {
		return err
	}
	if moving {
		staged, err := root.OpenRoot(newDir)
		if err != nil {
			return err
		}
		defer staged.Close()
		names, err := dirNames(staged, math.MaxInt)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := root.Rename(newDir+"/"+name, name); err != nil {
				return err
			}
		}
		// The volume itself takes the owner and mode the archive had for it.
		info, err := root.Lstat(newDir)
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if err := root.Lchown(".", int(st.Uid), int(st.Gid)); err != nil && os.Geteuid() == 0 {
				return err
			}
		}
		if err := errors.Join(root.Chmod(".", info.Mode().Perm()), root.Remove(newDir)); err != nil {
			return err
		}
	}
	return root.RemoveAll(oldDir)
}

func unpackEntry(root *os.Root, name string, h *tar.Header, body io.Reader) error {
	mode := fs.FileMode(h.Mode).Perm()
	switch h.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(name, 0o700); err != nil {
			return err
		}
	case tar.TypeSymlink:
		if err := root.Symlink(h.Linkname, name); err != nil {
			return err
		}
	case tar.TypeReg:
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, body)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	default:
		return fmt.Errorf(i18n.T("záloha dat aplikací obsahuje nepodporovanou položku %q"), name)
	}
	// The owner matters: the app runs as its own user. Only root may set another.
	if err := root.Lchown(name, h.Uid, h.Gid); err != nil && os.Geteuid() == 0 {
		return err
	}
	if h.Typeflag == tar.TypeSymlink {
		return nil
	}
	return root.Chmod(name, mode)
}
