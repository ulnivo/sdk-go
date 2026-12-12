# sdk-go

Go SDK (transfer engine) for [Ulnivo](https://github.com/ulnivo). With an API token it encrypts and uploads files, and downloads and decrypts them with parallel chunks, retries and resume. It has no command-line or UI code, so a CLI or desktop app can import it.

All cryptography runs on your device; the server only sees sealed bytes. The SDK follows the Ulnivo wire format (`spec/WIRE-FORMAT.md`) and the `sdk` endpoints of `spec/openapi.yaml`, and is checked against the shared test vectors in `spec/vectors.json`.

> Ulnivo is a free service with no promises: limits and the API may change or stop. Keep your own copies of anything you cannot lose.

## Install

```
go get github.com/ulnivo/sdk-go
```

Requires Go 1.24 or newer. No third-party dependencies.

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

## Behavior

- Downloads fetch several chunks at once, within the server's `GET /limits`, and halve that on 429 or 503.
- Failed requests retry with exponential backoff and jitter and honor `Retry-After`.
- Uploads seal each chunk once and resend the same bytes after a failure, so a nonce is never reused.
- Personal drive only: organization key material is not available to API tokens yet.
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
