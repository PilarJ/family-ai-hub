package backup

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
)

// Release 1.2.0 reads format 1 only, in "verify" before it touches anything.
// Its scripts carry nothing revoked since the backup over calendar sign-ins,
// published screens or phones, so what this release writes it must refuse; what
// it wrote itself this release still reads.
func TestFormatKeepsNewerBackupsFromRelease12(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key.txt")
	recipient, err := Keygen(key)
	if err != nil {
		t.Fatal(err)
	}
	to, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(dir, dumpName)
	if err := os.WriteFile(dump, []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}
	member, err := hashFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(format int) error {
		in := filepath.Join(t.TempDir(), "b.age")
		f, err := os.Create(in)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := writeArchive(f, to, &Manifest{FormatVersion: format, Members: []Member{member}}, dump, nil); err != nil {
			t.Fatal(err)
		}
		_, err = Verify(key, in)
		return err
	}
	if formatVersion == 1 {
		t.Error("release 1.2.0 would restore a backup of this release")
	}
	for _, format := range []int{1, formatVersion} {
		if err := verify(format); err != nil {
			t.Errorf("format %d: %v", format, err)
		}
	}
	for _, format := range []int{0, formatVersion + 1} {
		if verify(format) == nil {
			t.Errorf("format %d accepted", format)
		}
	}
}
