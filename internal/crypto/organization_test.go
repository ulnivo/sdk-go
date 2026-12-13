package crypto

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

type sealedVectors struct {
	SealedOrganizationKeys []struct {
		Name, RecipientPrivateScalar, RecipientPublicKey, OrganizationKey, Sealed string
		KeyVersion                                                                int
	}
	SealedOrganizationKeyRefusals []struct {
		Name, RecipientPrivateScalar, RecipientPublicKey, Sealed string
		KeyVersion                                               int
	}
}

func loadSealedVectors(t *testing.T) sealedVectors {
	t.Helper()
	raw, err := os.ReadFile("../../spec/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v sealedVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOpenSealedOrganizationKey_OpensTheSpecVectors(t *testing.T) {
	v := loadSealedVectors(t)
	if len(v.SealedOrganizationKeys) == 0 || len(v.SealedOrganizationKeyRefusals) == 0 {
		t.Fatal("no vectors")
	}
	for _, c := range v.SealedOrganizationKeys {
		got, err := OpenSealedOrganizationKey(unhex(t, c.RecipientPrivateScalar), unhex(t, c.RecipientPublicKey), unhex(t, c.Sealed), c.KeyVersion)
		if err != nil || !bytes.Equal(got, unhex(t, c.OrganizationKey)) {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
	for _, c := range v.SealedOrganizationKeyRefusals {
		if _, err := OpenSealedOrganizationKey(unhex(t, c.RecipientPrivateScalar), unhex(t, c.RecipientPublicKey), unhex(t, c.Sealed), c.KeyVersion); !errors.Is(err, ErrOpen) {
			t.Errorf("%s: error %v, want ErrOpen", c.Name, err)
		}
	}
}

func TestSealOrganizationKey_RoundTripsAndBindsTheVersion(t *testing.T) {
	scalar, public, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, _ := RandomBytes(KeySize)
	sealed, err := SealOrganizationKey(public, key, 3)
	if err != nil || len(sealed) != 126 {
		t.Fatalf("seal: %d bytes, %v", len(sealed), err)
	}
	if got, err := OpenSealedOrganizationKey(scalar, public, sealed, 3); err != nil || !bytes.Equal(got, key) {
		t.Errorf("open: %v", err)
	}
	if _, err := OpenSealedOrganizationKey(scalar, public, sealed, 2); !errors.Is(err, ErrOpen) {
		t.Errorf("another version: %v, want ErrOpen", err)
	}
}
