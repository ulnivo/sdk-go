package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/fakeserver"
)

type env struct {
	srv    *fakeserver.Server
	eng    *Engine
	sleeps []time.Duration
	mu     sync.Mutex
}

func newEnv(t *testing.T, mutate ...func(*Config)) *env {
	t.Helper()
	e := &env{srv: fakeserver.New(t)}
	cfg := Config{
		BaseURL: e.srv.URL, Token: e.srv.TokenText, HTTPClient: e.srv.Client(),
		Retry:  RetryConfig{MaxAttempts: 4},
		jitter: func() float64 { return 0 },
		sleep: func(_ context.Context, d time.Duration) error {
			e.mu.Lock()
			e.sleeps = append(e.sleeps, d)
			e.mu.Unlock()
			return nil
		},
	}
	for _, m := range mutate {
		m(&cfg)
	}
	var err error
	if e.eng, err = Open(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.eng.Close)
	return e
}

func randomData(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// memFile is an in-memory io.WriterAt with Truncate.
type memFile struct {
	mu   sync.Mutex
	data []byte
}

func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if end := int(off) + len(p); end > len(m.data) {
		m.data = append(m.data, make([]byte, end-len(m.data))...)
	}
	return copy(m.data[off:], p), nil
}

func (m *memFile) Truncate(n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if int(n) > len(m.data) {
		m.data = append(m.data, make([]byte, int(n)-len(m.data))...)
	}
	m.data = m.data[:n]
	return nil
}

func pathHas(text string) func(*http.Request) bool {
	return func(r *http.Request) bool { return strings.Contains(r.URL.Path, text) }
}

func TestOpenRefusesBadTokens(t *testing.T) {
	srv := fakeserver.New(t)
	other := fakeserver.New(t)
	for name, token := range map[string]string{
		"not a token":         "hello",
		"unlock part missing": strings.SplitN(srv.TokenText, ".", 2)[0],
		"another unlock part": strings.SplitN(srv.TokenText, ".", 2)[0] + "." + strings.SplitN(other.TokenText, ".", 2)[1],
	} {
		if _, err := Open(context.Background(), Config{BaseURL: srv.URL, Token: token, HTTPClient: srv.Client()}); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestDownloadManyChunks(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize*7 + 123)
	e.srv.HoldReads = 2
	id := e.srv.AddFile("movie.mkv", "video/x-matroska", data)

	var dst memFile
	var last Progress
	var chunks []int
	file, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{
		Progress:  func(p Progress) { last = p },
		ChunkDone: func(i int) { chunks = append(chunks, i) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.data, data) {
		t.Fatal("downloaded bytes differ")
	}
	if file.Name != "movie.mkv" || file.Size != int64(len(data)) || file.ChunkCount != 8 {
		t.Errorf("file = %+v", file)
	}
	if last.BytesDone != int64(len(data)) || last.ChunksDone != 8 || last.ChunksTotal != 8 || len(chunks) != 8 {
		t.Errorf("progress = %+v, chunks done = %v", last, chunks)
	}
	if seen := e.srv.MaxReadsSeen.Load(); seen < 2 || seen > 4 {
		t.Errorf("chunks in flight peaked at %d, want parallel but within the limit of 4", seen)
	}
}

func TestDownloadRespectsServerLimit(t *testing.T) {
	e := newEnv(t)
	e.srv.Limits.MaxChunksInFlight = 2
	id := e.srv.AddFile("a", "x", randomData(e.srv.ChunkSize*9))
	var dst memFile
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	if seen := e.srv.MaxReadsSeen.Load(); seen > 2 {
		t.Errorf("chunks in flight peaked at %d, server allows 2", seen)
	}
}

func TestDownloadEmptyAndExactMultiple(t *testing.T) {
	e := newEnv(t)
	for _, size := range []int{0, 1, e.srv.ChunkSize, 2 * e.srv.ChunkSize} {
		data := randomData(size)
		id := e.srv.AddFile("f", "x", data)
		dst := &memFile{data: []byte("stale")}
		if _, err := e.eng.Download(context.Background(), id, dst, DownloadOptions{}); err != nil || !bytes.Equal(dst.data, data) {
			t.Errorf("size %d: err = %v, equal = %v", size, err, bytes.Equal(dst.data, data))
		}
	}
}

func TestDownloadBacksOffOnBusyAnswers(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 12)
	id := e.srv.AddFile("a", "x", data)
	e.srv.Inject(pathHas("/chunks/"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 3}, 3)
	var dst memFile
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.data, data) {
		t.Fatal("downloaded bytes differ")
	}
	if len(e.sleeps) != 3 || e.sleeps[0] != 3*time.Second {
		t.Errorf("sleeps = %v, want three waits of the server's 3s", e.sleeps)
	}
}

