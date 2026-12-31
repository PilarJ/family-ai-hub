// Package release describes a release of the Hub and decides whether a
// downloaded bundle may replace the installed one. It never uses the network:
// the host downloads, this package checks what it got.
package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

// Format of the manifest. A release that changes it must still be installable
// from releases that read only this one.
const Format = 1

// Size limits of everything that comes from outside.
const (
	MaxManifest  = 16 << 10
	MaxSignature = 256
	MaxKeys      = 16 << 10
	MaxBundle    = 2 << 30 // the limit of a GitHub release asset
)

// The reasons a release is refused.
var (
	ErrNoKey     = errors.New(i18n.T("není k dispozici důvěryhodný veřejný klíč vydání"))
	ErrSignature = errors.New(i18n.T("podpis vydání neplatí"))
	ErrManifest  = errors.New(i18n.T("manifest vydání je neplatný"))
	ErrBundle    = errors.New(i18n.T("balíček neodpovídá manifestu"))
	ErrNotNewer  = errors.New(i18n.T("vydání není novější než nainstalovaná verze"))
	ErrTooOld    = errors.New(i18n.T("nainstalovaná verze je pro tuto aktualizaci příliš stará"))
)

func refuse(reason error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", reason, fmt.Sprintf(i18n.T(format), args...))
}

