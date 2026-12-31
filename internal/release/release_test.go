package release

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func writeBundle(t *testing.T, version, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), BundleName(version))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

var published = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

func signed(t *testing.T, priv ed25519.PrivateKey, version string) (string, []byte, []byte) {
	t.Helper()
	bundle := writeBundle(t, version, "content of the bundle")
	m, err := Describe(bundle, "1.0.0", "https://github.com/o/r/releases/tag/v"+version, published)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return bundle, raw, Sign(priv, raw)
}

// verify is the order of checks an installed release performs.
func verify(keys []ed25519.PublicKey, raw, sig []byte, bundle, installed string) error {
	m, err := Open(keys, raw, sig)
	if err != nil {
		return err
	}
	if err := m.CheckUpdate(installed); err != nil {
		return err
	}
	return m.CheckBundle(bundle)
}

func TestVerify(t *testing.T) {
	pub, priv := newKey(t)
	other, otherPriv := newKey(t)
	bundle, raw, sig := signed(t, priv, "1.2.0")
	keys := []ed25519.PublicKey{pub}

	flip := func(b []byte, i int) []byte { c := bytes.Clone(b); c[i] ^= 1; return c }
	tampered := writeBundle(t, "1.2.0", "content of the bundlE")
	longer := writeBundle(t, "1.2.0", "content of the bundle and more")
	shorter := writeBundle(t, "1.2.0", "content")
	renamed := filepath.Join(filepath.Dir(bundle), "other.tar.gz")
	if err := os.Link(bundle, renamed); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name              string
		keys              []ed25519.PublicKey
		raw, sig          []byte
		bundle, installed string
		want              error
	}{
		{"valid", keys, raw, sig, bundle, "1.1.0", nil},
		{"rotated: new key added", []ed25519.PublicKey{other, pub}, raw, sig, bundle, "1.1.0", nil},
		{"rotated: signed by the new one", []ed25519.PublicKey{pub, other}, raw, Sign(otherPriv, raw), bundle, "1.1.0", nil},
		{"no key", nil, raw, sig, bundle, "1.1.0", ErrNoKey},
		{"wrong key", []ed25519.PublicKey{other}, raw, sig, bundle, "1.1.0", ErrSignature},
		{"tampered manifest", keys, bytes.Replace(raw, []byte("1.2.0"), []byte("1.3.0"), 1), sig, bundle, "1.1.0", ErrSignature},
		{"appended to manifest", keys, append(bytes.Clone(raw), ' '), sig, bundle, "1.1.0", ErrSignature},
		{"tampered signature", keys, raw, flip(sig, 3), bundle, "1.1.0", ErrSignature},
		{"empty signature", keys, raw, nil, bundle, "1.1.0", ErrSignature},
		{"huge signature", keys, raw, bytes.Repeat([]byte("A"), MaxSignature+1), bundle, "1.1.0", ErrSignature},
		{"huge manifest", keys, bytes.Repeat([]byte("A"), MaxManifest+1), sig, bundle, "1.1.0", ErrManifest},
		{"tampered bundle", keys, raw, sig, tampered, "1.1.0", ErrBundle},
		{"longer bundle", keys, raw, sig, longer, "1.1.0", ErrBundle},
		{"shorter bundle", keys, raw, sig, shorter, "1.1.0", ErrBundle},
		{"bundle under another name", keys, raw, sig, renamed, "1.1.0", ErrBundle},
		{"bundle is a directory", keys, raw, sig, filepath.Dir(bundle), "1.1.0", ErrBundle},
		{"equal version", keys, raw, sig, bundle, "1.2.0", ErrNotNewer},
		{"downgrade", keys, raw, sig, bundle, "1.3.0", ErrNotNewer},
		{"installed too old", keys, raw, sig, bundle, "0.9.0", ErrTooOld},
	} {
		if err := verify(tc.keys, tc.raw, tc.sig, tc.bundle, tc.installed); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

// A correct signature does not make a bad manifest acceptable.
func TestSignedButInvalidManifest(t *testing.T) {
	pub, priv := newKey(t)
	_, raw, _ := signed(t, priv, "1.2.0")
	replace := func(old, new string) []byte {
		out := strings.Replace(string(raw), old, new, 1)
		if out == string(raw) {
			t.Fatalf("%q not found in %s", old, raw)
		}
		return []byte(out)
	}
	name := `"family-ai-hub-1.2.0.tar.gz"`
	for label, bad := range map[string][]byte{
		"unknown field":   replace(`{`, `{"extra":1,`),
		"duplicate field": replace(`{`, `{"version":"9.0.0",`),
		"trailing data":   append(bytes.Clone(raw), []byte(`{}`)...),
		"newer format":    replace(`"format":1`, `"format":2`),
		"parent path":     replace(name, `"../family-ai-hub-1.2.0.tar.gz"`),
		"absolute path":   replace(name, `"/etc/passwd"`),
		"other name":      replace(name, `"family-ai-hub-1.1.0.tar.gz"`),
		"bad version":     replace(`"version":"1.2.0"`, `"version":"v1.2.0"`),
		"huge size":       replace(`"size":21`, `"size":99999999999`),
		"zero size":       replace(`"size":21`, `"size":0`),
		"bad hash":        replace(`"sha256":"`, `"sha256":"zz`),
		"http notes":      replace(`"https://`, `"http://`),
		"minimum above":   replace(`"min_from":"1.0.0"`, `"min_from":"2.0.0"`),
		"bad time":        replace(`2026-12-29T10:00:00Z`, `yesterday`),
		"not JSON":        []byte("hello"),
	} {
		if _, err := Open([]ed25519.PublicKey{pub}, bad, Sign(priv, bad)); !errors.Is(err, ErrManifest) {
			t.Errorf("%s: got %v, want ErrManifest", label, err)
		}
	}
}

func TestVersionOrder(t *testing.T) {
	ordered := []string{
		"0.0.0-dev", "0.9.9", "1.0.0-1", "1.0.0-2", "1.0.0-10", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta",
		"1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0-rc10", "1.0.0-rc9", "1.0.0", "1.0.1", "1.2.0", "1.10.0",
		"2.0.0", "18446744073709551616.0.0",
	}
	for i, a := range ordered {
		for j, b := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			got, err := CompareVersions(a, b)
			if err != nil || got != want {
				t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d", a, b, got, err, want)
			}
		}
	}
}

