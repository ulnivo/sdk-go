package ulnivo

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
