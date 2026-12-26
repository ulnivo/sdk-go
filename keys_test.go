package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ulnivo/sdk-go/internal/fakeserver"
)

func TestARunningEngineGetsTheNewKeyWhenTheDriveKeyChanges(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	oldID := e.srv.AddFile("old.txt", "text/plain", []byte("before"))
	e.srv.ChangeKey(true)
	newID := e.srv.AddFile("new.txt", "text/plain", []byte("after"))

	files, err := e.eng.ListFiles(ctx, ListOptions{})
	if err != nil || len(files) != 2 || files[0].Err != nil || files[1].Err != nil {
		t.Fatalf("list = %+v, %v; want both files opened", files, err)
	}
	if got := e.srv.Requests("key-material"); got != 2 {
		t.Errorf("key material was asked for %d times, want once at the start and once for the list", got)
	}
	for id, want := range map[string]string{oldID: "before", newID: "after"} {
		var dst memFile
		if _, err := e.eng.Download(ctx, id, &dst, DownloadOptions{}); err != nil || string(dst.data) != want {
			t.Errorf("download %s = %q, %v", id, dst.data, err)
		}
	}
	if got := e.srv.Requests("key-material"); got != 2 {
		t.Errorf("a key that is already held was asked for again (%d requests)", got)
	}
}

func TestUploadUsesTheNewKeyWhenItChangesDuringTheTransfer(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize*3 + 1)
	changed := false
	file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "big.bin", Progress: func(p Progress) {
		if !changed {
			changed = true
			e.srv.ChangeKey(true)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if name, _, stored := e.srv.OpenFile(file.ID); name != "big.bin" || !bytes.Equal(stored, data) {
		t.Error("the stored file does not match")
	}
	if got := e.srv.Requests("/chunks/"); got != 4 {
		t.Errorf("%d chunk uploads, want 4: nothing is sent twice", got)
	}
}

func TestATokenWithoutTheNewKeyIsToldBeforeAnythingIsSent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.srv.ChangeKey(false)
	id := e.srv.AddFile("new.txt", "text/plain", []byte("after"))

	_, err := e.eng.Upload(ctx, strings.NewReader("hello"), 5, UploadOptions{Name: "a.txt"})
	if !errors.Is(err, ErrNewKeyNeeded) {
		t.Errorf("upload: %v, want ErrNewKeyNeeded", err)
	}
	if e.srv.Requests("PUT ") != 0 {
		t.Error("chunks were sent although the file could not be finished")
	}
	if _, err := e.eng.CreateFolder(ctx, "", "releases"); !errors.Is(err, ErrNewKeyNeeded) {
		t.Errorf("create folder: %v, want ErrNewKeyNeeded", err)
	}
	if _, err := e.eng.Download(ctx, id, &memFile{}, DownloadOptions{}); !errors.Is(err, ErrNewKeyNeeded) || errors.Is(err, ErrDamaged) {
		t.Errorf("download: %v, want ErrNewKeyNeeded and not ErrDamaged", err)
	}
	files, err := e.eng.ListFiles(ctx, ListOptions{})
	if err != nil || len(files) != 1 || !errors.Is(files[0].Err, ErrNewKeyNeeded) {
		t.Errorf("list = %+v, %v; want the file with ErrNewKeyNeeded", files, err)
	}
}

func TestFoldersFromBeforeAKeyChangeAreStillFoundByName(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made, err := e.eng.CreateFolder(ctx, "", "Releases")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.ChangeKey(true)
	// A new folder makes the engine learn the new key; the old folder keeps the hash made with the old one.
	if _, err := e.eng.CreateFolder(ctx, "", "other"); err != nil {
		t.Fatal(err)
	}
	path, err := e.eng.ResolveFolder(ctx, []string{"releases"}, FolderPathOptions{Create: true})
	if err != nil || path.ID != made.ID || len(path.Created) != 0 {
		t.Errorf("resolve = %+v, %v; want the folder that exists", path, err)
	}
}

func TestATokenThatLostTheDriveSaysSo(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	eng, err := openOrganization(t, srv, "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ChangeKey(true)
	srv.AddFile("new.txt", "text/plain", []byte("after"))
	srv.TokenDriveIDs = nil // the person was removed from the organization
	if _, err := eng.ListFiles(context.Background(), ListOptions{}); !errors.Is(err, ErrDriveNotAllowed) {
		t.Errorf("list: %v, want ErrDriveNotAllowed", err)
	}
}

func TestAFailedKeyRefreshIsReportedAsWhatItIs(t *testing.T) {
	e := newEnv(t)
	e.srv.ChangeKey(true)
	e.srv.AddFile("new.txt", "text/plain", []byte("after"))
	e.srv.Inject(pathHas("key-material"), fakeserver.Fault{Status: http.StatusUnauthorized, Code: "invalid_api_token"}, 1)
	if _, err := e.eng.ListFiles(context.Background(), ListOptions{}); ErrorCode(err) != "invalid_api_token" {
		t.Errorf("list: %v, want the server's own error", err)
	}
}
