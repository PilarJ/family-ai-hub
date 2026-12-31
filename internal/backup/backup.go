// Package backup writes and restores encrypted, verifiable backups: a database
// dump taken in one snapshot plus configuration files, sealed with age. The
// recovery key is never part of the backup.
package backup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"filippo.io/age"
	"github.com/jackc/pgx/v5"

	"familyhub/internal/i18n"
)

const (
	// 2 since release 1.3.0: 1.2.0 accepts format 1 alone, and its ./hub would
	// restore a newer backup without carrying over what was revoked since it.
	formatVersion = 2
	manifestName  = "manifest.json"
	dumpName      = "db.dump"
	filesPrefix   = "files/"
	maxManifest   = 1 << 20
	maxInclude    = 64 << 20
	maxSetting    = 1 << 20
)

var (
	ErrWrongKey = errors.New(i18n.T("obnovovací klíč k této záloze nepatří (nebo je poškozená hlavička souboru)"))
	ErrDamaged  = errors.New(i18n.T("soubor zálohy je poškozený, neúplný nebo pozměněný (neprošel kontrolou integrity)"))
	ErrNotEmpty = errors.New(i18n.T("cílová databáze není prázdná; obnova je možná jen do nové prázdné databáze"))
	ErrMismatch = errors.New(i18n.T("obnovená data nesouhlasí s manifestem zálohy"))
	ErrNoSpace  = errors.New(i18n.T("při rozbalování zálohy došlo místo na disku (nebo v dočasném úložišti); záloha tím poškozená není, uvolněte místo a obnovu opakujte"))
)

// digested tables carry user content; their rows are compared one by one.
// The manifest of a backup by release 1.2.0 names these two alone. Tables added
// later go to Manifest.ExtraDigests.
var digested, extraDigested = []string{"memories", "attachments"}, []string{"objects", "files"}

type Manifest struct {
	FormatVersion  int               `json:"format_version"`
	AppVersion     string            `json:"app_version"`
	SchemaVersion  int               `json:"schema_version"`
	CreatedAt      time.Time         `json:"created_at"`
	InstallationID string            `json:"installation_id"`
	Tables         map[string]int64  `json:"tables"`
	Digests        map[string]string `json:"digests"`
	ExtraDigests   map[string]string `json:"extra_digests,omitempty"`
	Members        []Member          `json:"members"`
	// Settings files the application left in a state that cannot be taken.
	Skipped []string `json:"skipped,omitempty"`
}

type Member struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Include is an extra file stored under files/<Name>.
type Include struct{ Name, Path string }

type CreateOptions struct {
	DatabaseURL string // schema owner
	Recipient   string // age1...
	Out         string
	AppVersion  string
	Includes    []Include
}

type RestoreOptions struct {
	Identity    string // path of the recovery key file
	In          string
	DatabaseURL string
	FilesOut    string // optional; included files are written here
}

type Report struct {
	Tables    map[string]int64 `json:"tables"`
	CountsOK  bool             `json:"counts_ok"`
	DigestsOK bool             `json:"digests_ok"`
	Files     int              `json:"files"`
}

// Keygen writes a new recovery key (never overwriting one) and returns the
// public recipient used for creating backups.
func Keygen(out string) (string, error) {
	key, err := age.GenerateX25519Identity()
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf(i18n.T("klíč nelze zapsat: %w"), err)
	}
	_, err = fmt.Fprintf(f, "# created: %s\n# public key: %s\n%s\n", time.Now().UTC().Format(time.RFC3339), key.Recipient(), key)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return "", fmt.Errorf(i18n.T("klíč nelze zapsat: %w"), err)
	}
	return key.Recipient().String(), nil
}

// syncFile flushes a file or directory to disk; tests make it fail.
var syncFile = (*os.File).Sync

