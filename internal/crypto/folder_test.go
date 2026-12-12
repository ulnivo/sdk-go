package crypto

import (
	"bytes"
	"testing"
)

func TestVectorFolderNameHashes(t *testing.T) {
	v := loadVectors(t)
	if len(v.FolderNameHashes) == 0 {
		t.Fatal("no folderNameHashes vectors")
	}
	for _, c := range v.FolderNameHashes {
		t.Run(c.Name, func(t *testing.T) {
			indexKey, err := FolderNameIndexKey(unhex(t, c.DriveKey))
			if err != nil || !bytes.Equal(indexKey, unhex(t, c.IndexKey)) {
				t.Fatalf("index key = %x, %v", indexKey, err)
			}
			name := string(unhex(t, c.FolderName))
			normalized, err := NormalizeFolderName(name)
			if err != nil || !bytes.Equal(normalized, unhex(t, c.Normalized)) {
				t.Errorf("normalized = %x, %v", normalized, err)
			}
			hash, err := FolderNameHash(indexKey, name)
			if err != nil || !bytes.Equal(hash, unhex(t, c.Hash)) {
				t.Errorf("hash = %x, %v", hash, err)
			}
		})
	}
}

func TestFolderNameRefusals(t *testing.T) {
	key := bytes.Repeat([]byte{1}, KeySize)
	for name, text := range map[string]string{"empty": "", "not UTF-8": "a\xffb"} {
		if _, err := FolderNameHash(key, text); err == nil {
			t.Errorf("%s: hashed", name)
		}
		if _, err := SealFolderName(key, "id", text); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
	if _, err := FolderNameIndexKey(key[:5]); err == nil {
		t.Error("short drive key accepted")
	}
}

func TestSealedFolderNameOpens(t *testing.T) {
	key := bytes.Repeat([]byte{7}, KeySize)
	sealed, err := SealFolderName(key, "folder-1", `desktop "v2" <b>`)
	if err != nil {
		t.Fatal(err)
	}
	if name, err := OpenFolderName(key, sealed, "folder-1"); err != nil || name != `desktop "v2" <b>` {
		t.Fatalf("name = %q, %v", name, err)
	}
	if _, err := OpenFolderName(key, sealed, "other-folder"); err == nil {
		t.Error("opened under another folder id")
	}
}
