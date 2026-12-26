package crypto

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func loadVectors(t *testing.T) (v struct {
	SpecVersion int `json:"specVersion"`
	Chunks      []struct {
		Name, FileKey, NoncePrefix, FileIdentifier, Plaintext, Sealed string
		ChunkIndex                                                    uint32
	}
	ChunkRefusals []struct {
		Name, FileKey, NoncePrefix, FileIdentifier, Sealed string
		ChunkIndex                                         uint32
	}
	WrappedKeys []struct {
		Name, WrappingKey, Nonce, Key, Purpose, Identifier, Wrapped string
	}
	WrappedKeyRefusals []struct {
		Name, WrappingKey, Purpose, Identifier, Wrapped string
	}
	FileMetadata []struct {
		Name, FileKey, FileIdentifier, JSONText, Sealed string
		Metadata                                        FileMetadata
	}
	FolderMetadata []struct {
		FolderKey, FolderIdentifier, FolderName, Sealed string
	}
	TagMetadata []struct {
		TagKey, TagIdentifier, TagName, TagColor, Sealed string
	}
	MetadataRefusals []struct {
		Name, Key, Purpose, Identifier, Sealed string
	}
	Base64URL struct {
		Encodings []struct{ Bytes, Text string }
		Rejected  []struct{ Name, Text string }
	} `json:"base64Url"`
	FolderNameHashes []struct {
		Name, DriveKey, FolderName, IndexKey, Normalized, Hash string
	}
	APITokens []struct {
		Name, UnlockPart, AuthenticatedText, TokenText, TokenHash, WrappingKey string
		DriveKeys                                                              []struct {
			DriveID, Identifier, DriveKey, Wrapped string
			KeyVersion                             int
		}
	} `json:"apiTokens"`
}) {
	t.Helper()
	raw, err := os.ReadFile("../../spec/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.SpecVersion != 1 {
		t.Fatalf("specVersion = %d, test written for 1", v.SpecVersion)
	}
	return v
}

func TestVectorChunks(t *testing.T) {
	v := loadVectors(t)
	for _, c := range v.Chunks {
		t.Run(c.Name, func(t *testing.T) {
			cc, err := NewChunkCipher(unhex(t, c.FileKey), unhex(t, c.NoncePrefix), c.FileIdentifier)
			if err != nil {
				t.Fatal(err)
			}
			plain, sealed := unhex(t, c.Plaintext), unhex(t, c.Sealed)
			if got := cc.Seal(nil, c.ChunkIndex, plain); !bytes.Equal(got, sealed) {
				t.Errorf("seal = %x, want %x", got, sealed)
			}
			got, err := cc.Open(nil, c.ChunkIndex, sealed)
			if err != nil || !bytes.Equal(got, plain) {
				t.Errorf("open = %x, %v", got, err)
			}
			inPlace, err := cc.Open(append([]byte(nil), sealed...)[:0], c.ChunkIndex, append([]byte(nil), sealed...))
			if err != nil || !bytes.Equal(inPlace, plain) {
				t.Errorf("open in place = %x, %v", inPlace, err)
			}
		})
	}
}

func TestVectorChunkRefusals(t *testing.T) {
	v := loadVectors(t)
	for _, c := range v.ChunkRefusals {
		t.Run(c.Name, func(t *testing.T) {
			cc, err := NewChunkCipher(unhex(t, c.FileKey), unhex(t, c.NoncePrefix), c.FileIdentifier)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := cc.Open(nil, c.ChunkIndex, unhex(t, c.Sealed)); err == nil || got != nil {
				t.Errorf("opened %x, want refusal", got)
			}
		})
	}
}

