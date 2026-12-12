package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestCreateAndFindFolder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made, err := e.eng.CreateFolder(ctx, "", "Releases")
	if err != nil {
		t.Fatal(err)
	}
	if made.ID == "" || made.Name != "Releases" || made.ParentID != "" {
		t.Fatalf("made = %+v", made)
	}
	// Capitals and accent form do not matter when looking a name up.
	found, err := e.eng.FindFolder(ctx, RootFolder, "rELEASES")
	if err != nil || found.ID != made.ID {
		t.Fatalf("found = %+v, %v", found, err)
	}
	if _, err := e.eng.FindFolder(ctx, RootFolder, "other"); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("missing folder: %v", err)
	}
	if _, err := e.eng.CreateFolder(ctx, "", "RELEASES"); !errors.Is(err, ErrFolderExists) {
		t.Fatalf("same name again: %v", err)
	}
	// The same name in another folder is fine.
	if _, err := e.eng.CreateFolder(ctx, made.ID, "releases"); err != nil {
		t.Fatalf("same name inside: %v", err)
	}
	if _, err := e.eng.CreateFolder(ctx, "", ""); !errors.Is(err, ErrInvalidFolderName) {
		t.Fatalf("empty name: %v", err)
	}
}

func TestFindFolderLooksUpByHashOnly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.eng.CreateFolder(ctx, "", "releases"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.FindFolder(ctx, RootFolder, "releases"); err != nil {
		t.Fatal(err)
	}
	if got := e.srv.Requests("GET /drives/user-1/folders"); got != 1 {
		t.Fatalf("folder list requests = %d", got)
	}
}

func TestListFoldersDecryptsNames(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	parent, err := e.eng.CreateFolder(ctx, "", "releases")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.CreateFolder(ctx, parent.ID, "desktop"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.CreateFolder(ctx, "", "Ünï"); err != nil {
		t.Fatal(err)
	}
	all, err := e.eng.ListFolders(ctx, ListFoldersOptions{})
	if err != nil || len(all) != 3 {
		t.Fatalf("all = %+v, %v", all, err)
	}
	top, err := e.eng.ListFolders(ctx, ListFoldersOptions{ParentID: RootFolder})
	if err != nil || len(top) != 2 {
		t.Fatalf("top = %+v, %v", top, err)
	}
	inside, err := e.eng.ListFolders(ctx, ListFoldersOptions{ParentID: parent.ID})
	if err != nil || len(inside) != 1 || inside[0].Name != "desktop" || inside[0].ParentID != parent.ID || inside[0].Err != nil {
		t.Fatalf("inside = %+v, %v", inside, err)
	}
}

func TestResolveFolderCreatesMissingPath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	got, err := e.eng.ResolveFolder(ctx, []string{"releases", "desktop"}, FolderPathOptions{Create: true})
	if err != nil || len(got.Created) != 2 || got.ID == "" {
		t.Fatalf("first = %+v, %v", got, err)
	}
	again, err := e.eng.ResolveFolder(ctx, []string{"Releases", "DESKTOP"}, FolderPathOptions{Create: true})
	if err != nil || again.ID != got.ID || len(again.Created) != 0 {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if e.srv.Folders() != 2 {
		t.Fatalf("folders = %d", e.srv.Folders())
	}
	top, err := e.eng.ResolveFolder(ctx, nil, FolderPathOptions{})
	if err != nil || top.ID != "" {
		t.Fatalf("top = %+v, %v", top, err)
	}
}

func TestResolveFolderWithoutCreateStopsAtMissing(t *testing.T) {
	e := newEnv(t)
	if _, err := e.eng.CreateFolder(context.Background(), "", "releases"); err != nil {
		t.Fatal(err)
	}
	_, err := e.eng.ResolveFolder(context.Background(), []string{"releases", "desktop"}, FolderPathOptions{})
	if !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("err = %v", err)
	}
	if e.srv.Folders() != 1 {
		t.Fatal("a folder was made without Create")
	}
}

// Someone else makes the folder between our lookup and our create: the 409 means "use theirs".
func TestResolveFolderUsesFolderMadeInTheMeantime(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var rival Folder
	e.srv.BeforeCreateFolder = func() {
		e.srv.BeforeCreateFolder = nil
		var err error
		if rival, err = e.eng.CreateFolder(ctx, "", "releases"); err != nil {
			t.Error(err)
		}
	}
	got, err := e.eng.ResolveFolder(ctx, []string{"releases"}, FolderPathOptions{Create: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != rival.ID || len(got.Created) != 0 || e.srv.Folders() != 1 {
		t.Fatalf("got %+v, rival %+v, folders %d", got, rival, e.srv.Folders())
	}
}

func TestFolderScopeErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.srv.Scopes = []string{"read", "upload"}
	_, err := e.eng.CreateFolder(ctx, "", "releases")
	if !errors.Is(err, ErrMissingScope) || ErrorCode(err) != "insufficient_scope" || !bytes.Contains([]byte(err.Error()), []byte(`"folder"`)) {
		t.Fatalf("create without folder scope: %v", err)
	}
	e.srv.Scopes = []string{"folder", "upload"}
	if _, err := e.eng.FindFolder(ctx, RootFolder, "releases"); !errors.Is(err, ErrMissingScope) || !bytes.Contains([]byte(err.Error()), []byte(`"read"`)) {
		t.Fatalf("find without read scope: %v", err)
	}
	if _, err := e.eng.ListFolders(ctx, ListFoldersOptions{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("list without read scope: %v", err)
	}
}

func TestUploadIntoCreatedFolder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	path, err := e.eng.ResolveFolder(ctx, []string{"releases"}, FolderPathOptions{Create: true})
	if err != nil {
		t.Fatal(err)
	}
	data := randomData(100)
	file, err := e.eng.Upload(ctx, bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "app.zip", FolderID: path.ID})
	if err != nil {
		t.Fatal(err)
	}
	if file.FolderID != path.ID {
		t.Fatalf("file = %+v", file)
	}
}
