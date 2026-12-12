package crypto

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

const (
	// PurposeFolderKey is the purpose of a folder key wrapped by the drive key.
	PurposeFolderKey = "folder-key"

	// FolderNameHashSize is the size of a folder name hash.
	FolderNameHashSize = 32

	folderNameIndexInfo = "ulnivo/folder-name-index/v1"
)

// ErrInvalidFolderName means the folder name is empty or is not valid UTF-8.
var ErrInvalidFolderName = errors.New("ulnivo: a folder name must be non-empty text")

// FolderNameIndexKey derives the key that hashes folder names from the drive key (WIRE-FORMAT 7.1).
func FolderNameIndexKey(driveKey []byte) ([]byte, error) {
	if len(driveKey) != KeySize {
		return nil, ErrInvalidKey
	}
	return hkdf.Key(sha256.New, driveKey, nil, folderNameIndexInfo, KeySize)
}

// NormalizeFolderName gives the bytes a folder name is hashed as: NFC, default lowercase, NFC again.
// The name is not trimmed.
func NormalizeFolderName(name string) ([]byte, error) {
	if name == "" || !utf8.ValidString(name) {
		return nil, ErrInvalidFolderName
	}
	lowered := cases.Lower(language.Und).String(norm.NFC.String(name))
	return []byte(norm.NFC.String(lowered)), nil
}

// FolderNameHash is the HMAC-SHA256 of the normalized name under the index key.
func FolderNameHash(indexKey []byte, name string) ([]byte, error) {
	if len(indexKey) != KeySize {
		return nil, fmt.Errorf("%w: index key", ErrInvalidKey)
	}
	normalized, err := NormalizeFolderName(name)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, indexKey)
	mac.Write(normalized)
	return mac.Sum(nil), nil
}

// SealFolderName seals a folder's name with the folder key.
func SealFolderName(folderKey []byte, folderID, name string) ([]byte, error) {
	if name == "" || !utf8.ValidString(name) {
		return nil, ErrInvalidFolderName
	}
	text, err := marshalMetadata(struct {
		Name string `json:"name"`
	}{name})
	if err != nil {
		return nil, err
	}
	nonce, err := RandomBytes(nonceSize)
	if err != nil {
		return nil, err
	}
	return sealVersioned(metadataVersion, folderKey, nonce, text, PurposeFolderMetadata, folderID)
}