func TestVectorWrappedKeys(t *testing.T) {
	v := loadVectors(t)
	for _, w := range v.WrappedKeys {
		t.Run(w.Name, func(t *testing.T) {
			wrapped := unhex(t, w.Wrapped)
			got, err := wrapKeyWithNonce(unhex(t, w.WrappingKey), unhex(t, w.Key), unhex(t, w.Nonce), w.Purpose, w.Identifier)
			if err != nil || !bytes.Equal(got, wrapped) {
				t.Errorf("wrap = %x, %v", got, err)
			}
			key, err := UnwrapKey(unhex(t, w.WrappingKey), wrapped, w.Purpose, w.Identifier)
			if err != nil || !bytes.Equal(key, unhex(t, w.Key)) {
				t.Errorf("unwrap = %x, %v", key, err)
			}
		})
	}
	for _, w := range v.WrappedKeyRefusals {
		t.Run("refuse "+w.Name, func(t *testing.T) {
			if key, err := UnwrapKey(unhex(t, w.WrappingKey), unhex(t, w.Wrapped), w.Purpose, w.Identifier); err == nil || key != nil {
				t.Errorf("opened %x, want refusal", key)
			}
		})
	}
}

func TestVectorMetadata(t *testing.T) {
	v := loadVectors(t)
	for _, m := range v.FileMetadata {
		t.Run(m.Name, func(t *testing.T) {
			key, sealed := unhex(t, m.FileKey), unhex(t, m.Sealed)
			got, err := OpenFileMetadata(key, sealed, m.FileIdentifier)
			if err != nil || got != m.Metadata {
				t.Fatalf("open = %+v, %v; want %+v", got, err, m.Metadata)
			}
			text, err := marshalMetadata(m.Metadata)
			if err != nil || string(text) != m.JSONText {
				t.Errorf("json = %q, %v; want %q", text, err, m.JSONText)
			}
			again, err := SealFileMetadata(key, m.FileIdentifier, m.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			if back, err := OpenFileMetadata(key, again, m.FileIdentifier); err != nil || back != m.Metadata {
				t.Errorf("round trip = %+v, %v", back, err)
			}
		})
	}
	for _, f := range v.FolderMetadata {
		name, err := OpenFolderName(unhex(t, f.FolderKey), unhex(t, f.Sealed), f.FolderIdentifier)
		if err != nil || name != f.FolderName {
			t.Errorf("folder = %q, %v; want %q", name, err, f.FolderName)
		}
	}
	for _, g := range v.TagMetadata {
		name, color, err := OpenTag(unhex(t, g.TagKey), unhex(t, g.Sealed), g.TagIdentifier)
		if err != nil || name != g.TagName || color != g.TagColor {
			t.Errorf("tag = %q %q, %v", name, color, err)
		}
	}
}

func TestVectorMetadataRefusals(t *testing.T) {
	v := loadVectors(t)
	for _, r := range v.MetadataRefusals {
		t.Run(r.Name, func(t *testing.T) {
			key, sealed := unhex(t, r.Key), unhex(t, r.Sealed)
			var err error
			switch r.Purpose {
			case PurposeFileMetadata:
				_, err = OpenFileMetadata(key, sealed, r.Identifier)
			case PurposeFolderMetadata:
				_, err = OpenFolderName(key, sealed, r.Identifier)
			case PurposeTagMetadata:
				_, _, err = OpenTag(key, sealed, r.Identifier)
			case "file-thumbnail":
				t.Skip("the SDK does not open thumbnails")
			default:
				t.Fatalf("unknown purpose %q", r.Purpose)
			}
			if err == nil {
				t.Error("opened, want refusal")
			}
		})
	}
}

func TestMetadataValidation(t *testing.T) {
	key := bytes.Repeat([]byte{7}, KeySize)
	cases := map[string]string{
		"not an object":      `[1]`,
		"missing size":       `{"name":"a","contentType":"b","chunkCount":1}`,
		"name not text":      `{"name":1,"contentType":"b","plaintextSize":1,"chunkCount":1}`,
		"negative size":      `{"name":"a","contentType":"b","plaintextSize":-1,"chunkCount":1}`,
		"fraction":           `{"name":"a","contentType":"b","plaintextSize":1.5,"chunkCount":1}`,
		"above 2^53-1":       `{"name":"a","contentType":"b","plaintextSize":9007199254740992,"chunkCount":1}`,
		"size as text":       `{"name":"a","contentType":"b","plaintextSize":"1","chunkCount":1}`,
		"invalid utf-8 text": "{\"name\":\"\xff\",\"contentType\":\"b\",\"plaintextSize\":1,\"chunkCount\":1}",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			sealed, err := sealVersioned(metadataVersion, key, bytes.Repeat([]byte{1}, nonceSize), []byte(text), PurposeFileMetadata, "f")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := OpenFileMetadata(key, sealed, "f"); err == nil {
				t.Error("accepted")
			}
		})
	}
	ok := `{"extra":true,"chunkCount":2,"plaintextSize":3.0,"contentType":"b","name":"a"}`
	sealed, _ := sealVersioned(metadataVersion, key, bytes.Repeat([]byte{1}, nonceSize), []byte(ok), PurposeFileMetadata, "f")
	if m, err := OpenFileMetadata(key, sealed, "f"); err != nil || m.PlaintextSize != 3 || m.ChunkCount != 2 {
		t.Errorf("reordered fields = %+v, %v", m, err)
	}
}

