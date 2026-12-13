package ulnivo

import (
	"sync"
	"time"
)

// ChunkProgress reports a chunk that is on its way right now, so a program can show a smooth bar instead of
// waiting for whole chunks. Sent and Size are sealed bytes (the chunk as it travels); PlainSize is the size of
// the chunk's content. Sent can start again from a lower number when a failed chunk is sent again.
type ChunkProgress struct {
	Index     int
	Sent      int64
	Size      int64
	PlainSize int64
	// Done is set on the one report that says the chunk is completely finished (stored by the server, or written to
	// disk). Chunks can finish in any order.
	Done bool
}

// liveInterval is the least time between two reports for the same chunk. The last report of a chunk (Sent == Size)
// is always sent. Tests set it to 0.
var liveInterval = 100 * time.Millisecond

// liveReporter turns the byte counts of the connection into ChunkProgress calls. Calls never overlap.
type liveReporter struct {
	mu   sync.Mutex
	fn   func(ChunkProgress)
	last map[int]time.Time
}

func newLiveReporter(fn func(ChunkProgress)) *liveReporter {
	if fn == nil {
		return nil
	}
	return &liveReporter{fn: fn, last: map[int]time.Time{}}
}

// finished tells the listener that a chunk is completely done: sent and acknowledged, or fetched and written.
func (l *liveReporter) finished(index int, plain int64) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, index)
	l.fn(ChunkProgress{Index: index, Sent: plain, Size: plain, PlainSize: plain, Done: true})
}

// forChunk returns the callback for one chunk, or nil when nobody listens.
func (l *liveReporter) forChunk(index int, size, plain int64) func(sent int64) {
	if l == nil {
		return nil
	}
	return func(sent int64) {
		l.mu.Lock()
		defer l.mu.Unlock()
		now := time.Now()
		if sent < size && now.Sub(l.last[index]) < liveInterval {
			return
		}
		l.last[index] = now
		l.fn(ChunkProgress{Index: index, Sent: sent, Size: size, PlainSize: plain})
	}
}
