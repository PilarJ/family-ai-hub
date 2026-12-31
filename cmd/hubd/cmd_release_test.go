package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func releaseExit(t *testing.T, stdin string, args ...string) (int, string, error) {
	t.Helper()
	var out strings.Builder
	err := releaseCommand(args, strings.NewReader(stdin), &out, io.Discard)
	return exitCode(err), out.String(), err
}

func TestReleaseCommand(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key.pem")
	code, public, err := releaseExit(t, "", "keygen", "--out", key)
	if code != 0 {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(key); info.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", info.Mode())
	}
	if body := strings.Split(string(secret), "\n")[1]; strings.Contains(public, body) || strings.Contains(public, "PRIVATE") {
		t.Errorf("private key printed: %s", public)
	}
	if code, _, _ := releaseExit(t, "", "keygen", "--out", key); code == 0 {
		t.Error("keygen overwrote a key")
	}

	keys := filepath.Join(dir, "release-keys.txt")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(keys, "# trusted\n"+public)
	bundle := filepath.Join(dir, "family-ai-hub-1.2.0.tar.gz")
	write(bundle, "bundle")

	t.Setenv("TEST_KEY_FILE", key)
	code, _, err = releaseExit(t, "", "sign", "--bundle", bundle, "--key-env", "TEST_KEY_FILE", "--keys", keys)
	if code != 0 {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "family-ai-hub-1.2.0.manifest.json")
	sig := manifest + ".sig"

	verify := func(installed string, override ...string) (int, string, error) {
		args := []string{"verify", "--manifest", manifest, "--signature", sig, "--bundle", bundle, "--keys", keys, "--installed", installed}
		return releaseExit(t, "", append(args, override...)...)
	}
	if code, out, err := verify("1.0.0"); code != 0 || out != "1.2.0\n" {
		t.Fatalf("verify: %d %q %v", code, out, err)
	}

	other := filepath.Join(dir, "other.pem")
	_, otherPublic, _ := releaseExit(t, "", "keygen", "--out", other)
	otherKeys := filepath.Join(dir, "other-keys.txt")
	write(otherKeys, otherPublic)
	empty := filepath.Join(dir, "empty-keys.txt")
	write(empty, "# none\n")
	broken := filepath.Join(dir, "broken.json")
	write(broken, "{}")

	for _, tc := range []struct {
		name      string
		installed string
		override  []string
		want      int
	}{
		{"usage: bad installed", "latest", nil, exitUsage},
		{"usage: unknown flag", "1.0.0", []string{"--force"}, exitUsage},
		{"no trusted key", "1.0.0", []string{"--keys", empty}, exitNoKey},
		{"wrong key", "1.0.0", []string{"--keys", otherKeys}, exitSignature},
		{"other manifest", "1.0.0", []string{"--manifest", broken}, exitSignature},
		{"tampered bundle", "1.0.0", []string{"--bundle", broken}, exitBundle},
		{"downgrade", "1.3.0", nil, exitNotNewer},
		{"equal", "1.2.0", nil, exitNotNewer},
		{"too old", "0.9.0", nil, exitTooOld},
		{"missing file", "1.0.0", []string{"--manifest", filepath.Join(dir, "none")}, exitFailed},
	} {
		code, out, err := verify(tc.installed, tc.override...)
		if code != tc.want || out != "" {
			t.Errorf("%s: code %d (want %d), output %q, %v", tc.name, code, tc.want, out, err)
		}
	}

	// A signing key that installed releases would not trust is refused.
	if code, _, _ := releaseExit(t, "", "sign", "--bundle", bundle, "--key", other, "--keys", keys); code != exitSignature {
		t.Errorf("unlisted signing key: code %d", code)
	}
	if code, _, err := releaseExit(t, "", "sign", "--bundle", bundle, "--key", key, "--keys", empty); code != 0 {
		t.Errorf("empty list must only warn: %v", err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := releaseExit(t, "", "sign", "--bundle", bundle, "--key", key); code == 0 {
		t.Error("key readable by others accepted")
	}
}

func TestReleaseCheckCommand(t *testing.T) {
	base := "https://github.com/o/r/releases/download/v1.2.0/family-ai-hub-1.2.0"
	asset := func(suffix string) string {
		return `{"name":"family-ai-hub-1.2.0` + suffix + `","browser_download_url":"` + base + suffix + `"}`
	}
	feed := `{"tag_name":"v1.2.0","assets":[` + asset(".tar.gz") + "," + asset(".manifest.json") + "," + asset(".manifest.json.sig") + `]}`

	code, out, err := releaseExit(t, feed, "check", "--installed", "1.1.0")
	want := "version=1.2.0\nnewer=yes\nnotes_url=\n" +
		"bundle_name=family-ai-hub-1.2.0.tar.gz\nbundle_url=" + base + ".tar.gz\n" +
		"manifest_name=family-ai-hub-1.2.0.manifest.json\nmanifest_url=" + base + ".manifest.json\n" +
		"signature_name=family-ai-hub-1.2.0.manifest.json.sig\nsignature_url=" + base + ".manifest.json.sig\n"
	if code != 0 || out != want {
		t.Fatalf("check: %d %v\n%s", code, err, out)
	}
	if _, out, _ := releaseExit(t, feed, "check", "--installed", "1.2.0"); !strings.Contains(out, "\nnewer=no\n") {
		t.Errorf("equal version: %s", out)
	}
	if code, out, _ := releaseExit(t, feed, "check", "--hosts", "example.org"); code != exitFeed || out != "" {
		t.Errorf("foreign host: %d %q", code, out)
	}
	if code, _, _ := releaseExit(t, feed, "nonsense"); code != exitUsage {
		t.Errorf("unknown subcommand: %d", code)
	}
	if exitCode(errors.New("x")) != exitFailed {
		t.Error("plain error")
	}
}
