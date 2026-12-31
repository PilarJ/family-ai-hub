package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	volA = "11111111-1111-1111-1111-111111111111--demo"
	volB = "22222222-2222-2222-2222-222222222222--big"
)

func tree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func key(t *testing.T) (identity, recipient string) {
	t.Helper()
	identity = filepath.Join(t.TempDir(), "key.txt")
	recipient, err := Keygen(identity)
	if err != nil {
		t.Fatal(err)
	}
	return identity, recipient
}

func TestVolumesRoundTrip(t *testing.T) {
	identity, recipient := key(t)
	from, to := t.TempDir(), t.TempDir()
	tree(t, from, map[string]string{volA + "/notes/a.txt": "synthetic note", volA + "/.familyhub": "", volB + "/blob": strings.Repeat("x", 16384)})
	outside := filepath.Join(t.TempDir(), "host-file")
	if err := os.WriteFile(outside, []byte("not the app's"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An app may leave any link behind: it stays a link and is never read.
	if err := os.Symlink(outside, filepath.Join(from, volA, "out")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "apps.age")
	skipped, err := PackVolumes(recipient, archive, from, 8192)
	if err != nil || !slices.Equal(skipped, []Skipped{{Volume: volB, Why: "limit"}}) {
		t.Fatal("the app over the limit", skipped, err)
	}
	if raw, _ := os.ReadFile(archive); strings.Contains(string(raw), "synthetic note") {
		t.Fatal("not encrypted")
	}
	names, err := VolumeNames(identity, archive)
	if err != nil || !slices.Equal(names, []string{volA}) {
		t.Fatal(names, err)
	}

	// The target already holds something else, and a link leading out.
	tree(t, to, map[string]string{volA + "/later.txt": "written after the backup"})
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(to, volA, "notes")); err != nil {
		t.Fatal(err)
	}
	if err := UnpackVolumes(identity, archive, to); err != nil {
		t.Fatal(err)
	}
	// Beside the old content: nothing of it has changed yet.
	if _, err := os.Stat(filepath.Join(to, volA, "later.txt")); err != nil {
		t.Fatal("changed before the switch", err)
	}
	if err := SwitchVolumes(to); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(to, volA, "notes/a.txt")); err != nil || string(raw) != "synthetic note" {
		t.Fatal(string(raw), err)
	}
	if target, err := os.Readlink(filepath.Join(to, volA, "out")); err != nil || target != outside {
		t.Fatal(target, err)
	}
	if _, err := os.Stat(filepath.Join(to, volA, "later.txt")); !os.IsNotExist(err) {
		t.Fatal("newer data were kept", err)
	}
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
		t.Fatal("written through a link", left)
	}
}

// One app's volume never costs the others their backup, and what is missing is
// written down: the restore leaves that app's data as they are.
func TestVolumesLeaveOneOut(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	identity, recipient := key(t)
	from, to := t.TempDir(), t.TempDir()
	tree(t, from, map[string]string{volA + "/a": "kept", volB + "/b": "before", volB + "/locked": "secret"})
	if err := os.Chmod(filepath.Join(from, volB, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "apps.age")
	skipped, err := PackVolumes(recipient, archive, from, 0)
	if err != nil || len(skipped) != 1 || skipped[0] != (Skipped{Volume: volB, Why: "error"}) {
		t.Fatal(skipped, err)
	}
	names, err := VolumeNames(identity, archive)
	if err != nil || !slices.Equal(names, []string{volA}) {
		t.Fatal(names, err)
	}
	if missing, err := VolumesMissing(identity, archive); err != nil || !slices.Equal(missing, skipped) {
		t.Fatal(missing, err)
	}
	tree(t, to, map[string]string{volA + "/later": "x", volB + "/current": "stays"})
	if err := errors.Join(UnpackVolumes(identity, archive, to), SwitchVolumes(to)); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(to, volB, "current")); err != nil || string(raw) != "stays" {
		t.Fatal("the app left out of the backup lost its data", err)
	}
	if left, _ := os.ReadDir(filepath.Dir(archive)); len(left) != 1 {
		t.Fatal("temporary files left behind", left)
	}
}

