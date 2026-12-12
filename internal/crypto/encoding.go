package crypto

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
)

const (
	KeySize         = 32
	NoncePrefixSize = 8
	nonceSize       = 12
	tagSize         = 16
)

var (
	// ErrInvalidEncoding is returned for text that is not strict base64url.
	ErrInvalidEncoding = errors.New("ulnivo: invalid base64url text")
	// ErrInvalidKey is returned for a key of the wrong length.
	ErrInvalidKey = errors.New("ulnivo: key must be 32 bytes")
	// ErrOpen is returned when sealed data fails to open: damaged or foreign data.
	ErrOpen = errors.New("ulnivo: sealed data does not open")
)

var strictBase64URL = base64.RawURLEncoding.Strict()

// EncodeBase64URL writes b as base64url without padding.
func EncodeBase64URL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeBase64URL reads strict base64url without padding.
func DecodeBase64URL(s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		if !isBase64URLChar(s[i]) {
			return nil, ErrInvalidEncoding
		}
	}
	b, err := strictBase64URL.DecodeString(s)
	if err != nil {
		return nil, ErrInvalidEncoding
	}
	return b, nil
}

func isBase64URLChar(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// RandomBytes returns n bytes from the operating system's random generator.
func RandomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("ulnivo: random bytes: %w", err)
	}
	return b, nil
}
