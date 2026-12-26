package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/fakeserver"
)

func shareConfig(srv *fakeserver.Server) Config {
	return Config{BaseURL: srv.URL, HTTPClient: srv.Client(), Retry: RetryConfig{MaxAttempts: 4},
		jitter: func() float64 { return 0 }, sleep: func(context.Context, time.Duration) error { return nil }}
}

func openTestShare(t *testing.T, srv *fakeserver.Server, data []byte) (*Share, string) {
	t.Helper()
	token, key := srv.AddShare(srv.AddFile("holiday.mp4", "video/mp4", data))
	text := "https://ulnivo.example/s?token=" + token + "#" + key
	link, err := ParseShareLink(text)
	if err != nil {
		t.Fatal(err)
	}
	share, err := OpenShare(context.Background(), shareConfig(srv), link)
	if err != nil {
		t.Fatal(err)
	}
	return share, text
}

func TestParseShareLink(t *testing.T) {
	token, key := strings.Repeat("aB3_-", 8)+"xyz", strings.Repeat("A", 43)
	for text, site := range map[string]string{
		"https://ulnivo.eyegil.com/s?token=" + token + "#" + key:          "https://ulnivo.eyegil.com",
		"  http://localhost:3000/s/?token=" + token + "#" + key + " \n":   "http://localhost:3000",
		"ulnivo://share/" + token + "/" + key:                             "",
		"ulnivo://share/" + token + "/" + key + "/":                       "",
		"HTTPS://ULNIVO.EYEGIL.COM/s?token=" + token + "&utm=mail#" + key: "https://ULNIVO.EYEGIL.COM",
	} {
		link, err := ParseShareLink(text)
		if err != nil || link.Site != site || link.token != token || len(link.key) != 32 {
			t.Errorf("%q: site %q, %v", text, link.Site, err)
		}
		if printed := fmt.Sprintf("%v %+v %s", link, link, link); strings.Contains(printed, token) {
			t.Errorf("printing a link shows it: %s", printed)
		}
	}
	for name, text := range map[string]string{
		"empty":              "",
		"no key":             "https://ulnivo.eyegil.com/s?token=" + token,
		"key cut short":      "https://ulnivo.eyegil.com/s?token=" + token + "#" + key[:42],
		"no token":           "https://ulnivo.eyegil.com/s#" + key,
		"token with a slash": "https://ulnivo.eyegil.com/s?token=../../me%2Fsessions#" + key,
		"other app link":     "ulnivo://settings/" + token + "/" + key,
		"app link, no key":   "ulnivo://share/" + token,
		"app link, too long": "ulnivo://share/" + token + "/" + key + "/more",
		"file address":       "file:///s?token=" + token + "#" + key,
		"no address at all":  token + "#" + key,
		"control characters": "https://ulnivo.eyegil.com/s?token=" + token + "\x00#" + key,
	} {
		_, err := ParseShareLink(text)
		if !errors.Is(err, ErrInvalidShareLink) {
			t.Errorf("%s: %v, want ErrInvalidShareLink", name, err)
		}
		if err != nil && strings.Contains(err.Error(), key[:20]) {
			t.Errorf("%s: the error repeats the key", name)
		}
	}
}

func TestShareDownloadsWithoutATokenOverOneConnection(t *testing.T) {
	srv := fakeserver.New(t)
	data := randomData(srv.ChunkSize*5 + 77)
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	srv.ShareExpiresAt = &expires
	share, _ := openTestShare(t, srv, data)
	if f := share.File(); f.Name != "holiday.mp4" || f.Size != int64(len(data)) || !share.ExpiresAt().Equal(expires) {
		t.Fatalf("file = %+v, expires %v", f, share.ExpiresAt())
	}
	var dst memFile
	var last Progress
	live := 0
	if err := share.Download(context.Background(), &dst, DownloadOptions{Progress: func(p Progress) { last = p }, ChunkProgress: func(ChunkProgress) { live++ }}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.data, data) {
		t.Error("downloaded bytes differ")
	}
	if last.BytesDone != int64(len(data)) || last.ChunksDone != 6 || last.ChunksTotal != 6 || live == 0 {
		t.Errorf("progress = %+v with %d live reports", last, live)
	}
	if got := srv.Requests("/content"); got != 1 {
		t.Errorf("%d content requests, want 1", got)
	}
}

func TestShareOfAnEmptyFile(t *testing.T) {
	srv := fakeserver.New(t)
	share, _ := openTestShare(t, srv, nil)
	path, _, err := share.DownloadToFolder(context.Background(), t.TempDir(), FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Errorf("saved %v, %v", info, err)
	}
}