func TestDownloadShrinksThenRecovers(t *testing.T) {
	th := newThrottle()
	th.setCeiling(4)
	th.shrink()
	if th.current() != 2 {
		t.Fatalf("limit after shrink = %d, want 2", th.current())
	}
	th.shrink()
	th.shrink()
	if th.current() != 1 {
		t.Fatalf("limit floor = %d, want 1", th.current())
	}
	for i := 0; i < 40; i++ {
		if err := th.acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		th.release(true)
	}
	if th.current() != 4 {
		t.Errorf("limit after successes = %d, want the ceiling 4", th.current())
	}
}

func TestDownloadResumesBrokenConnection(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 3)
	id := e.srv.AddFile("a", "x", data)
	e.srv.Inject(pathHas("/chunks/1"), fakeserver.Fault{CutAfter: 7000}, 2)
	var dst memFile
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{}); err != nil || !bytes.Equal(dst.data, data) {
		t.Fatalf("err = %v, equal = %v", err, bytes.Equal(dst.data, data))
	}
}

func TestDownloadSkipsFinishedChunks(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 4)
	id := e.srv.AddFile("a", "x", data)
	dst := &memFile{data: append([]byte(nil), data...)}
	var last Progress
	_, err := e.eng.Download(context.Background(), id, dst, DownloadOptions{
		SkipChunk: func(i int) bool { return i != 2 },
		Progress:  func(p Progress) { last = p },
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.srv.Requests("/chunks/"); n != 1 {
		t.Errorf("fetched %d chunks, want only chunk 2", n)
	}
	if last.ChunksDone != 4 || last.BytesDone != int64(len(data)) {
		t.Errorf("progress = %+v", last)
	}
}

func TestDownloadRefusesDamagedChunk(t *testing.T) {
	e := newEnv(t)
	id := e.srv.AddFile("a", "x", randomData(e.srv.ChunkSize*2))
	e.srv.CorruptChunk(id, 1)
	var dst memFile
	_, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{})
	if !errors.Is(err, ErrDamaged) {
		t.Fatalf("err = %v, want ErrDamaged", err)
	}
	if n := e.srv.Requests("/chunks/1"); n != maxChunkTries {
		t.Errorf("chunk 1 fetched %d times, want %d", n, maxChunkTries)
	}
}

func TestDownloadRefusesManifestThatDisagreesWithMetadata(t *testing.T) {
	cases := map[string]func(*api.Manifest){
		"extra chunk": func(m *api.Manifest) {
			m.ChunkCount++
			m.Chunks = append(m.Chunks, api.ManifestChunk{Index: len(m.Chunks), SealedSizeBytes: 17})
		},
		"missing chunk":    func(m *api.Manifest) { m.ChunkCount--; m.Chunks = m.Chunks[:len(m.Chunks)-1] },
		"wrong total":      func(m *api.Manifest) { m.CipherSizeBytes++ },
		"wrong chunk size": func(m *api.Manifest) { m.ChunkSizeBytes /= 2 },
		"huge chunk size":  func(m *api.Manifest) { m.ChunkSizeBytes = 1 << 40 },
		"short last chunk": func(m *api.Manifest) { m.Chunks[len(m.Chunks)-1].SealedSizeBytes-- },
		"index gap":        func(m *api.Manifest) { m.Chunks[1].Index = 5 },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.srv.AddFile("a", "x", randomData(e.srv.ChunkSize*2+10))
			e.srv.ChangeManifest = change
			var dst memFile
			if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{}); !errors.Is(err, ErrDamaged) {
				t.Errorf("err = %v, want ErrDamaged", err)
			}
			if n := e.srv.Requests("/chunks/"); n != 0 {
				t.Errorf("fetched %d chunks of a file that failed its checks", n)
			}
		})
	}
}

