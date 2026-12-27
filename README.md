# sdk-go

Go SDK (transfer engine) for [Ulnivo](https://github.com/ulnivo). With an API token it encrypts and uploads files, and downloads and decrypts them with parallel chunks, retries and resume. It has no command-line or UI code, so a CLI or desktop app can import it.

All cryptography runs on your device; the server only sees sealed bytes. The SDK follows the Ulnivo wire format (`spec/WIRE-FORMAT.md`) and the `sdk` endpoints of `spec/openapi.yaml`, and is checked against the shared test vectors in `spec/vectors.json`.

> Ulnivo is a free service with no promises: limits and the API may change or stop. Keep your own copies of anything you cannot lose.

## Install

```
go get github.com/ulnivo/sdk-go
```

Requires Go 1.24 or newer. The only dependency is `golang.org/x/text` (Unicode normalization for folder name hashes).

## Usage

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/ulnivo/sdk-go"
)

func main() {
	ctx := context.Background()

	// The token is ulnivo_pat_<authPart>.<unlockPart>; only the part before the dot is sent to the server.
	eng, err := ulnivo.Open(ctx, ulnivo.Config{
		BaseURL: "https://your-ulnivo-server",
		Token:   os.Getenv("ULNIVO_TOKEN"),
	})
	if err != nil {
		log.Fatal(err)
	}
	defer eng.Close()

	// Upload a file.
	f, _ := os.Open("notes.txt")
	defer f.Close()
	info, _ := f.Stat()
	uploaded, err := eng.Upload(ctx, f, info.Size(), ulnivo.UploadOptions{Name: "notes.txt"})
	if err != nil {
		log.Fatal(err)
	}

	// List files with decrypted names.
	files, err := eng.ListFiles(ctx, ulnivo.ListOptions{})
	if err != nil {
		log.Fatal(err)
	}
	for _, file := range files {
		fmt.Println(file.ID, file.Name, file.Size)
	}

	// Download into a folder: safe file name, resume after a restart, never overwrites.
	path, _, err := eng.DownloadToFolder(ctx, uploaded.ID, "downloads", ulnivo.FolderDownloadOptions{
		Progress: func(p ulnivo.Progress) { fmt.Printf("%d/%d bytes\n", p.BytesDone, p.BytesTotal) },
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("saved to", path)
}
```

`Download` writes into any `io.WriterAt` if you want to manage the destination yourself.

`Close` erases the keys from memory and may be called at any time. From then on every call that needs a key returns `ErrClosed`, and a transfer that is running ends with `ErrClosed` before its next chunk.

### Resuming a download

`DownloadToFolder` keeps `<name>.ulnivo-part` and a small `.json` record next to it until the file is complete. If the download stops (error, cancel, crash, app closed), call it again with the same file id and folder: chunks already finished are read back from the part file, checked against the hash recorded when they were written, and skipped; any that no longer match, and all that are missing, are fetched again within the server's limits. If the record is unreadable, the part file has the wrong size or is gone, or the file changed on the server, the download starts over and does not fail. `Progress` counts the finished chunks from the first call. A finished download leaves only the file.

```go
// For a Resume button: is there something to continue, and how far did it get?
if p, ok := ulnivo.FindPartialDownload(file, dir); ok {
	fmt.Printf("%d of %d chunks done (%d of %d bytes)\n", p.ChunksDone, p.ChunksTotal, p.BytesDone, p.BytesTotal)
}
// Give up on it and delete the part file and record.
err := ulnivo.DiscardPartialDownload(file, dir)
```

Both take the `File` you got from `ListFiles` (or from an earlier `DownloadToFolder`) and read local files only.

### Downloading a share link

A share link needs no API token. The SDK sends none, and the server never gets the key in the link.

```go
link, err := ulnivo.ParseShareLink(text) // https://…/s?token=…#… or ulnivo://share/…/…
if err != nil {
	log.Fatal(err)
}
// link.Site is the address in the link. The SDK never connects to it, only to BaseURL: compare the two first.
share, err := ulnivo.OpenShare(ctx, ulnivo.Config{BaseURL: "https://your-ulnivo-server"}, link)
if err != nil {
	log.Fatal(err) // ErrShareNotFound: removed, expired, or the file is gone; ErrShareKey: the link is incomplete
}
fmt.Println(share.File().Name, share.File().Size)
path, _, err := share.DownloadToFolder(ctx, "downloads", ulnivo.FolderDownloadOptions{})
```

The file comes over one connection, like in a browser, and a stopped download continues when the same link is downloaded into the same folder again. The name comes from whoever shares the file: show it with the size, and ask, before you download something a link brought.

## Drives and keys

A token carries the keys of the drives it was made for and nothing else, so it cannot open the rest of the account. `Config.DriveID` chooses the drive (by name or id) when there are several; `ListDrives` shows them.

A drive gets a new key when someone is removed from an organization or when the owner replaces their keys. A running `Engine` notices this and fetches the new key by itself, also in the middle of an upload. When the token has not received the new key yet, calls return `ErrNewKeyNeeded`: opening Ulnivo in the browser once adds it. Only a browser can do that, because the server never sees the keys.

## Folders

Folder names are sealed like file names; the server only sees a keyed name hash, which is how it refuses two folders with the same name in one folder (capitals and accent form do not matter).

```go
// Find "releases/desktop", making what is missing. Needs the read and folder scopes.
path, err := eng.ResolveFolder(ctx, []string{"releases", "desktop"}, ulnivo.FolderPathOptions{Create: true})
if err != nil {
	log.Fatal(err)
}
fmt.Println("folder id:", path.ID, "made:", path.Created)

eng.Upload(ctx, f, size, ulnivo.UploadOptions{Name: "app.zip", FolderID: path.ID})
```

- `FindFolder(ctx, parentID, name)` looks a folder up by name with the hash only (read scope); `parentID` is empty or `ulnivo.RootFolder` for the top level.
- `CreateFolder(ctx, parentID, name)` makes one (folder scope) and returns `ErrFolderExists` when the name is taken.
- `ListFolders(ctx, ulnivo.ListFoldersOptions{ParentID: ...})` lists folders with decrypted names (read scope).
- `ResolveFolder` with `Create` treats a folder made by someone else in the meantime as the one to use.
- A token without a needed scope gives `ErrMissingScope`, and a token cannot make folders in an organization drive (`ErrPersonalDriveOnly`). A folder name cannot be empty; names are used as given, so trim what a person types.

## Behavior

- Downloads fetch several chunks at once, within the server's `GET /limits`, and halve that on 429 or 503.
- Uploads keep several chunks in flight, within the same limits. Half of them are sent at a time, so the next ones go out while the server still stores the ones before.
- Failed requests retry with exponential backoff and jitter and honor `Retry-After`.
- Uploads seal each chunk once and resend the same bytes after a failure, so a nonce is never reused.
- Uploads do not resume across restarts; downloads to a folder do.

## Spec

`spec/` holds the Ulnivo wire format and the API this SDK follows:

- `spec/WIRE-FORMAT.md`: how files are sealed and chunked.
- `spec/vectors.json`: shared test vectors; the tests check the crypto against them.
- `spec/openapi.yaml`: the endpoints an API token can use (`sdk` tag only; website and operator routes are not part of this copy).

It is a copy made from the backend repository. To refresh it: `.\scripts\sync-spec.ps1 -Backend <path to the backend repo>` (or `go run ./scripts/specsync -src <backend>/spec`).

## Test

```
go test ./...
```

Tests use an in-memory fake server (`internal/fakeserver`); nothing contacts a real server.

## License

Apache-2.0, see [LICENSE](LICENSE).
