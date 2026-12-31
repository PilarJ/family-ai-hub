package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installation_id is a row the application can write. Whatever it holds, the
// backup is made and can be read.
func TestHostileInstallationID(t *testing.T) {
	f := setup(t)
	f.create(t) // the row exists now
	for name, sql := range map[string]string{
		"null":   `UPDATE settings SET value='null' WHERE key='installation_id'`,
		"huge":   `UPDATE settings SET value=to_jsonb(repeat('a',2<<20)) WHERE key='installation_id'`,
		"object": `UPDATE settings SET value='{"a":1}' WHERE key='installation_id'`,
		"quote":  `UPDATE settings SET value=to_jsonb('"files/secrets/work_secret_key"'::text) WHERE key='installation_id'`,
	} {
		f.exec(sql)
		if err := os.Remove(f.file); err != nil {
			t.Fatal(err)
		}
		m := f.create(t)
		if m.InstallationID != "" {
			t.Errorf("%s: id %.80q", name, m.InstallationID)
		}
		if _, err := Verify(f.key, f.file); err != nil {
			t.Errorf("%s: cannot be read: %v", name, err)
		}
	}
}

// What the reader would refuse is never written under the final name, so that
// nothing is pruned in its favour.
func TestCreateRefusesWhatCannotBeRead(t *testing.T) {
	f := setup(t)
	small := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(small, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var includes []Include // a manifest over the reader's 1 MiB
	for i := range 6000 {
		includes = append(includes, Include{fmt.Sprintf("config/%s%d", strings.Repeat("a", 100), i), small})
	}
	_, err := Create(context.Background(), CreateOptions{DatabaseURL: f.source, Recipient: f.recipient, Out: f.file, Includes: includes})
	if err == nil {
		t.Fatal("an unreadable backup was reported as made")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.file), "*hub*age*")); len(left) != 0 {
		t.Fatal(left)
	}
}

// A lock the application keeps on a table ends the attempt; it must not hold the
// backup, and with it every later one, for ever.
func TestLockedTableDoesNotHoldTheBackup(t *testing.T) {
	f := setup(t)
	f.create(t)
	if err := os.Remove(f.file); err != nil {
		t.Fatal(err)
	}
	lockWait = 300 * time.Millisecond
	t.Cleanup(func() { lockWait = time.Minute })
	conn, err := connect(context.Background(), f.source)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	for _, table := range []string{"settings", "memories"} {
		if _, err := conn.Exec(context.Background(), "BEGIN; LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := Create(ctx, CreateOptions{DatabaseURL: f.source, Recipient: f.recipient, Out: f.file})
		if err == nil || ctx.Err() != nil {
			t.Errorf("%s: err %v, context %v", table, err, ctx.Err())
		}
		cancel()
		if _, err := conn.Exec(context.Background(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
	}
	f.create(t)
}
