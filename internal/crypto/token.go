package crypto

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"
)

const (
	tokenPrefix          = "ulnivo_pat_"
	tokenUnlockInfo      = "ulnivo/api-token-unlock/v1"
	encodedKeyTextLength = 43

	// PurposeAPITokenDriveKey is the purpose of a drive key wrapped for one API token.
	PurposeAPITokenDriveKey = "drive-key/api-token"
)

var ErrInvalidToken = errors.New("ulnivo: not a valid API token (expected ulnivo_pat_<authPart>.<unlockPart>)")

// Token is a parsed API token. Its text never appears in String or error output.
type Token struct {
	authPart string
	unlock   []byte
}

// ParseToken parses ulnivo_pat_<authPart>.<unlockPart>.
func ParseToken(text string) (Token, error) {
	text = strings.TrimSpace(text)
	body, ok := strings.CutPrefix(text, tokenPrefix)
	if !ok {
		return Token{}, ErrInvalidToken
	}
	authPart, unlockPart, ok := strings.Cut(body, ".")
	if !ok || len(authPart) != encodedKeyTextLength || len(unlockPart) != encodedKeyTextLength {
		return Token{}, ErrInvalidToken
	}
	if auth, err := DecodeBase64URL(authPart); err != nil || len(auth) != KeySize {
		return Token{}, ErrInvalidToken
	}
	unlock, err := DecodeBase64URL(unlockPart)
	if err != nil || len(unlock) != KeySize {
		return Token{}, ErrInvalidToken
	}
	return Token{authPart: authPart, unlock: unlock}, nil
}

// Bearer is the only part of the token the server may see.
func (t Token) Bearer() string { return tokenPrefix + t.authPart }

// Hash is what the server stores for this token.
func (t Token) Hash() [sha256.Size]byte { return sha256.Sum256([]byte(t.Bearer())) }

func (t Token) String() string { return "ulnivo_pat_[redacted]" }

// OpenDriveKey opens one version of a drive's key from the copy the server keeps for this token.
func (t Token) OpenDriveKey(driveID string, keyVersion int, wrapped []byte) ([]byte, error) {
	key, err := UnlockKey(t.unlock)
	if err != nil {
		return nil, err
	}
	return UnwrapKey(key, wrapped, PurposeAPITokenDriveKey, DriveKeyIdentifier(driveID, keyVersion))
}

// DriveKeyIdentifier names the drive and the version a token's drive key is bound to.
func DriveKeyIdentifier(driveID string, keyVersion int) string {
	return strings.ToLower(driveID) + "/" + strconv.Itoa(keyVersion)
}

// UnlockKey derives the wrapping key from an unlock part.
func UnlockKey(unlockPart []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, unlockPart, nil, tokenUnlockInfo, KeySize)
}