// Create writes the backup atomically: Out appears only complete and on disk.
func Create(ctx context.Context, o CreateOptions) (*Manifest, error) {
	recipient, err := age.ParseX25519Recipient(o.Recipient)
	if err != nil {
		return nil, errors.New(i18n.T("neplatný veřejný klíč příjemce (očekává se age1...)"))
	}
	if o.Out == "" {
		return nil, errors.New(i18n.T("chybí výstupní soubor"))
	}
	files, members, skipped, err := readIncludes(o.Includes)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "hub-backup-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	dump := filepath.Join(work, dumpName)
	m, err := dumpDatabase(ctx, o.DatabaseURL, work, dump)
	if err != nil {
		return nil, err
	}
	m.AppVersion, m.Skipped = o.AppVersion, skipped
	dm, err := hashFile(dump)
	if err != nil {
		return nil, err
	}
	m.Members = append([]Member{dm}, members...)

	tmp, err := os.CreateTemp(filepath.Dir(o.Out), ".backup-*")
	if err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	defer tmp.Close()
	// The recovery key is not here, so the archive is also encrypted for a key
	// that exists only during this call and read back with it: what the reader
	// would refuse never gets the final name, and nothing is pruned in its favour.
	check, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	if err := writeArchive(tmp, recipient, m, dump, files, check.Recipient()); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	// Each step counts only if the ones before it succeeded: a file that is not
	// known to be on disk must not appear under the final name.
	if err := errors.Join(tmp.Chmod(0o600), syncFile(tmp), tmp.Close()); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	if _, _, err := readArchive([]age.Identity{check}, tmp.Name(), ""); err != nil {
		return nil, fmt.Errorf(i18n.T("hotovou zálohu nelze přečíst, nepoužije se: %w"), err)
	}
	dir, err := os.Open(filepath.Dir(o.Out))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := os.Rename(tmp.Name(), o.Out); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), err)
	}
	if err := syncFile(dir); err != nil {
		return nil, fmt.Errorf(i18n.T("zálohu nelze zapsat: %w"), errors.Join(err, os.Remove(o.Out)))
	}
	return m, nil
}

var includeName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*|/\.[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)

func validName(n string) bool { return includeName.MatchString(n) && filepath.IsLocal(n) }

// readIncludes reads the extra files. Those of settings/ are written by a
// service: one that cannot be taken is left out and named, it never stops the
// backup. Every other file is the host's own and has to be there.
func readIncludes(in []Include) (map[string][]byte, []Member, []string, error) {
	files := map[string][]byte{}
	var members []Member
	var skipped []string
	seen := map[string]bool{}
	for _, i := range in {
		name := filesPrefix + i.Name
		if !validName(i.Name) {
			return nil, nil, nil, fmt.Errorf(i18n.T("neplatné jméno přiloženého souboru %q"), i.Name)
		}
		if seen[name] {
			return nil, nil, nil, fmt.Errorf(i18n.T("soubor %q je uveden dvakrát"), i.Name)
		}
		seen[name] = true
		var raw []byte
		if strings.HasPrefix(i.Name, "settings/") {
			var err error
			if raw, err = readPlain(i.Path); err != nil {
				skipped = append(skipped, i.Name)
				continue
			}
		} else {
			st, err := os.Stat(i.Path)
			if err != nil || !st.Mode().IsRegular() || st.Size() > maxInclude {
				return nil, nil, nil, fmt.Errorf(i18n.T("soubor %q nelze přiložit (chybí, není běžný soubor nebo je větší než 64 MiB)"), i.Name)
			}
			if raw, err = os.ReadFile(i.Path); err != nil {
				return nil, nil, nil, fmt.Errorf(i18n.T("soubor %q nelze přečíst"), i.Name)
			}
		}
		sum := sha256.Sum256(raw)
		files[name] = raw
		members = append(members, Member{name, int64(len(raw)), hex.EncodeToString(sum[:])})
	}
	return files, members, skipped, nil
}

// readPlain reads a file of a directory that a service can write: a link there,
// also one swapped in after the check above, must not bring another file in.
func readPlain(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !st.Mode().IsRegular() || (ok && sys.Nlink != 1) {
		return nil, errors.New(i18n.T("není obyčejný soubor"))
	}
	// The limit the services and ./hub read a setting with.
	raw, err := io.ReadAll(io.LimitReader(f, maxSetting+1))
	if err == nil && len(raw) > maxSetting {
		err = errors.New(i18n.T("je větší než 1 MiB"))
	}
	return raw, err
}