func TestDownloadStopsOnPausedAPI(t *testing.T) {
	e := newEnv(t)
	id := e.srv.AddFile("a", "x", []byte("hi"))
	e.srv.Limits.APIState = "paused"
	var dst memFile
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestDownloadCanBeCancelled(t *testing.T) {
	e := newEnv(t)
	id := e.srv.AddFile("a", "x", randomData(e.srv.ChunkSize*20))
	ctx, cancel := context.WithCancel(context.Background())
	var dst memFile
	_, err := e.eng.Download(ctx, id, &dst, DownloadOptions{Progress: func(p Progress) {
		if p.ChunksDone == 2 {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if n := e.srv.Requests("/chunks/"); n >= 20 {
		t.Errorf("fetched all %d chunks after cancel", n)
	}
}

func TestDownloadNotFound(t *testing.T) {
	e := newEnv(t)
	var dst memFile
	_, err := e.eng.Download(context.Background(), "missing", &dst, DownloadOptions{})
	if ErrorCode(err) != "not_found" {
		t.Errorf("err = %v, code %q", err, ErrorCode(err))
	}
}

func TestListFilesDecryptsNames(t *testing.T) {
	e := newEnv(t)
	e.srv.AddFile("holiday.jpg", "image/jpeg", randomData(300))
	files, err := e.eng.ListFiles(context.Background(), ListOptions{})
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %+v, %v", files, err)
	}
	if f := files[0]; f.Name != "holiday.jpg" || f.ContentType != "image/jpeg" || f.Size != 300 || f.Err != nil {
		t.Errorf("file = %+v", f)
	}
}

func TestUploadRoundTrip(t *testing.T) {
	e := newEnv(t)
	for _, size := range []int{0, 1, e.srv.ChunkSize, e.srv.ChunkSize*3 + 17} {
		data := randomData(size)
		var last Progress
		file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(size), UploadOptions{
			Name: "up.bin", ContentType: "application/x-test", Progress: func(p Progress) { last = p },
		})
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		name, contentType, got := e.srv.OpenFile(file.ID)
		if name != "up.bin" || contentType != "application/x-test" || !bytes.Equal(got, data) {
			t.Errorf("size %d: stored %q %q, equal = %v", size, name, contentType, bytes.Equal(got, data))
		}
		if last.BytesDone != int64(size) || last.ChunksDone != last.ChunksTotal {
			t.Errorf("size %d: progress = %+v", size, last)
		}
		var dst memFile
		if _, err := e.eng.Download(context.Background(), file.ID, &dst, DownloadOptions{}); err != nil || !bytes.Equal(dst.data, data) {
			t.Errorf("size %d: download back: %v", size, err)
		}
	}
}

func TestUploadRetriesChunksWithTheSameBytes(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 3)
	e.srv.Inject(pathHas("/chunks/1"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 1}, 2)
	file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, got := e.srv.OpenFile(file.ID); !bytes.Equal(got, data) {
		t.Error("stored bytes differ")
	}
}

func TestUploadSurvivesALostAnswer(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 2)
	e.srv.Inject(pathHas("/chunks/0"), fakeserver.Fault{Status: 503, Code: "server_busy", RetryAfter: 1, AfterHandling: true}, 1)
	file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, got := e.srv.OpenFile(file.ID); !bytes.Equal(got, data) {
		t.Error("stored bytes differ")
	}
}

func TestUploadRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.eng.Upload(ctx, bytes.NewReader(nil), 0, UploadOptions{}); err == nil {
		t.Error("upload without a name accepted")
	}
	e.srv.Limits.MaxFileSizeBytes = 10
	if _, err := e.eng.Upload(ctx, bytes.NewReader(make([]byte, 11)), 11, UploadOptions{Name: "a"}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	e.srv.Limits.MaxFileSizeBytes = 0
	if _, err := e.eng.Upload(ctx, bytes.NewReader(make([]byte, 5)), 50, UploadOptions{Name: "a"}); err == nil {
		t.Error("a source shorter than its stated size was accepted")
	}
	if n := e.srv.Files(); n != 0 {
		t.Errorf("%d files exist after failed uploads", n)
	}
}

func TestUploadSendsChunksInParallel(t *testing.T) {
	e := newEnv(t)
	e.srv.HoldWrites = 2 // a chunk upload waits until a second one is on the wire
	data := randomData(e.srv.ChunkSize*6 + 17)
	var last Progress
	var mu sync.Mutex
	finished := map[int]bool{}
	file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{
		Name:     "big.bin",
		Progress: func(p Progress) { last = p },
		ChunkProgress: func(c ChunkProgress) {
			if c.Done {
				mu.Lock()
				finished[c.Index] = true
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen := e.srv.MaxWritesSeen.Load(); seen != 2 {
		t.Errorf("chunk uploads in flight peaked at %d, want 2 (the limits)", seen)
	}
	if last.ChunksDone != 7 || last.BytesDone != int64(len(data)) || len(finished) != 7 {
		t.Errorf("progress %+v, %d finished reports", last, len(finished))
	}
	var dst memFile
	if _, err := e.eng.Download(context.Background(), file.ID, &dst, DownloadOptions{}); err != nil || !bytes.Equal(dst.data, data) {
		t.Fatalf("uploaded file does not come back intact: %v", err)
	}
}

func TestUploadBacksOffWhenTheGateIsTighterThanTheLimits(t *testing.T) {
	e := newEnv(t)
	e.srv.ChunkWriteLimit = 1 // limits say 4, the upload gate only lets 1 through
	data := randomData(e.srv.ChunkSize*8 + 3)
	if _, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "x.bin"}); err != nil {
		t.Fatalf("a busy gate must slow the upload down, not fail it: %v", err)
	}
}

func TestEachTransferStartsAtTheCeilingAgain(t *testing.T) {
	th := newThrottle()
	th.begin(4)
	th.shrink()
	th.shrink()
	if th.current() != 1 {
		t.Fatalf("limit %d", th.current())
	}
	th.begin(4)
	if th.current() != 4 {
		t.Errorf("a new transfer starts at %d, want 4", th.current())
	}
	// With a chunk still in flight (another transfer), the back-off stays.
	if err := th.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	th.shrink()
	th.begin(4)
	if th.current() != 2 {
		t.Errorf("limit %d, want the back-off kept while chunks are in flight", th.current())
	}
}

func TestThrottleRecoversAfterAsManySuccessesAsItsLimit(t *testing.T) {
	th := newThrottle()
	th.begin(4)
	th.shrink()
	th.shrink() // limit 1
	for want := 2; want <= 4; want++ {
		for i := 0; i < want-1; i++ {
			th.acquire(context.Background())
			th.release(true)
		}
		if th.current() != want {
			t.Fatalf("limit %d, want %d", th.current(), want)
		}
	}
}

func uploadPeak(t *testing.T, e *env, chunks int) int32 {
	t.Helper()
	e.srv.ChunkWriteLimit = 8 // the gate itself is not what is tested here
	data := randomData(e.srv.ChunkSize*chunks - 5)
	if _, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "p.bin"}); err != nil {
		t.Fatal(err)
	}
	return e.srv.MaxWritesSeen.Load()
}

