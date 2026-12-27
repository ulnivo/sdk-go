package ulnivo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// chunkLine is an HTTP client whose chunk uploads go through send, which reads the body itself. So a test sees when a
// chunk goes out, and not only when the server gets it.
type chunkLine struct {
	send func(body io.Reader, forward func(sealed []byte) (*http.Response, error)) (*http.Response, error)
}

func (l *chunkLine) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut {
		return http.DefaultTransport.RoundTrip(r)
	}
	defer r.Body.Close()
	return l.send(r.Body, func(sealed []byte) (*http.Response, error) {
		again := r.Clone(r.Context())
		again.Body = io.NopCloser(bytes.NewReader(sealed))
		return http.DefaultTransport.RoundTrip(again)
	})
}

func newLineEnv(t *testing.T, parallel int, line *chunkLine) *env {
	t.Helper()
	e := newEnv(t, func(c *Config) { c.HTTPClient = &http.Client{Transport: line}; c.MaxParallelChunks = parallel })
	e.srv.ChunkWriteLimit = int32(parallel)
	e.srv.Limits.MaxChunkUploadsInFlight, e.srv.Limits.MaxChunkUploadsInFlightPerFile = parallel, parallel
	return e
}

func (e *env) uploadChunks(count int) error {
	data := randomData(e.srv.ChunkSize * count)
	_, err := e.eng.Upload(context.Background(), bytes.NewReader(data), int64(len(data)), UploadOptions{Name: "a.bin"})
	return err
}

func TestTheNextChunksGoOutWhileTheOnesBeforeWaitForTheirAnswer(t *testing.T) {
	const parallel, chunks = 4, 8
	var mu sync.Mutex
	sending, peak, sent := 0, 0, 0
	allOut := make(chan struct{}) // closed when as many chunks are out as may be in flight, all without an answer
	e := newLineEnv(t, parallel, &chunkLine{send: func(body io.Reader, forward func([]byte) (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		sending++
		peak = max(peak, sending)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond) // time for a chunk too many to show up
		mu.Lock()
		sending-- // before the last byte is read, which is what lets the next chunk start
		mu.Unlock()
		sealed, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		if sent++; sent == parallel {
			close(allOut)
		}
		mu.Unlock()
		select {
		case <-allOut:
		case <-time.After(5 * time.Second):
			t.Error("no further chunk went out while the first ones waited for their answer")
		}
		return forward(sealed)
	}})

	if err := e.uploadChunks(chunks); err != nil {
		t.Fatal(err)
	}
	if peak > parallel/2 {
		t.Errorf("%d chunks were sent at the same time, want at most %d", peak, parallel/2)
	}
	if e.srv.Files() != 1 {
		t.Errorf("%d files, want 1", e.srv.Files())
	}
}

func TestAnAttemptThatFailsBeforeItsLastByteLetsTheNextChunkGo(t *testing.T) {
	var mu sync.Mutex
	failures := 3
	e := newLineEnv(t, 2, &chunkLine{send: func(body io.Reader, forward func([]byte) (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		failures--
		fail := failures >= 0
		mu.Unlock()
		if fail {
			return nil, errors.New("the connection broke")
		}
		sealed, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		return forward(sealed)
	}})
	if err := e.uploadChunks(5); err != nil {
		t.Fatal(err)
	}
}

func TestAChunkThatWaitsForItsTurnIsNotSentAfterClose(t *testing.T) {
	var e *env
	var calls atomic.Int32
	second := make(chan struct{})
	e = newLineEnv(t, 2, &chunkLine{send: func(body io.Reader, forward func([]byte) (*http.Response, error)) (*http.Response, error) {
		if calls.Add(1) > 1 {
			close(second)
			return nil, context.Canceled
		}
		for end := time.Now().Add(5 * time.Second); e.eng.throttle.inFlightNow() < 2; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Error("the second chunk never came to wait for its turn")
				break
			}
		}
		e.eng.Close()
		sealed, err := io.ReadAll(body) // from here on it is the second chunk's turn
		if err != nil {
			return nil, err
		}
		select {
		case <-second:
			t.Error("a chunk was sent after Close")
		case <-time.After(50 * time.Millisecond):
		}
		return forward(sealed)
	}})
	if err := e.uploadChunks(2); !errors.Is(err, ErrClosed) {
		t.Errorf("upload: %v, want ErrClosed", err)
	}
}

func (t *throttle) inFlightNow() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inFlight
}

func TestThrottleLetsHalfOfTheChunksInFlightBeSent(t *testing.T) {
	full, cancel := context.WithCancel(context.Background())
	cancel() // a wait that cannot end at once ends with an error
	for limit, want := range map[int]int{1: 1, 2: 1, 3: 2, 4: 2, 8: 4} {
		th := newThrottle()
		th.begin(limit)
		var sent []func()
		for {
			done, err := th.startSending(full)
			if err != nil {
				break
			}
			sent = append(sent, done)
		}
		if len(sent) != want {
			t.Errorf("limit %d: %d sent at once, want %d", limit, len(sent), want)
		}
		sent[0]()
		sent[0]() // twice gives back one place only
		if th.sending != want-1 {
			t.Errorf("limit %d: %d still sending, want %d", limit, th.sending, want-1)
		}
	}
}
