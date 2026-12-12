package crypto

const (
	wrappedKeyVersion = 2

	PurposeFileKey = "file-key"
)

// WrapKey wraps a 32-byte key under wrappingKey (wrapped key format v2).
func WrapKey(wrappingKey, key []byte, purpose, identifier string) ([]byte, error) {
	nonce, err := RandomBytes(nonceSize)
	if err != nil {
		return nil, err
	}
	return wrapKeyWithNonce(wrappingKey, key, nonce, purpose, identifier)
}

func wrapKeyWithNonce(wrappingKey, key, nonce []byte, purpose, identifier string) ([]byte, error) {
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	return sealVersioned(wrappedKeyVersion, wrappingKey, nonce, key, purpose, identifier)
}

// UnwrapKey opens a wrapped key; the result is always 32 bytes.
func UnwrapKey(wrappingKey, wrapped []byte, purpose, identifier string) ([]byte, error) {
	key, err := openVersioned(wrappedKeyVersion, wrappingKey, wrapped, purpose, identifier)
	if err != nil {
		return nil, err
	}
	if len(key) != KeySize {
		return nil, ErrOpen
	}
	return key, nil
}
