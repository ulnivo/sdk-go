package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
)

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func appendU32(b []byte, n uint32) []byte { return binary.BigEndian.AppendUint32(b, n) }

func appendText(b []byte, s string) []byte {
	b = appendU32(b, uint32(len(s)))
	return append(b, s...)
}

// versionedAAD builds version ‖ len(purpose) ‖ purpose ‖ len(identifier) ‖ identifier.
func versionedAAD(version byte, purpose, identifier string) []byte {
	aad := []byte{version}
	aad = appendText(aad, purpose)
	return appendText(aad, identifier)
}

// sealVersioned returns version ‖ nonce ‖ ciphertext ‖ tag.
func sealVersioned(version byte, key, nonce, plaintext []byte, purpose, identifier string) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	out := append([]byte{version}, nonce...)
	return gcm.Seal(out, nonce, plaintext, versionedAAD(version, purpose, identifier)), nil
}

// openVersioned reverses sealVersioned and refuses any other version byte.
func openVersioned(version byte, key, sealed []byte, purpose, identifier string) ([]byte, error) {
	if len(sealed) < 1+nonceSize+tagSize || sealed[0] != version {
		return nil, ErrOpen
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := sealed[1 : 1+nonceSize]
	plain, err := gcm.Open(nil, nonce, sealed[1+nonceSize:], versionedAAD(version, purpose, identifier))
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}
