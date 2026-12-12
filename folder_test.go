package ulnivo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/fakeserver"
)

func TestSafeFileName(t *testing.T) {
	long := strings.Repeat("é", 300) + ".mkv"
	cases := []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", ".._.._etc_passwd"},
		{`C:\Windows\evil.exe`, "C__Windows_evil.exe"},
		{"..", "file"},
		{"", "file"},
		{"   ", "file"},
		{"name. . .", "name"},
		{"con", "_con"},
		{"NUL.txt", "_NUL.txt"},
		{"com1.tar.gz", "_com1.tar.gz"},
		{"console.log", "console.log"},
		{"a\x00b\x1fc", "a_b_c"},
		{"gnp.exe\u202e", "gnp.exe_"},
		{"what?*<>|\".txt", "what______.txt"},
		{"\xff\xfe", "__"},
	}
	for _, c := range cases {
		if got := SafeFileName(c.in, "file"); got != c.want {
			t.Errorf("SafeFileName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	got := SafeFileName(long, "file")
	if len(got) > maxNameBytes || !strings.HasSuffix(got, ".mkv") || !strings.HasPrefix(got, "é") {
		t.Errorf("long name = %q (%d bytes)", got, len(got))
	}
	if got := SafeFileName("..", "uuid-1"); got != "uuid-1" {
		t.Errorf("fallback = %q", got)
	}
}

func TestDownloadToFolder(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize*5 + 9)
	id := e.srv.AddFile("../sneaky:name.txt", "text/plain", data)
	dir := filepath.Join(t.TempDir(), "downloads")

	var last Progress
	path, file, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{Progress: func(p Progress) { last = p }})
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, ".._sneaky_name.txt") || file.Size != int64(len(data)) {
		t.Errorf("path = %q, file = %+v", path, file)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Errorf("content differs: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("folder holds %d entries after success, want only the file", len(entries))
	}
	if last.ChunksDone != 6 {
		t.Errorf("progress = %+v", last)
	}
}

func TestDownloadToFolderNeverOverwrites(t *testing.T) {
	e := newEnv(t)
	id := e.srv.AddFile("a.txt", "text/plain", []byte("new"))
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, _, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "a (1).txt" {
		t.Errorf("path = %q", path)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "mine" {
		t.Errorf("existing file now holds %q", got)
	}
}

func TestDownloadToFolderResumes(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 10)
	id := e.srv.AddFile("big.bin", "application/octet-stream", data)
	dir := t.TempDir()

	e.srv.Inject(pathHas("/chunks/9"), fakeserver.Fault{Status: 400, Code: "invalid_input"}, 1)
	if _, _, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{}); err == nil {
		t.Fatal("download should have failed")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "big.bin"+partSuffix+sidecarSuffix))
	if err != nil {
		t.Fatalf("no resume record after a failure: %v", err)
	}
	var record sidecar
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Done) == 0 || len(record.Done) >= 10 {
		t.Fatalf("done = %v, want some but not all chunks", record.Done)
	}

	before := e.srv.Requests("/chunks/")
	path, _, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fetched := e.srv.Requests("/chunks/") - before; fetched != 10-len(record.Done) {
		t.Errorf("second run fetched %d chunks, want %d (done before: %v)", fetched, 10-len(record.Done), record.Done)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
		t.Error("resumed file differs")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("folder holds %d entries after success", len(entries))
	}
}

func TestDownloadToFolderRestartsWhenTheRecordDoesNotMatch(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 4)
	id := e.srv.AddFile("a.bin", "x", data)
	dir := t.TempDir()
	e.srv.Inject(pathHas("/chunks/3"), fakeserver.Fault{Status: 400, Code: "invalid_input"}, 1)
	_, _, _ = e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{})

	recordPath := filepath.Join(dir, "a.bin"+partSuffix+sidecarSuffix)
	raw, _ := os.ReadFile(recordPath)
	tampered := strings.Replace(string(raw), `"keyVersion":1`, `"keyVersion":2`, 1)
	if tampered == string(raw) {
		t.Fatal("record has no keyVersion to change")
	}
	_ = os.WriteFile(recordPath, []byte(tampered), 0o644)

	before := e.srv.Requests("/chunks/")
	path, _, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fetched := e.srv.Requests("/chunks/") - before; fetched != 4 {
		t.Errorf("fetched %d chunks, want a fresh start of 4", fetched)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
		t.Error("file differs")
	}
}

// interrupt downloads a 10-chunk file into dir and fails at the last chunk, leaving a part file and a record.
func interrupt(t *testing.T, e *env, dir string) (File, sidecar) {
	t.Helper()
	data := randomData(e.srv.ChunkSize * 10)
	id := e.srv.AddFile("big.bin", "application/octet-stream", data)
	e.srv.Inject(pathHas("/chunks/9"), fakeserver.Fault{Status: 400, Code: "invalid_input"}, 1)
	_, file, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{})
	if err == nil {
		t.Fatal("download should have failed")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "big.bin"+partSuffix+sidecarSuffix))
	if err != nil {
		t.Fatalf("no resume record after a failure: %v", err)
	}
	var record sidecar
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Done) == 0 || len(record.Done) >= 10 {
		t.Fatalf("done = %v, want some but not all chunks", record.Done)
	}
	return file, record
}