func TestUploadFallsBackToOneChunkWhenTheServerStatesNoUploadLimits(t *testing.T) {
	e := newEnv(t)
	e.srv.Limits.MaxChunkUploadsInFlight, e.srv.Limits.MaxChunkUploadsInFlightPerFile = 0, 0
	e.srv.Limits.MaxChunksInFlight, e.srv.Limits.MaxChunksInFlightPerFile = 4, 4 // download limits must not be used
	if seen := uploadPeak(t, e, 8); seen != 1 {
		t.Errorf("uploads in flight peaked at %d, want 1 for an older server", seen)
	}
}

func TestUploadUsesTheUploadLimitsNotTheDownloadOnes(t *testing.T) {
	e := newEnv(t)
	e.srv.HoldWrites = 3
	e.srv.Limits.MaxChunksInFlight, e.srv.Limits.MaxChunksInFlightPerFile = 1, 1
	e.srv.Limits.MaxChunkUploadsInFlight, e.srv.Limits.MaxChunkUploadsInFlightPerFile = 3, 3
	if seen := uploadPeak(t, e, 8); seen != 3 {
		t.Errorf("uploads in flight peaked at %d, want 3", seen)
	}
}

func TestUploadWorkersFollowThePerFileUploadLimit(t *testing.T) {
	e := newEnv(t)
	e.srv.Limits.MaxChunkUploadsInFlight, e.srv.Limits.MaxChunkUploadsInFlightPerFile = 4, 2
	if seen := uploadPeak(t, e, 8); seen > 2 {
		t.Errorf("uploads in flight peaked at %d, want at most 2", seen)
	}
}