func TestVectorBase64URL(t *testing.T) {
	v := loadVectors(t)
	for _, e := range v.Base64URL.Encodings {
		if got := EncodeBase64URL(unhex(t, e.Bytes)); got != e.Text {
			t.Errorf("encode %s = %q, want %q", e.Bytes, got, e.Text)
		}
		got, err := DecodeBase64URL(e.Text)
		if err != nil || !bytes.Equal(got, unhex(t, e.Bytes)) {
			t.Errorf("decode %q = %x, %v", e.Text, got, err)
		}
	}
	for _, r := range v.Base64URL.Rejected {
		if got, err := DecodeBase64URL(r.Text); err == nil {
			t.Errorf("%s: decoded %q to %x", r.Name, r.Text, got)
		}
	}
}

func TestVectorAPITokens(t *testing.T) {
	v := loadVectors(t)
	for _, a := range v.APITokens {
		t.Run(a.Name, func(t *testing.T) {
			token, err := ParseToken(a.TokenText)
			if err != nil {
				t.Fatal(err)
			}
			if token.Bearer() != a.AuthenticatedText {
				t.Errorf("bearer = %q, want %q", token.Bearer(), a.AuthenticatedText)
			}
			if hash := token.Hash(); hex.EncodeToString(hash[:]) != a.TokenHash {
				t.Errorf("hash = %x, want %s", hash, a.TokenHash)
			}
			wrapping, err := UnlockKey(unhex(t, a.UnlockPart))
			if err != nil || !bytes.Equal(wrapping, unhex(t, a.WrappingKey)) {
				t.Errorf("unlock key = %x, %v", wrapping, err)
			}
			if len(a.DriveKeys) == 0 {
				t.Fatal("no drive keys to check")
			}
			for _, d := range a.DriveKeys {
				if got := DriveKeyIdentifier(d.DriveID, d.KeyVersion); got != d.Identifier {
					t.Errorf("identifier = %q, want %q", got, d.Identifier)
				}
				wrapped := unhex(t, d.Wrapped)
				key, err := token.OpenDriveKey(d.DriveID, d.KeyVersion, wrapped)
				if err != nil || !bytes.Equal(key, unhex(t, d.DriveKey)) {
					t.Errorf("drive key = %x, %v", key, err)
				}
				if _, err := token.OpenDriveKey(d.DriveID, d.KeyVersion+1, wrapped); err == nil {
					t.Error("opened as another version")
				}
				if _, err := token.OpenDriveKey("another-drive", d.KeyVersion, wrapped); err == nil {
					t.Error("opened as the key of another drive")
				}
			}
		})
	}
}

func TestParseTokenRefusals(t *testing.T) {
	v := loadVectors(t)
	good := v.APITokens[0].TokenText
	for name, text := range map[string]string{
		"empty":         "",
		"no prefix":     good[len("ulnivo_pat_"):],
		"no dot":        "ulnivo_pat_" + v.APITokens[0].AuthenticatedText[len("ulnivo_pat_"):],
		"short unlock":  good[:len(good)-1],
		"padded unlock": good + "=",
	} {
		if _, err := ParseToken(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	token, _ := ParseToken(good)
	if s := token.String(); s != "ulnivo_pat_[redacted]" {
		t.Errorf("String leaks: %q", s)
	}
}