// finishAndCheck reruns the download and checks the result and how many chunks were fetched.
func finishAndCheck(t *testing.T, e *env, file File, dir string, wantFetched int) {
	t.Helper()
	before := e.srv.Requests("/chunks/")
	path, _, err := e.eng.DownloadToFolder(context.Background(), file.ID, dir, FolderDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fetched := e.srv.Requests("/chunks/") - before; fetched != wantFetched {
		t.Errorf("second run fetched %d chunks, want %d", fetched, wantFetched)
	}
	_, _, want := e.srv.OpenFile(file.ID)
	if got, _ := os.ReadFile(path); !bytes.Equal(got, want) {
		t.Error("finished file differs")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("folder holds %d entries after success, want only the file", len(entries))
	}
}

func TestDownloadToFolderCancelThenResume(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 12)
	id := e.srv.AddFile("big.bin", "application/octet-stream", data)
	dir := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	_, file, err := e.eng.DownloadToFolder(ctx, id, dir, FolderDownloadOptions{Progress: func(p Progress) {
		if p.ChunksDone == 3 {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	partial, ok := FindPartialDownload(file, dir)
	if !ok || partial.ChunksDone < 3 || partial.ChunksDone >= 12 {
		t.Fatalf("partial = %+v, %v; want 3 or more but not all chunks", partial, ok)
	}

	var first, last Progress
	before := e.srv.Requests("/chunks/")
	path, _, err := e.eng.DownloadToFolder(context.Background(), id, dir, FolderDownloadOptions{Progress: func(p Progress) {
		if first.ChunksTotal == 0 {
			first = p
		}
		last = p
	}})
	if err != nil {
		t.Fatal(err)
	}
	if fetched := e.srv.Requests("/chunks/") - before; fetched != 12-partial.ChunksDone {
		t.Errorf("fetched %d chunks, want %d", fetched, 12-partial.ChunksDone)
	}
	if first.ChunksTotal != 12 || last.ChunksDone != 12 || last.BytesDone != int64(len(data)) {
		t.Errorf("progress first = %+v, last = %+v; finished chunks must be counted", first, last)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
		t.Error("resumed file differs")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("folder holds %d entries after success", len(entries))
	}
}

func TestFindAndDiscardPartialDownload(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, record := interrupt(t, e, dir)

	partial, ok := FindPartialDownload(file, dir)
	if !ok {
		t.Fatal("no partial download found")
	}
	if partial.ChunksDone != len(record.Done) || partial.ChunksTotal != 10 || partial.BytesTotal != file.Size ||
		partial.BytesDone != int64(len(record.Done)*e.srv.ChunkSize) || filepath.Base(partial.Path) != "big.bin"+partSuffix {
		t.Errorf("partial = %+v, record has %d chunks", partial, len(record.Done))
	}

	if err := DiscardPartialDownload(file, dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d entries left after discard", len(entries))
	}
	if _, ok := FindPartialDownload(file, dir); ok {
		t.Error("partial still found after discard")
	}
	if err := DiscardPartialDownload(file, dir); err != nil {
		t.Errorf("discarding nothing: %v", err)
	}
	finishAndCheck(t, e, file, dir, 10)
}

func TestFindPartialDownloadIgnoresOtherFiles(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, _ := interrupt(t, e, dir)

	other := file
	other.ID = "someone-else"
	if _, ok := FindPartialDownload(other, dir); ok {
		t.Error("a record of another file was offered")
	}
	short := file
	short.Size--
	if _, ok := FindPartialDownload(short, dir); ok {
		t.Error("a part file of the wrong size was offered")
	}
}

func TestDownloadToFolderFetchesAgainAChunkDamagedOnDisk(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, record := interrupt(t, e, dir)

	partPath := filepath.Join(dir, "big.bin"+partSuffix)
	raw, err := os.ReadFile(partPath)
	if err != nil {
		t.Fatal(err)
	}
	damaged := record.Done[len(record.Done)/2].Index
	raw[damaged*e.srv.ChunkSize+5] ^= 0xff
	if err := os.WriteFile(partPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	finishAndCheck(t, e, file, dir, 10-len(record.Done)+1)
}

func TestDownloadToFolderStartsOverWithAnUnreadableRecord(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, _ := interrupt(t, e, dir)

	recordPath := filepath.Join(dir, "big.bin"+partSuffix+sidecarSuffix)
	if err := os.WriteFile(recordPath, []byte(`{"version":2,"done":[{"ind`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := FindPartialDownload(file, dir); ok {
		t.Error("an unreadable record was offered")
	}
	finishAndCheck(t, e, file, dir, 10)
}

func TestDownloadToFolderStartsOverWithAWrongSizedPartFile(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, _ := interrupt(t, e, dir)

	if err := os.Truncate(filepath.Join(dir, "big.bin"+partSuffix), 100); err != nil {
		t.Fatal(err)
	}
	finishAndCheck(t, e, file, dir, 10)
}

func TestDownloadToFolderStartsOverWhenThePartFileIsGone(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, _ := interrupt(t, e, dir)

	if err := os.Remove(filepath.Join(dir, "big.bin"+partSuffix)); err != nil {
		t.Fatal(err)
	}
	finishAndCheck(t, e, file, dir, 10)
}

func TestDownloadToFolderStartsOverWhenTheFileChangedOnTheServer(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	file, _ := interrupt(t, e, dir)

	// The server's manifest no longer matches the record (here: it states no chunk hashes), so nothing is reused.
	e.srv.ChangeManifest = func(m *api.Manifest) {
		for i := range m.Chunks {
			m.Chunks[i].SHA256 = nil
		}
	}
	finishAndCheck(t, e, file, dir, 10)
}
