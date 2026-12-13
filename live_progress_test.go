package ulnivo

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// liveLog records ChunkProgress calls and notices overlapping calls.
type liveLog struct {
	mu      sync.Mutex
	events  []ChunkProgress
	running atomic.Int32
	overlap atomic.Bool
}

func (l *liveLog) add(p ChunkProgress) {
	if l.running.Add(1) > 1 {
		l.overlap.Store(true)
	}
	l.mu.Lock()
	l.events = append(l.events, p)
	l.mu.Unlock()
	time.Sleep(200 * time.Microsecond) // gives an overlapping call the chance to show up
	l.running.Add(-1)
}

// readStepForTest is the read size of the SDK (32 KiB); chunks bigger than a few of those must report several times.
const readStepForTest = 32 << 10

func noInterval(t *testing.T) {
	old := liveInterval
	liveInterval = 0
	t.Cleanup(func() { liveInterval = old })
}

// checkLive checks the events of every chunk: right index, growing, ending at the full size, and reported more than once.
func checkLive(t *testing.T, log *liveLog, chunks int, plainSizes func(i int) int64) {
	t.Helper()
	if log.overlap.Load() {
		t.Error("ChunkProgress calls overlapped")
	}
	byChunk := map[int][]ChunkProgress{}
	finished := map[int]int{}
	for _, ev := range log.events {
		if ev.Done { // the "finished" report is checked on its own
			finished[ev.Index]++
			continue
		}
		byChunk[ev.Index] = append(byChunk[ev.Index], ev)
	}
	for i := 0; i < chunks; i++ {
		if finished[i] != 1 {
			t.Errorf("chunk %d: %d finished reports, want 1", i, finished[i])
		}
	}
	if len(byChunk) != chunks {
		t.Fatalf("events for %d chunks, want %d", len(byChunk), chunks)
	}
	for i := 0; i < chunks; i++ {
		evs := byChunk[i]
		if len(evs) < 2 && evs[0].Size > 3*readStepForTest {
			t.Errorf("chunk %d: %d events, want several while it moves", i, len(evs))
		}
		prev := int64(0)
		for _, ev := range evs {
			if ev.Sent < prev || ev.Sent > ev.Size || ev.Sent <= 0 {
				t.Errorf("chunk %d: sent %d after %d of %d", i, ev.Sent, prev, ev.Size)
			}
			if ev.PlainSize != plainSizes(i) {
				t.Errorf("chunk %d: plain size %d, want %d", i, ev.PlainSize, plainSizes(i))
			}
			prev = ev.Sent
		}
		if last := evs[len(evs)-1]; last.Sent != last.Size {
			t.Errorf("chunk %d: last event %d of %d", i, last.Sent, last.Size)
		}
	}
}

func TestUploadReportsBytesWhileAChunkIsSent(t *testing.T) {
	noInterval(t)
	e := newEnv(t)
	e.srv.ChunkSize = 300 << 10
	data := randomData(e.srv.ChunkSize*2 + 1000)
	log := &liveLog{}
	var last Progress
	_, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{
		Name: "live.bin", ChunkProgress: log.add, Progress: func(p Progress) { last = p },
	})
	if err != nil {
		t.Fatal(err)
	}
	checkLive(t, log, 3, func(i int) int64 {
		if i < 2 {
			return int64(e.srv.ChunkSize)
		}
		return 1000
	})
	if last.ChunksDone != 3 {
		t.Errorf("per-chunk Progress still has to work: %+v", last)
	}
}

func TestDownloadReportsBytesWhileChunksArrive(t *testing.T) {
	noInterval(t)
	e := newEnv(t)
	e.srv.ChunkSize = 300 << 10
	data := randomData(e.srv.ChunkSize*3 + 5)
	id := e.srv.AddFile("live.bin", "x", data)
	log := &liveLog{}
	var dst memFile
	var last Progress
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{
		ChunkProgress: log.add, Progress: func(p Progress) { last = p },
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.data, data) {
		t.Fatal("downloaded bytes differ")
	}
	checkLive(t, log, 4, func(i int) int64 {
		if i < 3 {
			return int64(e.srv.ChunkSize)
		}
		return 5
	})
	if last.ChunksDone != 4 {
		t.Errorf("per-chunk Progress still has to work: %+v", last)
	}
}

func TestDownloadToFolderPassesChunkProgress(t *testing.T) {
	noInterval(t)
	e := newEnv(t)
	e.srv.ChunkSize = 300 << 10
	id := e.srv.AddFile("f.bin", "x", randomData(e.srv.ChunkSize*2))
	log := &liveLog{}
	if _, _, err := e.eng.DownloadToFolder(context.Background(), id, t.TempDir(), FolderDownloadOptions{ChunkProgress: log.add}); err != nil {
		t.Fatal(err)
	}
	if len(log.events) < 2 {
		t.Fatalf("%d events", len(log.events))
	}
}

func TestLiveReportsAreThrottled(t *testing.T) {
	// With the normal interval a fast chunk gives its first and its last report, not one per read.
	e := newEnv(t)
	e.srv.ChunkSize = 300 << 10
	data := randomData(e.srv.ChunkSize)
	id := e.srv.AddFile("f.bin", "x", data)
	log := &liveLog{}
	var dst memFile
	if _, err := e.eng.Download(context.Background(), id, &dst, DownloadOptions{ChunkProgress: log.add}); err != nil {
		t.Fatal(err)
	}
	if n := len(log.events); n > 4 {
		t.Errorf("%d events for one fast chunk, expected few", n)
	}
	if last := log.events[len(log.events)-1]; last.Sent != last.Size {
		t.Errorf("the final report is missing: %+v", last)
	}
}

func TestUploadWithoutChunkProgressStillWorks(t *testing.T) {
	e := newEnv(t)
	data := randomData(e.srv.ChunkSize * 2)
	file, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "plain.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, got := e.srv.OpenFile(file.ID); !bytes.Equal(got, data) {
		t.Error("stored bytes differ")
	}
}
