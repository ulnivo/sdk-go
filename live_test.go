package ulnivo_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ulnivo/sdk-go"
)

// TestLiveServer runs against a real server when ULNIVO_BASE_URL and ULNIVO_TOKEN are set (token needs read and
// upload scopes). The uploaded test file cannot be deleted with these scopes; remove it in the web app.
func TestLiveServer(t *testing.T) {
	baseURL, token := os.Getenv("ULNIVO_BASE_URL"), os.Getenv("ULNIVO_TOKEN")
	if baseURL == "" || token == "" {
		t.Skip("set ULNIVO_BASE_URL and ULNIVO_TOKEN to run against a real server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	eng, err := ulnivo.Open(ctx, ulnivo.Config{BaseURL: baseURL, Token: token})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer eng.Close()
	if _, err := eng.ListFiles(ctx, ulnivo.ListOptions{}); err != nil {
		t.Fatalf("list: %v", err)
	}

	data := make([]byte, 1<<20+17)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ulnivo-livetest-%d.bin", time.Now().Unix())
	uploaded, err := eng.Upload(ctx, bytes.NewReader(data), int64(len(data)), ulnivo.UploadOptions{Name: name})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	t.Logf("uploaded %s as %s", name, uploaded.ID)

	path, _, err := eng.DownloadToFolder(ctx, uploaded.ID, t.TempDir(), ulnivo.FolderDownloadOptions{})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatal("downloaded bytes differ from what was uploaded")
	}
}
