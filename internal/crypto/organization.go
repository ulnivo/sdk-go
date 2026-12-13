package crypto

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
)

const (
	// PurposePrivateKey is the purpose of the account private key wrapped by the account key.
	PurposePrivateKey = "private-key"

	purposeOrganizationKey        = "organization-key"
	organizationSealInfo          = "ulnivo/organization-key-seal/v1"
	sealedOrganizationKeyVersion  = 1
	sealedOrganizationKeyByteSize = 1 + 65 + nonceSize + KeySize + tagSize
)

// OpenPrivateKey opens the account's wrapped private key (the 32-byte P-256 scalar). publicKeyText is the account
// public key as the server states it (base64url); it is the identifier the key is bound to (WIRE-FORMAT 5).
func OpenPrivateKey(accountKey, wrapped []byte, publicKeyText string) ([]byte, error) {
	return UnwrapKey(accountKey, wrapped, PurposePrivateKey, publicKeyText)
}

// OpenSealedOrganizationKey opens an organization key sealed to the member's public key (WIRE-FORMAT 11) for the given
// key version. Any failure, a wrong version included, is ErrOpen.
func OpenSealedOrganizationKey(privateScalar, recipientPublicKey, sealed []byte, keyVersion int) ([]byte, error) {
	if len(sealed) != sealedOrganizationKeyByteSize || sealed[0] != sealedOrganizationKeyVersion || keyVersion < 1 {
		return nil, ErrOpen
	}
	oneTimePublic := sealed[1:66]
	nonce := sealed[66 : 66+nonceSize]
	curve := ecdh.P256()
	private, err := curve.NewPrivateKey(privateScalar)
	if err != nil {
		return nil, ErrOpen
	}
	peer, err := curve.NewPublicKey(oneTimePublic)
	if err != nil {
		return nil, ErrOpen
	}
	shared, err := private.ECDH(peer)
	if err != nil {
		return nil, ErrOpen
	}
	sealingKey, err := sealingKeyOf(shared, oneTimePublic, recipientPublicKey)
	if err != nil {
		return nil, ErrOpen
	}
	gcm, err := newGCM(sealingKey)
	if err != nil {
		return nil, ErrOpen
	}
	key, err := gcm.Open(nil, nonce, sealed[66+nonceSize:], organizationSealAAD(recipientPublicKey, keyVersion))
	if err != nil || len(key) != KeySize {
		return nil, ErrOpen
	}
	return key, nil
}

// SealOrganizationKey seals an organization key to a public key. The SDK never needs it; tests and the fake server
// use it to make the same bytes the website makes.
func SealOrganizationKey(recipientPublicKey, organizationKey []byte, keyVersion int) ([]byte, error) {
	curve := ecdh.P256()
	recipient, err := curve.NewPublicKey(recipientPublicKey)
	if err != nil {
		return nil, fmt.Errorf("recipient public key: %w", err)
	}
	oneTime, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := oneTime.ECDH(recipient)
	if err != nil {
		return nil, err
	}
	oneTimePublic := oneTime.PublicKey().Bytes()
	sealingKey, err := sealingKeyOf(shared, oneTimePublic, recipientPublicKey)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(sealingKey)
	if err != nil {
		return nil, err
	}
	nonce, err := RandomBytes(nonceSize)
	if err != nil {
		return nil, err
	}
	out := append([]byte{sealedOrganizationKeyVersion}, oneTimePublic...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, organizationKey, organizationSealAAD(recipientPublicKey, keyVersion)), nil
}

// NewKeyPair makes an account key pair: the private scalar and the 65-byte public key. Tests use it.
func NewKeyPair() (privateScalar, publicKey []byte, err error) {
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return private.Bytes(), private.PublicKey().Bytes(), nil
}

func sealingKeyOf(shared, oneTimePublic, recipientPublic []byte) ([]byte, error) {
	info := append(append([]byte(organizationSealInfo), oneTimePublic...), recipientPublic...)
	return hkdf.Key(sha256.New, shared, nil, string(info), KeySize)
}

func organizationSealAAD(recipientPublicKey []byte, keyVersion int) []byte {
	aad := versionedAAD(sealedOrganizationKeyVersion, purposeOrganizationKey, EncodeBase64URL(recipientPublicKey))
	return appendU32(aad, uint32(keyVersion))
}