// Manifest is what the signature covers.
type Manifest struct {
	Format    int    `json:"format"`
	Version   string `json:"version"`
	Bundle    string `json:"bundle"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	MinFrom   string `json:"min_from"`
	Published string `json:"published"`
	NotesURL  string `json:"notes_url"`
}

// The file names of a release are fixed by its version, so no name from outside
// is ever used as a path.
func BundleName(version string) string    { return "family-ai-hub-" + version + ".tar.gz" }
func ManifestName(version string) string  { return "family-ai-hub-" + version + ".manifest.json" }
func SignatureName(version string) string { return ManifestName(version) + ".sig" }

// Describe builds the manifest of a bundle named family-ai-hub-VERSION.tar.gz.
// An empty minFrom means 1.0.0, or the version itself when that is older.
func Describe(bundle, minFrom, notesURL string, published time.Time) (Manifest, error) {
	base := filepath.Base(bundle)
	version := strings.TrimSuffix(strings.TrimPrefix(base, "family-ai-hub-"), ".tar.gz")
	if !ValidVersion(version) || base != BundleName(version) {
		return Manifest{}, refuse(ErrManifest, "balíček se musí jmenovat family-ai-hub-VERZE.tar.gz, ne %q", base)
	}
	if minFrom == "" {
		minFrom = "1.0.0"
		if c, _ := CompareVersions(version, minFrom); c < 0 {
			minFrom = version
		}
	}
	size, sum, err := hashFile(bundle, MaxBundle)
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{
		Format: Format, Version: version, Bundle: base, Size: size, SHA256: sum, MinFrom: minFrom,
		Published: published.UTC().Format(time.RFC3339), NotesURL: notesURL,
	}, nil
}

// Encode returns the exact bytes that are signed.
func (m Manifest) Encode() ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(m)
	return append(raw, '\n'), err
}

func (m Manifest) validate() error {
	if m.Format != Format {
		return refuse(ErrManifest, "neznámý formát %d", m.Format)
	}
	order, err := CompareVersions(m.MinFrom, m.Version)
	if err != nil || order > 0 {
		return refuse(ErrManifest, "neplatná verze nebo nejnižší výchozí verze")
	}
	if m.Bundle != BundleName(m.Version) {
		return refuse(ErrManifest, "neplatné jméno balíčku %q", m.Bundle)
	}
	if m.Size <= 0 || m.Size > MaxBundle {
		return refuse(ErrManifest, "neplatná velikost balíčku")
	}
	if sum, err := hex.DecodeString(m.SHA256); err != nil || len(sum) != sha256.Size || m.SHA256 != strings.ToLower(m.SHA256) {
		return refuse(ErrManifest, "neplatný kontrolní součet")
	}
	if t, err := time.Parse(time.RFC3339, m.Published); err != nil || t.UTC().Format(time.RFC3339) != m.Published {
		return refuse(ErrManifest, "neplatný čas vydání")
	}
	if m.NotesURL != "" {
		if _, err := httpsURL(m.NotesURL); err != nil {
			return refuse(ErrManifest, "adresa popisu změn: %v", err)
		}
	}
	return nil
}

// Open verifies the signature over the exact bytes and only then reads them.
func Open(keys []ed25519.PublicKey, raw, signature []byte) (Manifest, error) {
	var m Manifest
	if len(keys) == 0 {
		return m, ErrNoKey
	}
	if len(raw) > MaxManifest {
		return m, refuse(ErrManifest, "je příliš velký")
	}
	if err := verifySignature(keys, raw, signature); err != nil {
		return m, err
	}
	var head struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(raw, &head); err == nil && head.Format > Format {
		return m, refuse(ErrManifest, "má novější formát %d; aktualizujte ručně podle popisu vydání", head.Format)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, refuse(ErrManifest, "nelze ho přečíst")
	}
	// Only the canonical encoding is accepted. That refuses unknown, repeated
	// and differently spelled fields and anything around the document at once.
	canonical, err := m.Encode()
	if err != nil {
		return Manifest{}, err
	}
	if !bytes.Equal(canonical, raw) {
		return Manifest{}, refuse(ErrManifest, "není v předepsaném tvaru")
	}
	return m, nil
}

// Sign returns the content of a signature file.
func Sign(key ed25519.PrivateKey, raw []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw)) + "\n")
}

func verifySignature(keys []ed25519.PublicKey, raw, signature []byte) error {
	if len(signature) > MaxSignature {
		return refuse(ErrSignature, "soubor s podpisem je příliš velký")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return refuse(ErrSignature, "soubor s podpisem je poškozený")
	}
	for _, key := range keys {
		if ed25519.Verify(key, raw, sig) {
			return nil
		}
	}
	return refuse(ErrSignature, "manifest nepodepsal žádný důvěryhodný klíč nebo byl změněn")
}

// CheckUpdate refuses the same and older versions, and jumps the release does
// not support.
func (m Manifest) CheckUpdate(installed string) error {
	order, err := CompareVersions(m.Version, installed)
	if err != nil {
		return err
	}
	if order <= 0 {
		return refuse(ErrNotNewer, "vydání %s, nainstalováno %s", m.Version, installed)
	}
	if order, err = CompareVersions(installed, m.MinFrom); err != nil {
		return err
	}
	if order < 0 {
		return refuse(ErrTooOld, "vydání %s vyžaduje aspoň verzi %s, nainstalována je %s", m.Version, m.MinFrom, installed)
	}
	return nil
}

// CheckBundle compares the downloaded file with the manifest.
func (m Manifest) CheckBundle(path string) error {
	if filepath.Base(path) != m.Bundle {
		return refuse(ErrBundle, "soubor se musí jmenovat %s", m.Bundle)
	}
	size, sum, err := hashFile(path, m.Size)
	if err != nil {
		return err
	}
	if size != m.Size {
		return refuse(ErrBundle, "velikost nesouhlasí")
	}
	if sum != m.SHA256 {
		return refuse(ErrBundle, "kontrolní součet nesouhlasí")
	}
	return nil
}

// hashFile reads at most limit bytes of a regular file.
func hashFile(path string, limit int64) (int64, string, error) {
	f, err := openRegular(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return 0, "", fmt.Errorf(i18n.T("soubor %s nelze přečíst: %w"), path, err)
	}
	if n > limit {
		return 0, "", refuse(ErrBundle, "soubor je větší, než smí být")
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func openRegular(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("soubor nelze otevřít: %w"), err)
	}
	// Checked before opening: opening a named pipe would wait forever.
	if !info.Mode().IsRegular() {
		return nil, refuse(ErrBundle, "%s není obyčejný soubor", path)
	}
	return os.Open(path)
}

// FormatPublicKey is one line of a key list.
func FormatPublicKey(key ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

// ParseKeys reads a key list: one key per line, # starts a comment line. An
// empty list is valid and trusts nothing.
func ParseKeys(raw []byte) ([]ed25519.PublicKey, error) {
	if len(raw) > MaxKeys {
		return nil, refuse(ErrNoKey, "seznam klíčů je příliš velký")
	}
	var keys []ed25519.PublicKey
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(line)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, refuse(ErrNoKey, "řádek %d seznamu klíčů není veřejný klíč", i+1)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// MarshalPrivateKey writes PKCS #8 PEM, which secret scanners recognise.
func MarshalPrivateKey(key ed25519.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParsePrivateKey reads what MarshalPrivateKey wrote. Errors never quote the
// input.
func ParsePrivateKey(raw []byte) (ed25519.PrivateKey, error) {
	bad := errors.New(i18n.T("soubor neobsahuje soukromý klíč ed25519"))
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, bad
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, bad
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, bad
	}
	return key, nil
}

// httpsURL accepts a plain https address that is safe to hand to a shell
// script line by line.
func httpsURL(s string) (*url.URL, error) {
	if len(s) > 2048 || strings.ContainsFunc(s, func(r rune) bool {
		return r <= ' ' || r > '~' || strings.ContainsRune("\"'`\\<>{}|^", r)
	}) {
		return nil, errors.New(i18n.T("adresa obsahuje nepovolené znaky nebo je příliš dlouhá"))
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New(i18n.T("povolená je jen adresa https bez přihlašovacích údajů"))
	}
	return u, nil
}
