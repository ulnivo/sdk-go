package api_test

import (
	"github.com/ulnivo/sdk-go/internal/api"
	"strconv"
	"testing"

	"github.com/ulnivo/sdk-go/internal/crypto"
)

func itoa(n int) string { return strconv.Itoa(n) }

// openChunk builds the chunk cipher of a stored file the way a reader with the account key does.
func openChunk(t *testing.T, f *fixture, fileID string) *crypto.ChunkCipher {
	t.Helper()
	files, err := f.client.ListFiles(t.Context(), "user-1", listAll)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range files.Items {
		if item.ID != fileID {
			continue
		}
		wrapped, _ := crypto.DecodeBase64URL(item.WrappedDataKey)
		key, err := crypto.UnwrapKey(f.srv.AccountKey, wrapped, crypto.PurposeFileKey, fileID)
		if err != nil {
			t.Fatal(err)
		}
		prefix, _ := crypto.DecodeBase64URL(item.NoncePrefix)
		cc, err := crypto.NewChunkCipher(key, prefix, fileID)
		if err != nil {
			t.Fatal(err)
		}
		return cc
	}
	t.Fatalf("file %s not listed", fileID)
	return nil
}

var listAll = api.ListFilesParams{}
