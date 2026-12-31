package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"golang.org/x/crypto/argon2"
)

// OWASP minimum for argon2id. Together with the semaphore this bounds the
// memory spent on passwords to about 38 MiB.
const (
	argonMemory  = 19 * 1024 // KiB
	argonTime    = 2
	argonThreads = 1
	argonKeyLen  = 32

	MinPasswordLength = 12
	maxPasswordBytes  = 1024
)

var argonSlots = make(chan struct{}, 2)

func argonKey(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case argonSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-argonSlots }()
	return argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen), nil
}

func checkNewPassword(password string) error {
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("Heslo musí mít alespoň %d znaků."), MinPasswordLength))
	}
	if len(password) > maxPasswordBytes {
		return domain.ErrInvalid.WithMessage(i18n.T("Heslo je příliš dlouhé."))
	}
	return nil
}

var argonPrefix = fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$", argon2.Version, argonMemory, argonTime, argonThreads)

func hashPassword(ctx context.Context, password string) (string, error) {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	key, err := argonKey(ctx, password, salt)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return argonPrefix + enc.EncodeToString(salt) + "$" + enc.EncodeToString(key), nil
}

// verifyPassword always spends one argon2 computation, also for an empty or
// unreadable stored hash (unknown account).
func verifyPassword(ctx context.Context, stored, password string) (bool, error) {
	if len(password) > maxPasswordBytes {
		return false, nil
	}
	salt, want, ok := make([]byte, 16), []byte(nil), false
	if rest, found := strings.CutPrefix(stored, argonPrefix); found {
		s, k, _ := strings.Cut(rest, "$")
		ds, err1 := base64.RawStdEncoding.DecodeString(s)
		dk, err2 := base64.RawStdEncoding.DecodeString(k)
		if err1 == nil && err2 == nil && len(dk) == argonKeyLen {
			salt, want, ok = ds, dk, true
		}
	}
	key, err := argonKey(ctx, password, salt)
	if err != nil {
		return false, err
	}
	return ok && subtle.ConstantTimeCompare(key, want) == 1, nil
}
