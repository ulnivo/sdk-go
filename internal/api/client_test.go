package api_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
	"github.com/ulnivo/sdk-go/internal/fakeserver"
	"github.com/ulnivo/sdk-go/internal/retry"
)

type fixture struct {
	srv    *fakeserver.Server
	client *api.Client
	sleeps []time.Duration
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{srv: fakeserver.New(t)}
	token, err := crypto.ParseToken(f.srv.TokenText)
	if err != nil {
		t.Fatal(err)
	}
	f.client, err = api.New(api.Config{
		BaseURL: f.srv.URL, Bearer: strings.TrimPrefix(token.Bearer(), ""), HTTPClient: f.srv.Client(),
		Retry: retry.Policy{MaxAttempts: 4, Jitter: func() float64 { return 0 }, Sleep: func(_ context.Context, d time.Duration) error {
			f.sleeps = append(f.sleeps, d)
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func pathHas(text string) func(*http.Request) bool {
	return func(r *http.Request) bool { return strings.Contains(r.URL.Path, text) }
}

func TestNewRefusesBadConfig(t *testing.T) {
	for name, cfg := range map[string]api.Config{
		"empty address": {Bearer: "x"},
		"no scheme":     {BaseURL: "example.com", Bearer: "x"},
		"ftp":           {BaseURL: "ftp://example.com", Bearer: "x"},
		"empty bearer":  {BaseURL: "https://example.com"},
	} {
		if _, err := api.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := api.New(api.Config{BaseURL: "https://example.com/api/v1/", Bearer: "x"}); err != nil {
		t.Errorf("address with the api suffix refused: %v", err)
	}
}

func TestKeyMaterialOpensWithTheToken(t *testing.T) {
	f := newFixture(t)
	material, err := f.client.KeyMaterial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if material.Drives == nil || len(*material.Drives) != 1 || len((*material.Drives)[0].Keys) != 1 {
		t.Fatalf("drives = %+v, want one with one key", material.Drives)
	}
	drive := (*material.Drives)[0]
	wrapped, err := crypto.DecodeBase64URL(drive.Keys[0].WrappedKey)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := crypto.ParseToken(f.srv.TokenText)
	key, err := token.OpenDriveKey(drive.ID, drive.Keys[0].KeyVersion, wrapped)
	if err != nil || !bytes.Equal(key, f.srv.DriveKey(1)) {
		t.Fatalf("drive key = %x, %v", key, err)
	}
	limits, err := f.client.Limits(context.Background())
	if err != nil || limits.MaxChunksInFlight != 4 || limits.ChunkSizeBytes != int64(f.srv.ChunkSize) {
		t.Errorf("limits = %+v, %v", limits, err)
	}
}

func TestServerErrorsAreTyped(t *testing.T) {
	f := newFixture(t)
	_, err := f.client.Manifest(context.Background(), "user-1", "nope")
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 404 || apiErr.Code != "not_found" {
		t.Fatalf("err = %v", err)
	}
	if len(f.sleeps) != 0 {
		t.Errorf("a 404 was retried: %v", f.sleeps)
	}
	_, err = f.client.Manifest(context.Background(), "someone-else", "x")
	if !api.HasCode(err, "drive_not_allowed") {
		t.Errorf("err = %v, want drive_not_allowed", err)
	}
}

func TestBusyAnswersAreRetriedAfterRetryAfter(t *testing.T) {
	f := newFixture(t)
	f.srv.Inject(pathHas("/limits"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 7}, 2)
	if _, err := f.client.Limits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.sleeps) != 2 || f.sleeps[0] != 7*time.Second || f.sleeps[1] != 7*time.Second {
		t.Errorf("sleeps = %v, want two waits of the server's 7s", f.sleeps)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	f := newFixture(t)
	f.srv.Inject(pathHas("/limits"), fakeserver.Fault{Status: 500, Code: "internal_error"}, 99)
	_, err := f.client.Limits(context.Background())
	if !api.HasCode(err, "internal_error") || f.srv.Requests("GET /limits") != 4 {
		t.Errorf("err = %v after %d requests", err, f.srv.Requests("GET /limits"))
	}
}

func TestPostIsNotRetriedAfterAnUnknownFailure(t *testing.T) {
	f := newFixture(t)
	f.srv.Inject(pathHas("/uploads"), fakeserver.Fault{Status: 500, Code: "internal_error"}, 1)
	if _, err := f.client.StartUpload(context.Background(), "user-1", ""); !api.HasCode(err, "internal_error") {
		t.Errorf("err = %v", err)
	}
	f.srv.Inject(pathHas("/uploads"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 1}, 1)
	if started, err := f.client.StartUpload(context.Background(), "user-1", ""); err != nil || started.FileID == "" {
		t.Errorf("a 503 before the server acted should be retried: %+v, %v", started, err)
	}
}

func TestGetChunkResumesWithRange(t *testing.T) {
	f := newFixture(t)
	data := bytes.Repeat([]byte("0123456789abcdef"), f.srv.ChunkSize/16)
	id := f.srv.AddFile("a.bin", "application/octet-stream", data[:f.srv.ChunkSize])
	manifest, err := f.client.Manifest(context.Background(), "user-1", id)
	if err != nil {
		t.Fatal(err)
	}
	size := int(manifest.Chunks[0].SealedSizeBytes)
	var ranges []string
	f.srv.Inject(func(r *http.Request) bool { ranges = append(ranges, r.Header.Get("Range")); return false }, fakeserver.Fault{}, 99)
	f.srv.Inject(pathHas("/chunks/0"), fakeserver.Fault{CutAfter: 5000}, 1)

	dst := make([]byte, size)
	if err := f.client.GetChunk(context.Background(), "user-1", id, 0, dst, size); err != nil {
		t.Fatal(err)
	}
	want := "bytes=5000-" + itoa(size-1)
	if len(ranges) != 2 || ranges[0] != "" || ranges[1] != want {
		t.Errorf("Range headers = %q, want a full request then %q", ranges, want)
	}
	_, _, plain := f.srv.OpenFile(id)
	cc := openChunk(t, f, id)
	got, err := cc.Open(nil, 0, dst)
	if err != nil || !bytes.Equal(got, plain) {
		t.Errorf("resumed chunk does not open: %v", err)
	}
}

func TestGetChunkRefusesAWrongSize(t *testing.T) {
	f := newFixture(t)
	id := f.srv.AddFile("a.bin", "x", []byte("hello"))
	dst := make([]byte, 100)
	err := f.client.GetChunk(context.Background(), "user-1", id, 0, dst, 50)
	if !errors.Is(err, api.ErrChunkSize) {
		t.Errorf("err = %v, want ErrChunkSize", err)
	}
}

func TestUploadCalls(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	started, err := f.client.StartUpload(ctx, "user-1", "")
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte{9}, 40)
	f.srv.Inject(pathHas("/chunks/0"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 1}, 1)
	if err := f.client.PutChunk(ctx, "user-1", started.FileID, 0, chunk); err != nil {
		t.Fatal(err)
	}
	if err := f.client.PutChunk(ctx, "user-1", started.FileID, 0, chunk); !api.HasCode(err, "already_exists") {
		t.Errorf("second put = %v, want already_exists", err)
	}
	status, err := f.client.UploadStatus(ctx, "user-1", started.FileID)
	if err != nil || len(status.StoredChunkIndexes) != 1 || status.StoredChunkIndexes[0] != 0 {
		t.Errorf("status = %+v, %v", status, err)
	}
	done, err := f.client.CompleteUpload(ctx, "user-1", started.FileID, api.CompleteUpload{ChunkCount: 1, KeyVersion: 1})
	if err != nil || done.ID != started.FileID {
		t.Errorf("complete = %+v, %v", done, err)
	}
}
