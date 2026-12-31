// Package tlsgen creates a private certificate authority and a server
// certificate for installations reachable on a local network. Clients trust
// the CA once; renewing the server certificate keeps it.
package tlsgen

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"familyhub/internal/i18n"
)

const (
	CACertFile = "ca.crt"
	CAKeyFile  = "ca.key"
	CertFile   = "tls.crt"
	KeyFile    = "tls.key"

	caLifetime = 10 * 365 * 24 * time.Hour
	// Apple clients reject server certificates valid for more than 825 days.
	leafLifetime = 820 * 24 * time.Hour
	// From this long before its end a certificate counts as expiring; the same
	// limit as in ./hub doctor.
	renewBefore = 30 * 24 * time.Hour
)

// State tells whether the certificate in path is "ok", "expiring" or "expired".
func State(path string, now time.Time) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return "", fmt.Errorf(i18n.T("soubor %s není certifikát ve formátu PEM"), path)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf(i18n.T("certifikát %s nelze přečíst: %w"), path, err)
	}
	switch {
	case !now.Before(cert.NotAfter):
		return "expired", nil
	case !now.Add(renewBefore).Before(cert.NotAfter):
		return "expiring", nil
	}
	return "ok", nil
}

var dnsName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// Generate writes a server certificate for hosts (names or IP addresses) into
// dir, creating the CA there on first use.
func Generate(dir string, hosts []string, now time.Time) error {
	if len(hosts) == 0 {
		return errors.New(i18n.T("zadejte alespoň jedno jméno nebo IP adresu"))
	}
	leaf := &x509.Certificate{
		Subject:     pkix.Name{CommonName: hosts[0]},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(leafLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			leaf.IPAddresses = append(leaf.IPAddresses, ip)
		} else if dnsName.MatchString(h) {
			leaf.DNSNames = append(leaf.DNSNames, h)
		} else {
			return fmt.Errorf(i18n.T("neplatné jméno %q: uveďte jen hostitele bez schématu a portu"), h)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ca, caKey, err := loadOrCreateCA(dir, now)
	if err != nil {
		return err
	}
	// Past the end of its CA no client accepts it.
	if leaf.NotAfter.After(ca.NotAfter) {
		leaf.NotAfter = ca.NotAfter
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := sign(leaf, ca, key.Public(), caKey)
	if err != nil {
		return err
	}
	return writePair(dir, CertFile, KeyFile, der, key)
}

// SelfSigned loads the certificate and key in dir, making them first when there
// are none. It is for a client that pins the fingerprint, so it is never
// renewed on its own: a new one would have to be confirmed again.
func SelfSigned(dir, name string, now time.Time) (tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile)
	if _, err := os.Stat(certPath); errors.Is(err, fs.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, err
		}
		tmpl := &x509.Certificate{
			Subject:     pkix.Name{CommonName: name},
			DNSNames:    []string{name},
			NotBefore:   now.Add(-time.Hour),
			NotAfter:    now.Add(caLifetime),
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := sign(tmpl, tmpl, key.Public(), key)
		if err != nil {
			return tls.Certificate{}, err
		}
		// The key first: a certificate on disk means both are complete.
		if err := writePair(dir, CertFile, KeyFile, der, key); err != nil {
			return tls.Certificate{}, err
		}
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return pair, fmt.Errorf(i18n.T("certifikát v %s nelze načíst: %w"), dir, err)
	}
	return pair, nil
}

func loadOrCreateCA(dir string, now time.Time) (*x509.Certificate, crypto.Signer, error) {
	certPath, keyPath := filepath.Join(dir, CACertFile), filepath.Join(dir, CAKeyFile)
	_, errCert := os.Stat(certPath)
	_, errKey := os.Stat(keyPath)
	if errors.Is(errCert, fs.ErrNotExist) && errors.Is(errKey, fs.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		tmpl := &x509.Certificate{
			Subject:               pkix.Name{CommonName: "Family AI Hub local CA"},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(caLifetime),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			IsCA:                  true,
			BasicConstraintsValid: true,
			MaxPathLenZero:        true,
		}
		der, err := sign(tmpl, tmpl, key.Public(), key)
		if err != nil {
			return nil, nil, err
		}
		if err := writePair(dir, CACertFile, CAKeyFile, der, key); err != nil {
			return nil, nil, err
		}
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf(i18n.T("stávající CA nelze načíst: %w"), err)
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || !ca.IsCA {
		return nil, nil, errors.New(i18n.T("stávající certifikát není certifikační autorita"))
	}
	return ca, signer, nil
}

func sign(tmpl, parent *x509.Certificate, pub crypto.PublicKey, signer crypto.Signer) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl.SerialNumber = serial
	return x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
}

func writePair(dir, certName, keyName string, der []byte, key *ecdsa.PrivateKey) error {
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := write(filepath.Join(dir, keyName), "PRIVATE KEY", raw, 0o600); err != nil {
		return err
	}
	return write(filepath.Join(dir, certName), "CERTIFICATE", der, 0o644)
}

func write(path, kind string, der []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
