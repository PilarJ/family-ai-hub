package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"filippo.io/age"
)

type fullDisk struct{ path string }

func (f fullDisk) Write([]byte) (int, error) {
	return 0, &os.PathError{Op: "write", Path: f.path, Err: syscall.ENOSPC}
}
func (fullDisk) Close() error { return nil }

// A full disk must not be reported as a damaged backup: the owner of a lost
// computer would throw a good one away. No database is needed, the backup is
// unpacked before it is touched.
func TestRestoreReportsFullDisk(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.txt")
	recipient, err := Keygen(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	to, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(dir, dumpName)
	if err := os.WriteFile(dump, []byte("secret row content"), 0o600); err != nil {
		t.Fatal(err)
	}
	member, err := hashFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "b.age")
	f, err := os.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeArchive(f, to, &Manifest{FormatVersion: formatVersion, Members: []Member{member}}, dump, nil); err != nil {
		t.Fatal(err)
	}
	f.Close()

	original := createMember
	t.Cleanup(func() { createMember = original })
	for name, create := range map[string]func(string) (io.WriteCloser, error){
		"create": func(p string) (io.WriteCloser, error) {
			return nil, &os.PathError{Op: "open", Path: p, Err: syscall.ENOSPC}
		},
		"write": func(p string) (io.WriteCloser, error) { return fullDisk{p}, nil },
		"quota": func(p string) (io.WriteCloser, error) {
			return nil, &os.PathError{Op: "open", Path: p, Err: syscall.EDQUOT}
		},
	} {
		createMember = create
		_, err := Restore(context.Background(), RestoreOptions{Identity: keyPath, In: in})
		if !errors.Is(err, ErrNoSpace) || errors.Is(err, ErrDamaged) {
			t.Errorf("%s: got %v, want ErrNoSpace", name, err)
			continue
		}
		if msg := err.Error(); strings.Contains(msg, "/") || strings.Contains(msg, "secret row") {
			t.Errorf("%s: message leaks a path or content: %s", name, msg)
		}
	}
}