// Only the chosen volumes are written, the others are not even needed.
func TestVolumesUnpackSome(t *testing.T) {
	identity, recipient := key(t)
	from, to := t.TempDir(), t.TempDir()
	tree(t, from, map[string]string{volA + "/a": "yes", volB + "/b": "no"})
	archive := filepath.Join(t.TempDir(), "apps.age")
	if _, err := PackVolumes(recipient, archive, from, 0); err != nil {
		t.Fatal(err)
	}
	tree(t, to, map[string]string{volA + "/old": "x"})
	if err := errors.Join(UnpackVolumes(identity, archive, to, volA), SwitchVolumes(to)); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(to, volA, "a")); err != nil || string(raw) != "yes" {
		t.Fatal(string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(to, volB)); !os.IsNotExist(err) {
		t.Fatal("the other volume was touched", err)
	}
}

func TestVolumesRefuse(t *testing.T) {
	identity, recipient := key(t)
	other, _ := key(t)
	from := t.TempDir()
	tree(t, from, map[string]string{volA + "/a": strings.Repeat("y", 100_000)})
	archive := filepath.Join(t.TempDir(), "apps.age")
	if _, err := PackVolumes(recipient, archive, from, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := VolumeNames(other, archive); err == nil {
		t.Error("another key opens it")
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(t.TempDir(), "cut.age")
	if err := os.WriteFile(cut, raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VolumeNames(identity, cut); err == nil {
		t.Error("a cut archive passes")
	}
	// Nothing to restore into: nothing is touched.
	if err := UnpackVolumes(identity, archive, t.TempDir()); err == nil {
		t.Error("restored without the volume")
	}
	bad := t.TempDir()
	tree(t, bad, map[string]string{"not-an-app/a": "x"})
	if _, err := PackVolumes(recipient, filepath.Join(t.TempDir(), "b.age"), bad, 0); err == nil {
		t.Error("an unknown directory packed")
	}
}

// Names and headers cost like data: a volume of empty files or of one long
// chain of directories is over the limit, and no restore unpacks such a thing.
func TestVolumesCountWhatIsNotData(t *testing.T) {
	defer func(depth, entries int) { maxDepth, maxEntries = depth, entries }(maxDepth, maxEntries)
	identity, recipient := key(t)
	from := t.TempDir()
	const deep, many, empty = volA, volB, "33333333-3333-3333-3333-333333333333--empty"
	tree(t, from, map[string]string{deep + "/a/b/c/d/e": "", many + "/f": "", empty + "/x": ""})
	for i := range 12 {
		tree(t, from, map[string]string{fmt.Sprintf("%s/%d", many, i): ""})
		tree(t, from, map[string]string{fmt.Sprintf("%s/%d", empty, i): ""})
	}
	archive := filepath.Join(t.TempDir(), "apps.age")
	pack := func(limit int64) []string {
		t.Helper()
		skipped, err := PackVolumes(recipient, archive, from, limit)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, s := range skipped {
			out = append(out, s.Volume+" "+s.Why)
		}
		return out
	}
	if got := pack(0); len(got) != 0 {
		t.Fatal(got)
	}
	// Restoring under tighter limits than it was made with is refused.
	maxDepth = 4
	if _, err := VolumeNames(identity, archive); err == nil {
		t.Error("too deep accepted")
	}
	if got := pack(0); !slices.Equal(got, []string{deep + " limit"}) {
		t.Error("depth", got)
	}
	maxDepth = 64
	if got := pack(0); len(got) != 0 {
		t.Fatal(got)
	}
	maxEntries = 10
	if _, err := VolumeNames(identity, archive); err == nil {
		t.Error("too many entries accepted")
	}
	if got := pack(0); !slices.Equal(got, []string{many + " limit", empty + " limit"}) {
		t.Error("entries", got)
	}
	maxEntries = 200000
	// 14 entries of no data at all: more than 4 KiB of headers and names.
	if got := pack(4096); !slices.Equal(got, []string{many + " limit", empty + " limit"}) {
		t.Error("headers", got)
	}
	if left, _ := os.ReadDir(filepath.Dir(archive)); len(left) != 1 {
		t.Error("temporary files left behind", left)
	}
}

func names(t *testing.T, root string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			content, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel+"="+string(content))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

// A switch cut off at any step is finished by running it again.
func TestSwitchingVolumesResumes(t *testing.T) {
	const want = volA + "/a=new " + volA + "/dir/b=new"
	for name, files := range map[string]map[string]string{
		"not begun":       {"a": "old", "c": "old", stagedDir + "/a": "new", stagedDir + "/dir/b": "new"},
		"half moved away": {"c": "old", oldDir + "/a": "old", stagedDir + "/a": "new", stagedDir + "/dir/b": "new"},
		"half moved in":   {"a": "new", oldDir + "/a": "old", oldDir + "/c": "old", newDir + "/dir/b": "new"},
		"old left":        {"a": "new", "dir/b": "new", oldDir + "/c": "old"},
		"done":            {"a": "new", "dir/b": "new"},
	} {
		to := t.TempDir()
		for file, content := range files {
			tree(t, to, map[string]string{volA + "/" + file: content})
		}
		if err := SwitchVolumes(to); err != nil {
			t.Fatal(name, err)
		}
		if got := names(t, to); got != want {
			t.Error(name, got)
		}
	}
}

func TestStagedVolumesCanBeDiscarded(t *testing.T) {
	identity, recipient := key(t)
	from, to := t.TempDir(), t.TempDir()
	tree(t, from, map[string]string{volA + "/a": "new", volA + "/" + oldDir + "/x": "an app's own", volA + "/" + newDir + "/y": "z"})
	archive := filepath.Join(t.TempDir(), "apps.age")
	if _, err := PackVolumes(recipient, archive, from, 0); err != nil {
		t.Fatal(err)
	}
	tree(t, to, map[string]string{volA + "/a": "old"})
	if err := UnpackVolumes(identity, archive, to); err != nil {
		t.Fatal(err)
	}
	// The names of the steps are never taken from an archive.
	if got := names(t, to); got != volA+"/"+stagedDir+"/a=new "+volA+"/a=old" {
		t.Fatal(got)
	}
	if err := errors.Join(DiscardVolumes(to), SwitchVolumes(to)); err != nil {
		t.Fatal(err)
	}
	if got := names(t, to); got != volA+"/a=old" {
		t.Fatal(got)
	}
	// With no switch pending, what lies under the name is the app's own: the
	// caller discards it and it blocks nothing.
	tree(t, to, map[string]string{volA + "/" + newDir + "/a": "planted"})
	if err := errors.Join(DiscardVolumes(to), UnpackVolumes(identity, archive, to), SwitchVolumes(to)); err != nil {
		t.Fatal(err)
	}
	if got := names(t, to); got != volA+"/a=new" {
		t.Error(got)
	}
}

// What an unfinished switch holds may be all there is of the restored data:
// nothing unpacks over it, and no other volume is touched either.
func TestUnpackingRefusesAnUnfinishedSwitch(t *testing.T) {
	identity, recipient := key(t)
	from := t.TempDir()
	tree(t, from, map[string]string{volA + "/a": "other", volB + "/b": "other"})
	archive := filepath.Join(t.TempDir(), "apps.age")
	if _, err := PackVolumes(recipient, archive, from, 0); err != nil {
		t.Fatal(err)
	}
	for _, left := range []string{stagedDir, newDir} {
		to := t.TempDir()
		tree(t, to, map[string]string{volA + "/a": "old", volB + "/" + left + "/b": "confirmed", volB + "/" + oldDir + "/b": "old"})
		before := names(t, to)
		if err := UnpackVolumes(identity, archive, to); err == nil {
			t.Fatal(left, "unpacked over it")
		}
		if got := names(t, to); got != before {
			t.Fatal(left, got)
		}
	}
}

// Without a record of a restore those names are left over: discarding drops them.
func TestDiscardingClearsWhatARestoreLeft(t *testing.T) {
	to := t.TempDir()
	tree(t, to, map[string]string{volA + "/a": "old", volA + "/" + newDir + "/x": "left", volA + "/" + stagedDir + "/y": "left"})
	if err := DiscardVolumes(to); err != nil {
		t.Fatal(err)
	}
	if got := names(t, to); got != volA+"/a=old" {
		t.Fatal(got)
	}
}
