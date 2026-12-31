package studio

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"familyhub/internal/i18n"
)

// work_dir belongs to the owner and may hold anything. The worker creates its
// copies only inside one subdirectory that carries its marker, and deletes only
// copies that record the same installation ID and that nobody is using.
const (
	runsDirName = "familyhub-studio-runs"
	markerName  = ".familyhub-studio" // installation ID, in the runs directory
	recordName  = ".familyhub-run"    // the same ID, in every copy
	runPrefix   = "run-"
)

var errForeignRunsDir = errors.New(i18n.T("podadresář ") + runsDirName + i18n.T(" ve work_dir nevytvořil tento worker (chybí značka, odkaz nebo cizí vlastník); zvolte jiný work_dir"))

// ownedInfo is Lstat limited to our own directories or regular files, so a
// symlink or somebody else's entry never qualifies.
func ownedInfo(path string, dir bool) (fs.FileInfo, bool) {
	st, err := os.Lstat(path)
	if err != nil || (dir && !st.IsDir()) || (!dir && !st.Mode().IsRegular()) {
		return nil, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	return st, ok && int(sys.Uid) == os.Getuid()
}

func readID(path string) (string, bool) {
	if _, ok := ownedInfo(path, false); !ok {
		return "", false
	}
	raw, err := os.ReadFile(path)
	id := strings.TrimSpace(string(raw))
	return id, err == nil && len(id) >= 16
}

// runsDir returns the directory for the copies and the installation ID,
// creating both on first use. A non-empty directory without the marker is left
// alone and refused.
func runsDir(workDir string) (dir, id string, err error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", "", err
	}
	dir = filepath.Join(workDir, runsDirName)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", "", err
	}
	if _, ok := ownedInfo(dir, true); !ok {
		return "", "", errForeignRunsDir
	}
	marker := filepath.Join(dir, markerName)
	if _, err := os.Lstat(marker); errors.Is(err, fs.ErrNotExist) {
		if err := claim(dir, marker); err != nil {
			return "", "", err
		}
	}
	id, ok := readID(marker)
	if !ok {
		return "", "", errForeignRunsDir
	}
	return dir, id, nil
}

// claim writes the marker into an empty directory. Linking a finished temporary
// file makes concurrent claims agree on one ID.
func claim(dir, marker string) error {
	const tmpPrefix = markerName + ".tmp-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		// Another instance may have just claimed it.
		if e.Name() != markerName && !strings.HasPrefix(e.Name(), tmpPrefix) {
			if _, err := os.Lstat(marker); err == nil {
				return nil
			}
			return errForeignRunsDir
		}
	}
	tmp, err := os.CreateTemp(dir, tmpPrefix)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.WriteString(tmp, rand.Text()+"\n")
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), marker); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// lockRecord takes the exclusive lock that marks a copy as in use. The kernel
// drops it when the process dies, however it dies.
func lockRecord(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// removeRun deletes one copy. The record goes last, so an interrupted removal
// can be finished later.
func removeRun(root string) {
	// Tools such as the Go module cache leave read-only directories behind.
	// WalkDir does not follow symlinks.
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() != recordName {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return
			}
		}
	}
	_ = os.Remove(filepath.Join(root, recordName))
	_ = os.Remove(root)
}

// removeStale deletes copies left by a killed process.
func (s *Studio) removeStale(age time.Duration) error {
	dir, id, err := runsDir(s.cfg.WorkDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		root := filepath.Join(dir, e.Name())
		record := filepath.Join(root, recordName)
		if !strings.HasPrefix(e.Name(), runPrefix) {
			continue
		}
		if _, ok := ownedInfo(root, true); !ok {
			continue
		}
		if got, ok := readID(record); !ok || got != id {
			continue
		}
		info, ok := ownedInfo(record, false)
		if !ok || time.Since(info.ModTime()) <= age {
			continue
		}
		lock, err := lockRecord(record)
		if err != nil {
			continue // in use
		}
		removeRun(root)
		lock.Close()
	}
	return nil
}
