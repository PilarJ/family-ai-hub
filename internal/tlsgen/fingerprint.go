package tlsgen

import (
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"os"
	"strings"

	"familyhub/internal/i18n"
)

// Fingerprint is the SHA-256 of the first certificate in the file, the one the
// server presents, as AA:BB:…, for a person to compare.
func Fingerprint(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf(i18n.T("soubor %s není certifikát ve formátu PEM"), path)
	}
	return FingerprintDER(block.Bytes), nil
}

// FingerprintDER is Fingerprint of a certificate already in hand.
func FingerprintDER(der []byte) string {
	sum := sha256.Sum256(der)
	out := make([]string, len(sum))
	for i, b := range sum {
		out[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(out, ":")
}