func hashFile(path string) (Member, error) {
	f, err := os.Open(path)
	if err != nil {
		return Member{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return Member{dumpName, n, hex.EncodeToString(h.Sum(nil))}, err
}

func writeArchive(w io.Writer, to age.Recipient, m *Manifest, dump string, files map[string][]byte, also ...age.Recipient) error {
	enc, err := age.Encrypt(w, append([]age.Recipient{to}, also...)...)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(enc)
	header := func(name string, size int64) error {
		return tw.WriteHeader(&tar.Header{Name: name, Size: size, Mode: 0o600, ModTime: m.CreatedAt, Typeflag: tar.TypeReg})
	}
	manifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := header(manifestName, int64(len(manifest))); err != nil {
		return err
	}
	if _, err := tw.Write(manifest); err != nil {
		return err
	}
	for _, mem := range m.Members {
		if err := header(mem.Name, mem.Size); err != nil {
			return err
		}
		if mem.Name != dumpName {
			if _, err := tw.Write(files[mem.Name]); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(dump)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), enc.Close())
}

// Verify decrypts the backup and checks every hash. It needs no database.
func Verify(identityFile, in string) (*Manifest, error) {
	m, _, err := open(identityFile, in, "")
	return m, err
}

// createMember opens the file a member is unpacked into; tests make it fail.
var createMember = func(path string) (io.WriteCloser, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func open(identityFile, in, dir string) (*Manifest, map[string]string, error) {
	kf, err := os.Open(identityFile)
	if err != nil {
		return nil, nil, fmt.Errorf(i18n.T("obnovovací klíč nelze otevřít: %w"), err)
	}
	defer kf.Close()
	ids, err := age.ParseIdentities(kf)
	if err != nil {
		return nil, nil, errors.New(i18n.T("soubor neobsahuje platný obnovovací klíč")) // the parse error may quote the key
	}
	return readArchive(ids, in, dir)
}

// readArchive reads the whole archive. With a non-empty dir the members are
// extracted there under generated names, returned as member name -> path.
func readArchive(ids []age.Identity, in, dir string) (*Manifest, map[string]string, error) {
	f, err := os.Open(in)
	if err != nil {
		return nil, nil, fmt.Errorf(i18n.T("zálohu nelze otevřít: %w"), err)
	}
	defer f.Close()
	plain, err := age.Decrypt(f, ids...)
	if err != nil {
		var noMatch *age.NoIdentityMatchError
		if errors.As(err, &noMatch) {
			return nil, nil, ErrWrongKey
		}
		return nil, nil, ErrDamaged
	}

	tr := tar.NewReader(plain)
	h, err := tr.Next()
	if err != nil || h.Name != manifestName || h.Size > maxManifest {
		return nil, nil, ErrDamaged
	}
	var m Manifest
	if err := json.NewDecoder(tr).Decode(&m); err != nil {
		return nil, nil, ErrDamaged
	}
	if m.FormatVersion < 1 || m.FormatVersion > formatVersion {
		return nil, nil, fmt.Errorf(i18n.T("nepodporovaná verze formátu zálohy %d"), m.FormatVersion)
	}
	expected := map[string]Member{}
	for _, mem := range m.Members {
		if name, isFile := strings.CutPrefix(mem.Name, filesPrefix); mem.Name != dumpName && (!isFile || !validName(name)) {
			return nil, nil, ErrDamaged
		}
		expected[mem.Name] = mem
	}
	if _, ok := expected[dumpName]; !ok || len(expected) != len(m.Members) {
		return nil, nil, ErrDamaged
	}

	paths := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, ErrDamaged
		}
		mem, ok := expected[h.Name]
		if !ok || h.Typeflag != tar.TypeReg {
			return nil, nil, ErrDamaged
		}
		delete(expected, h.Name)
		sum := sha256.New()
		var dst io.Writer = sum
		var out io.WriteCloser
		if dir != "" {
			path := filepath.Join(dir, fmt.Sprintf("m%d", len(paths)))
			out, err = createMember(path)
			if err != nil {
				return nil, nil, err
			}
			paths[h.Name] = path
			dst = io.MultiWriter(sum, out)
		}
		n, err := io.Copy(dst, tr)
		if out != nil {
			if cerr := out.Close(); err == nil && cerr != nil {
				return nil, nil, cerr
			}
		}
		if noSpace(err) {
			return nil, nil, err
		}
		if err != nil || n != mem.Size || hex.EncodeToString(sum.Sum(nil)) != mem.SHA256 {
			return nil, nil, ErrDamaged
		}
	}
	// age authenticates the end of the stream only when it is read to the end.
	if _, err := io.Copy(io.Discard, plain); err != nil || len(expected) != 0 {
		return nil, nil, ErrDamaged
	}
	return &m, paths, nil
}

// Restore loads a backup into an empty database. Integrity is checked before
// the database is touched; counts and digests are compared afterwards.
func Restore(ctx context.Context, o RestoreOptions) (*Report, error) {
	r, err := restore(ctx, o)
	if noSpace(err) {
		err = ErrNoSpace // the original error names temporary files
	}
	return r, err
}

func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func restore(ctx context.Context, o RestoreOptions) (*Report, error) {
	work, err := os.MkdirTemp("", "hub-restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	m, paths, err := open(o.Identity, o.In, work)
	if err != nil {
		return nil, err
	}

	targets := map[string]string{} // destination -> extracted file
	if o.FilesOut != "" {
		for name, src := range paths {
			if rel, ok := strings.CutPrefix(name, filesPrefix); ok {
				dst := filepath.Join(o.FilesOut, rel)
				if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf(i18n.T("cílový soubor %q už existuje"), dst)
				}
				targets[dst] = src
			}
		}
	}

	conn, err := connect(ctx, o.DatabaseURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var relations int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'`).Scan(&relations); err != nil {
		return nil, fmt.Errorf(i18n.T("cílovou databázi nelze zkontrolovat: %w"), err)
	}
	if relations != 0 {
		return nil, ErrNotEmpty
	}
	if err := restoreDump(ctx, o.DatabaseURL, work, paths[dumpName]); err != nil {
		return nil, err
	}

	tables, digests, err := inventory(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("obnovená data nelze zkontrolovat: %w"), err)
	}
	for dst, src := range targets {
		if err := copyNew(dst, src); err != nil {
			return nil, fmt.Errorf(i18n.T("soubor %q nelze obnovit: %w"), dst, err)
		}
	}
	r := &Report{Tables: tables, Files: len(targets),
		CountsOK: maps.Equal(tables, m.Tables), DigestsOK: digestsMatch(digests, m)}
	if !r.CountsOK || !r.DigestsOK {
		return r, ErrMismatch
	}
	return r, nil
}