// What is a version is decided by valid_version of ./hub; both must agree.
func TestValidVersionAsInShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available")
	}
	for _, v := range []string{
		"1.0.0", "01.2.3", "1.0.0-rc10", "1.0.0-a.b", "1.0.0-.", "1.0.0-a..b", "", "1", "1.0", "1.0.0.0", "v1.0.0",
		"1.0.0-", "1.0.0-a-b", "1.0.0+build", " 1.0.0", "1.0.0 ", "1.0.x", "-1.0.0", "1.0.0/..", "1.0.0-č",
	} {
		cmd := exec.Command(bash, "-c", `. "$1" && valid_version "$2"`, "bash", "../../scripts/hub.d/common.sh", v)
		cmd.Env = append(os.Environ(), "HUB_HOME=/nonexistent")
		shell := cmd.Run() == nil
		if got := ValidVersion(v); got != shell {
			t.Errorf("ValidVersion(%q) = %v, shell says %v", v, got, shell)
		}
	}
	// grep works line by line; a version never holds a second line.
	if ValidVersion("1.0.0\nx") || ValidVersion("1.0.0-"+strings.Repeat("a", 100)) {
		t.Error("multi-line or oversized version accepted")
	}
}

func TestKeys(t *testing.T) {
	pub, priv := newKey(t)
	pub2, _ := newKey(t)
	text := "# comment\n\n" + FormatPublicKey(pub) + "\n  " + FormatPublicKey(pub2) + "\r\n"
	keys, err := ParseKeys([]byte(text))
	if err != nil || len(keys) != 2 || !keys[0].Equal(pub) || !keys[1].Equal(pub2) {
		t.Fatalf("ParseKeys: %v %v", keys, err)
	}
	if keys, err = ParseKeys([]byte("# nothing yet\n")); err != nil || len(keys) != 0 {
		t.Fatalf("empty list: %v %v", keys, err)
	}
	for _, bad := range []string{"abc", "AAAA", strings.Repeat("#\n", MaxKeys)} {
		if _, err := ParseKeys([]byte(bad)); !errors.Is(err, ErrNoKey) {
			t.Errorf("ParseKeys(%.10q): %v", bad, err)
		}
	}
	pemBytes, err := MarshalPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParsePrivateKey(pemBytes)
	if err != nil || !back.Equal(priv) {
		t.Fatalf("private key round trip: %v", err)
	}
	if _, err := ParsePrivateKey([]byte("junk")); err == nil {
		t.Error("junk accepted as a private key")
	}
}