func TestUploadWorkersAreCappedByTheApp(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxParallelChunks = 2 })
	e.srv.Limits.MaxChunkUploadsInFlight, e.srv.Limits.MaxChunkUploadsInFlightPerFile = 6, 6
	if seen := uploadPeak(t, e, 8); seen > 2 {
		t.Errorf("uploads in flight peaked at %d, want at most 2", seen)
	}
}

func TestOpenAcceptsATokenLimitedToThePersonalDrive(t *testing.T) {
	srv := fakeserver.New(t)
	srv.TokenDriveIDs = []string{strings.ToUpper(srv.UserID)}
	eng, err := Open(context.Background(), Config{BaseURL: srv.URL, Token: srv.TokenText, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	eng.Close()
}

const testOrganizationID = "11111111-2222-4333-8444-555555555555"

func openOrganization(t *testing.T, srv *fakeserver.Server, driveID string) (*Engine, error) {
	t.Helper()
	eng, err := Open(context.Background(), Config{BaseURL: srv.URL, Token: srv.TokenText, HTTPClient: srv.Client(), DriveID: driveID})
	if err == nil {
		t.Cleanup(eng.Close)
	}
	return eng, err
}

func TestOrganizationDriveDownloadsFilesOfEveryKeyVersion(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 2)
	srv.KeyVersion = 1
	oldID := srv.AddFile("old.txt", "text/plain", []byte("sealed before the rotation"))
	srv.KeyVersion = 2
	newID := srv.AddFile("new.txt", "text/plain", []byte("sealed after the rotation"))

	eng, err := openOrganization(t, srv, "")
	if err != nil {
		t.Fatal(err)
	}
	if eng.DriveID() != testOrganizationID {
		t.Errorf("drive %q, want the organization the token names", eng.DriveID())
	}
	for id, want := range map[string]string{oldID: "sealed before the rotation", newID: "sealed after the rotation"} {
		var dst memFile
		if _, err := eng.Download(context.Background(), id, &dst, DownloadOptions{}); err != nil || string(dst.data) != want {
			t.Errorf("file %s: %q, %v, want %q", id, dst.data, err, want)
		}
	}
	files, err := eng.ListFiles(context.Background(), ListOptions{})
	if err != nil || len(files) != 2 {
		t.Fatalf("list: %v, %v", files, err)
	}
	for _, f := range files {
		if f.Err != nil || f.Name == "" {
			t.Errorf("file %s did not open: %v", f.ID, f.Err)
		}
	}
}

func TestOrganizationDriveUploadsAndMakesFoldersWithTheNewestKey(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 3)
	eng, err := openOrganization(t, srv, testOrganizationID)
	if err != nil {
		t.Fatal(err)
	}
	data := randomData(srv.ChunkSize*2 + 5)
	folder, err := eng.CreateFolder(context.Background(), RootFolder, "releases")
	if err != nil {
		t.Fatal(err)
	}
	found, err := eng.FindFolder(context.Background(), RootFolder, "Releases")
	if err != nil || found.ID != folder.ID {
		t.Fatalf("find folder: %v, %v", found, err)
	}
	file, err := eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "app.zip", FolderID: folder.ID})
	if err != nil {
		t.Fatal(err)
	}
	if name, _, stored := srv.OpenFile(file.ID); name != "app.zip" || !bytes.Equal(stored, data) {
		t.Errorf("stored file %q does not match", name)
	}
	folders, err := eng.ListFolders(context.Background(), ListFoldersOptions{})
	if err != nil || len(folders) != 1 || folders[0].Name != "releases" {
		t.Errorf("folders %v, %v", folders, err)
	}
}

func TestOrganizationDriveRefusesATokenThatDoesNotNameIt(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	srv.TokenDriveIDs = []string{srv.UserID}
	if _, err := openOrganization(t, srv, testOrganizationID); !errors.Is(err, ErrDriveNotAllowed) {
		t.Fatalf("got %v, want ErrDriveNotAllowed", err)
	}
}

func TestOpenRefusesADriveTheTokenDoesNotName(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	if _, err := openOrganization(t, srv, "99999999-2222-4333-8444-555555555555"); !errors.Is(err, ErrDriveNotAllowed) {
		t.Fatalf("got %v, want ErrDriveNotAllowed", err)
	}
}