func copyNew(dst, src string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Sync(), out.Close())
}

// digestsMatch checks everything the manifest declares, and that it declares the
// tables every release digests.
func digestsMatch(have map[string]string, m *Manifest) bool {
	for _, name := range digested {
		if have[name] != m.Digests[name] {
			return false
		}
	}
	for _, declared := range []map[string]string{m.Digests, m.ExtraDigests} {
		for name, want := range declared {
			if got, ok := have[name]; !ok || got != want {
				return false
			}
		}
	}
	return true
}

// inventory counts every public table and digests the content tables.
func inventory(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}) (map[string]int64, map[string]string, error) {
	rows, err := db.Query(ctx, `SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r','p') ORDER BY 1`)
	if err != nil {
		return nil, nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, nil, err
	}
	tables, digests := map[string]int64{}, map[string]string{}
	for _, name := range names {
		var n int64
		if err := db.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{"public", name}.Sanitize()).Scan(&n); err != nil {
			return nil, nil, err
		}
		tables[name] = n
	}
	for _, name := range slices.Concat(digested, extraDigested) {
		if _, ok := tables[name]; !ok {
			continue
		}
		rows, err := db.Query(ctx, "SELECT row_to_json(t)::text FROM "+pgx.Identifier{"public", name}.Sanitize()+" t ORDER BY id")
		if err != nil {
			return nil, nil, err
		}
		h := sha256.New()
		var row string
		if _, err := pgx.ForEachRow(rows, []any{&row}, func() error {
			_, err := io.WriteString(h, row+"\n")
			return err
		}); err != nil {
			return nil, nil, err
		}
		digests[name] = hex.EncodeToString(h.Sum(nil))
	}
	return tables, digests, nil
}
