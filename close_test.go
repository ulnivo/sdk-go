package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestAClosedEngineRefusesEverythingThatNeedsAKeyAndAsksTheServerNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.srv.AddFile("a.txt", "text/plain", []byte("hello"))
	before := e.srv.Requests("")

	e.eng.Close()
	e.eng.Close() // twice is fine

	for name, use := range map[string]func() error{
		"upload": func() error {
			_, err := e.eng.Upload(ctx, strings.NewReader("hello"), 5, UploadOptions{Name: "b.txt"})
			return err
		},
		"download": func() error { _, err := e.eng.Download(ctx, id, &memFile{}, DownloadOptions{}); return err },
		"download to folder": func() error {
			_, _, err := e.eng.DownloadToFolder(ctx, id, t.TempDir(), FolderDownloadOptions{})
			return err
		},
		"list files":    func() error { _, err := e.eng.ListFiles(ctx, ListOptions{}); return err },
		"list folders":  func() error { _, err := e.eng.ListFolders(ctx, ListFoldersOptions{}); return err },
		"find folder":   func() error { _, err := e.eng.FindFolder(ctx, "", "x"); return err },
		"create folder": func() error { _, err := e.eng.CreateFolder(ctx, "", "x"); return err },
	} {
		if err := use(); !errors.Is(err, ErrClosed) {
			t.Errorf("%s: %v, want ErrClosed", name, err)
		}
	}
	if after := e.srv.Requests(""); after != before {
		t.Errorf("%d requests were sent by a closed engine", after-before)
	}
	if e.srv.Files() != 1 || e.srv.Folders() != 0 {
		t.Errorf("a closed engine left %d files and %d folders, want the 1 file from before", e.srv.Files(), e.srv.Folders())
	}
}

// The dangerous moment: every chunk is stored, and the keys are erased just before the file is locked with one.
func TestClosingBeforeTheLastStepOfAnUploadNeverLocksTheFileWithAnErasedKey(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize*2 + 1)

	_, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a.bin", Progress: func(p Progress) {
		if p.ChunksDone == p.ChunksTotal {
			e.eng.Close()
		}
	}})

	if !errors.Is(err, ErrClosed) {
		t.Errorf("upload: %v, want ErrClosed", err)
	}
	if got := e.srv.Requests("/complete"); got != 0 {
		t.Errorf("the file was finished with an erased key (%d requests)", got)
	}
}

func TestClosingStopsARunningTransferBeforeItsNextChunk(t *testing.T) {
	const chunks = 12
	e := newEnv(t, func(c *Config) { c.MaxParallelChunks = 1 })
	data := randomData(e.srv.ChunkSize * chunks)
	id := e.srv.AddFile("a.bin", "", data)
	closeAfterTheFirst := func(p Progress) { e.eng.Close() }

	_, err := e.eng.Download(context.Background(), id, &memFile{}, DownloadOptions{Progress: closeAfterTheFirst})
	if got := e.srv.Requests("/chunks/"); !errors.Is(err, ErrClosed) || got != 1 {
		t.Errorf("download: %v after %d chunks, want ErrClosed after 1", err, got)
	}

	e = newEnv(t, func(c *Config) { c.MaxParallelChunks = 1 })
	_, err = e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a.bin", Progress: closeAfterTheFirst})
	if got := e.srv.Requests("PUT "); !errors.Is(err, ErrClosed) || got != 1 {
		t.Errorf("upload: %v after %d chunks, want ErrClosed after 1", err, got)
	}
}

func TestDriveKeys_AKeyInUseSurvivesWipeAndNothingComesBackAfterIt(t *testing.T) {
	held, want := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{7}, 32)
	keys := &driveKeys{keys: map[int][]byte{}}
	if err := keys.add(map[int][]byte{1: held}); err != nil {
		t.Fatal(err)
	}
	inUse, version, err := keys.current()
	if err != nil || version != 1 {
		t.Fatalf("current = version %d, %v", version, err)
	}

	keys.wipe()

	if !bytes.Equal(inUse, want) {
		t.Error("wipe changed a key that is in use")
	}
	if !bytes.Equal(held, make([]byte, 32)) {
		t.Error("wipe left the held key in memory")
	}
	late := slices.Clone(want)
	if err := keys.add(map[int][]byte{2: late}); !errors.Is(err, ErrClosed) || !bytes.Equal(late, make([]byte, 32)) {
		t.Errorf("a key that came too late: %v, want ErrClosed and the key erased", err)
	}
	if _, err := keys.get(1); !errors.Is(err, ErrClosed) {
		t.Errorf("get after wipe: %v, want ErrClosed", err)
	}
	if _, _, err := keys.current(); !errors.Is(err, ErrClosed) {
		t.Errorf("current after wipe: %v, want ErrClosed", err)
	}
}

// Close comes at any moment of several uploads: each one ends with ErrClosed, or its file opens with the real key.
func TestClosingAtAnyMomentLeavesOnlyFilesThatOpen(t *testing.T) {
	for closeAfter := range 9 {
		e := newEnv(t)
		var progress sync.Mutex
		steps := 0
		count := func(Progress) {
			progress.Lock()
			defer progress.Unlock()
			if steps++; steps == closeAfter+1 {
				go e.eng.Close()
			}
		}
		var uploads sync.WaitGroup
		for range 3 {
			uploads.Add(1)
			go func() {
				defer uploads.Done()
				data := randomData(e.srv.ChunkSize*2 + 5)
				file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a.bin", Progress: count})
				if err != nil {
					if !errors.Is(err, ErrClosed) {
						t.Errorf("close after %d steps: %v, want ErrClosed", closeAfter, err)
					}
					return
				}
				if name, _, stored := e.srv.OpenFile(file.ID); name != "a.bin" || !bytes.Equal(stored, data) {
					t.Errorf("close after %d steps: a finished file does not open", closeAfter)
				}
			}()
		}
		uploads.Wait()
	}
}