func TestShareContinuesABrokenConnectionAndWaitsWhenBusy(t *testing.T) {
	srv := fakeserver.New(t)
	data := randomData(srv.ChunkSize*4 + 9)
	share, _ := openTestShare(t, srv, data)
	srv.Inject(pathHas("/content"), fakeserver.Fault{Status: http.StatusTooManyRequests, Code: "too_many_downloads", RetryAfter: 1}, 1)
	srv.Inject(pathHas("/content"), fakeserver.Fault{CutAfter: srv.ChunkSize*2 + 500}, 1)
	srv.Inject(pathHas("/content"), fakeserver.Fault{CutAfter: 100}, 1)
	var dst memFile
	if err := share.Download(context.Background(), &dst, DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.data, data) {
		t.Error("downloaded bytes differ")
	}
	if got := srv.Requests("/content"); got != 4 {
		t.Errorf("%d content requests, want 4", got)
	}
}

func TestShareToFolderContinuesAfterACancel(t *testing.T) {
	srv := fakeserver.New(t)
	data := randomData(srv.ChunkSize*6 + 1)
	share, text := openTestShare(t, srv, data)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	_, file, err := share.DownloadToFolder(ctx, dir, FolderDownloadOptions{Progress: func(p Progress) {
		if p.ChunksDone == 3 {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	partial, ok := FindPartialDownload(file, dir)
	if !ok || partial.ChunksDone != 3 || partial.ChunksTotal != 7 {
		t.Fatalf("partial = %+v, %v", partial, ok)
	}
	// The same link again, as after a restart of the app.
	link, _ := ParseShareLink(text)
	again, err := OpenShare(context.Background(), shareConfig(srv), link)
	if err != nil {
		t.Fatal(err)
	}
	srv.Inject(func(r *http.Request) bool { return pathHas("/content")(r) && r.Header.Get("Range") == "" }, fakeserver.Fault{Status: http.StatusTeapot, Code: "started_over"}, 1)
	path, _, err := again.DownloadToFolder(context.Background(), dir, FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) || filepath.Base(path) != "holiday.mp4" {
		t.Errorf("saved %s does not match: %v", path, err)
	}
}

func TestShareRefusals(t *testing.T) {
	srv := fakeserver.New(t)
	data := randomData(srv.ChunkSize + 5)
	_, text := openTestShare(t, srv, data)
	link, _ := ParseShareLink(text)
	ctx := context.Background()

	wrongKey := link
	wrongKey.key = bytes.Repeat([]byte{9}, 32)
	if _, err := OpenShare(ctx, shareConfig(srv), wrongKey); !errors.Is(err, ErrShareKey) {
		t.Errorf("wrong key: %v, want ErrShareKey", err)
	}
	for name, change := range map[string]func(*api.PublicShare){
		"other size":       func(s *api.PublicShare) { s.CipherSizeBytes++ },
		"tiny chunks":      func(s *api.PublicShare) { s.ChunkSizeBytes = 1 },
		"no chunk size":    func(s *api.PublicShare) { s.ChunkSizeBytes = 0 },
		"bad nonce prefix": func(s *api.PublicShare) { s.NoncePrefix = "AAAA" },
	} {
		srv.ChangeShare = change
		if _, err := OpenShare(ctx, shareConfig(srv), link); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: %v, want ErrDamaged", name, err)
		}
	}
	srv.ChangeShare = nil
	srv.RemoveShares()
	if _, err := OpenShare(ctx, shareConfig(srv), link); !errors.Is(err, ErrShareNotFound) || ErrorCode(err) != "not_found" {
		t.Errorf("removed link: %v, want ErrShareNotFound", err)
	}
}

func TestShareRefusesADamagedChunk(t *testing.T) {
	srv := fakeserver.New(t)
	id := srv.AddFile("a.bin", "", randomData(srv.ChunkSize*2))
	token, key := srv.AddShare(id)
	srv.CorruptChunk(id, 1)
	link, err := ParseShareLink("ulnivo://share/" + token + "/" + key)
	if err != nil {
		t.Fatal(err)
	}
	share, err := OpenShare(context.Background(), shareConfig(srv), link)
	if err != nil {
		t.Fatal(err)
	}
	if err := share.Download(context.Background(), &memFile{}, DownloadOptions{}); !errors.Is(err, ErrDamaged) {
		t.Errorf("err = %v, want ErrDamaged", err)
	}
}

func TestAConnectionErrorDoesNotShowTheShareToken(t *testing.T) {
	link, err := ParseShareLink("ulnivo://share/" + strings.Repeat("t", 43) + "/" + strings.Repeat("A", 43))
	if err != nil {
		t.Fatal(err)
	}
	cfg := shareConfig(fakeserver.New(t))
	cfg.BaseURL, cfg.Retry.MaxAttempts = "http://127.0.0.1:1", 1 // nothing listens there
	_, err = OpenShare(context.Background(), cfg, link)
	if err == nil || strings.Contains(err.Error(), "tttt") || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Errorf("err = %v; want the host and not the token", err)
	}
}