func TestOpenAsksForTheDriveWhenTheTokenNamesSeveral(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	srv.TokenDriveIDs = []string{srv.UserID, testOrganizationID}
	if _, err := openOrganization(t, srv, ""); !errors.Is(err, ErrDriveRequired) {
		t.Fatalf("got %v, want ErrDriveRequired", err)
	}
	eng, err := openOrganization(t, srv, strings.ToUpper(testOrganizationID))
	if err != nil || eng.DriveID() != testOrganizationID {
		t.Fatalf("open with the organization chosen: %v", err)
	}
}

func TestOpenPicksTheDriveByNameOrById(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	srv.TokenDriveIDs = []string{srv.UserID, testOrganizationID}
	for _, chosen := range []string{"Acme", "acme", testOrganizationID, "  Acme "} {
		eng, err := openOrganization(t, srv, chosen)
		if err != nil || eng.DriveID() != testOrganizationID || eng.Drive().Name != "Acme" || !eng.Drive().Organization {
			t.Errorf("%q: drive %+v, error %v", chosen, eng, err)
		}
	}
	eng, err := openOrganization(t, srv, "personal drive")
	if err != nil || eng.DriveID() != srv.UserID || eng.Drive().Organization || len(eng.Drives()) != 2 {
		t.Fatalf("personal by name: %v", err)
	}
	if _, err := openOrganization(t, srv, "Nowhere"); !errors.Is(err, ErrDriveNotAllowed) || !strings.Contains(err.Error(), "Acme") {
		t.Errorf("unknown name: %v, want ErrDriveNotAllowed that lists the choices", err)
	}
	if _, err := openOrganization(t, srv, ""); !errors.Is(err, ErrDriveRequired) || !strings.Contains(err.Error(), "Acme ("+testOrganizationID+")") {
		t.Errorf("no choice: %v, want ErrDriveRequired that lists names and ids", err)
	}
}

func TestListDrivesShowsTheChoicesWithoutOpeningAnyKey(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	srv.TokenDriveIDs = []string{srv.UserID, testOrganizationID}
	drives, err := ListDrives(context.Background(), Config{BaseURL: srv.URL, Token: srv.TokenText, HTTPClient: srv.Client()})
	if err != nil || len(drives) != 2 || drives[0].Name != "Personal drive" || drives[1].Name != "Acme" || !drives[1].Organization {
		t.Fatalf("drives %+v, error %v", drives, err)
	}
	if srv.Requests("") != 1 {
		t.Error("listing the drives took more than one request")
	}
}

func TestOpenWithATokenThatListsNoDriveIsRefused(t *testing.T) {
	srv := fakeserver.New(t)
	srv.UseOrganization(testOrganizationID, 1)
	srv.OrgName = "Acme"
	srv.TokenDriveIDs = []string{"99999999-2222-4333-8444-555555555555"} // an organization the person has left
	if _, err := openOrganization(t, srv, ""); !errors.Is(err, ErrNoDrive) {
		t.Fatalf("got %v, want ErrNoDrive", err)
	}
}

func TestOpenAndListDrivesNameAServerThatIsTooOld(t *testing.T) {
	srv := fakeserver.New(t)
	srv.OmitDriveKeys = true
	if _, err := openOrganization(t, srv, ""); !errors.Is(err, ErrServerTooOld) {
		t.Errorf("Open without drive keys: got %v, want ErrServerTooOld", err)
	}
	srv.OmitDrives = true
	if _, err := openOrganization(t, srv, ""); !errors.Is(err, ErrServerTooOld) {
		t.Errorf("Open: got %v, want ErrServerTooOld (not ErrNoDrive)", err)
	}
	if _, err := ListDrives(context.Background(), Config{BaseURL: srv.URL, Token: srv.TokenText, HTTPClient: srv.Client()}); !errors.Is(err, ErrServerTooOld) {
		t.Errorf("ListDrives: got %v, want ErrServerTooOld", err)
	}
}

func TestATokenNamingTheOwnPersonalDriveIsListed(t *testing.T) {
	srv := fakeserver.New(t)
	srv.TokenDriveIDs = []string{srv.UserID}
	drives, err := ListDrives(context.Background(), Config{BaseURL: srv.URL, Token: srv.TokenText, HTTPClient: srv.Client()})
	if err != nil || len(drives) != 1 || drives[0].ID != srv.UserID || drives[0].Organization {
		t.Fatalf("drives %+v, error %v", drives, err)
	}
}