func feed(assets ...string) string {
	return `{"tag_name":"v1.2.0","draft":false,"prerelease":false,"body":"x","extra":{"a":1},
	"html_url":"https://github.com/o/r/releases/tag/v1.2.0","assets":[` + strings.Join(assets, ",") + `]}`
}

func asset(name, url string) string {
	return `{"name":"` + name + `","browser_download_url":"` + url + `","unknown":true}`
}

func goodAssets() []string {
	base := "https://github.com/o/r/releases/download/v1.2.0/"
	var out []string
	for _, n := range []string{"family-ai-hub-1.2.0.tar.gz", "family-ai-hub-1.2.0.manifest.json", "family-ai-hub-1.2.0.manifest.json.sig"} {
		out = append(out, asset(n, base+n))
	}
	return out
}

func TestFeed(t *testing.T) {
	good := goodAssets()
	f, err := ParseFeed([]byte(feed(append(good, asset("notes.txt", "http://elsewhere/x"))...)), DefaultHosts)
	if err != nil {
		t.Fatal(err)
	}
	if f.Version != "1.2.0" || f.NotesURL == "" || f.Bundle.Name != "family-ai-hub-1.2.0.tar.gz" ||
		!strings.HasSuffix(f.Signature.URL, ".manifest.json.sig") || !strings.HasSuffix(f.Manifest.URL, ".manifest.json") {
		t.Fatalf("feed: %+v", f)
	}

	withURL := func(url string) string {
		a := goodAssets()
		a[0] = asset("family-ai-hub-1.2.0.tar.gz", url)
		return feed(a...)
	}
	for label, bad := range map[string]string{
		"http":            withURL("http://github.com/o/r/b.tar.gz"),
		"foreign host":    withURL("https://evil.example/b.tar.gz"),
		"host suffix":     withURL("https://github.com.evil.example/b.tar.gz"),
		"user info":       withURL("https://github.com@evil.example/b.tar.gz"),
		"user on host":    withURL("https://u:p@github.com/b.tar.gz"),
		"other port":      withURL("https://github.com:8443/b.tar.gz"),
		"file":            withURL("file:///etc/passwd"),
		"space":           withURL("https://github.com/a b"),
		"newline":         withURL(`https://github.com/a\nnewer=yes`),
		"quote":           withURL(`https://github.com/a'b`),
		"missing asset":   feed(good[:2]...),
		"duplicate asset": feed(append(good, good[0])...),
		"draft":           strings.Replace(feed(good...), `"draft":false`, `"draft":true`, 1),
		"prerelease":      strings.Replace(feed(good...), `"prerelease":false`, `"prerelease":true`, 1),
		"bad tag":         strings.Replace(feed(good...), `"tag_name":"v1.2.0"`, `"tag_name":"v1.2.0/.."`, 1),
		"tag without v":   strings.Replace(feed(good...), `"tag_name":"v1.2.0"`, `"tag_name":"1.2.0"`, 1),
		"bad notes":       strings.Replace(feed(good...), `"html_url":"https://github.com`, `"html_url":"https://evil.example`, 1),
		"wrong type":      strings.Replace(feed(good...), `"tag_name":"v1.2.0"`, `"tag_name":12`, 1),
		"not JSON":        "<html>",
		"error response":  `{"message":"Not Found"}`,
		"two documents":   feed(good...) + feed(good...),
		"too large":       feed(good...) + strings.Repeat(" ", MaxFeed),
	} {
		if _, err := ParseFeed([]byte(bad), DefaultHosts); !errors.Is(err, ErrFeed) {
			t.Errorf("%s: got %v, want ErrFeed", label, err)
		}
	}
}
