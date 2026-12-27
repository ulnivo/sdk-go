package ulnivo

import (
	"context"
	"sync"
)

// throttle limits how many chunks are in flight at once. It halves on busy answers and recovers one step
// at a time after as many successes as the current limit, never above its ceiling. Of the uploads in flight only
// some are sent at the same time (startSending).
type throttle struct {
	mu        sync.Mutex
	ceiling   int
	limit     int
	inFlight  int
	sending   int
	successes int
	changed   chan struct{}
}

func newThrottle() *throttle { return &throttle{changed: make(chan struct{})} }

// begin starts a transfer: it sets the most chunks in flight and, when nothing is in flight, forgets an earlier
// back-off so a busy answer from a past transfer does not slow this one.
func (t *throttle) begin(ceiling int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ceiling = ceiling
	if t.inFlight == 0 {
		t.limit, t.successes = ceiling, 0
	} else {
		t.limit = min(max(t.limit, 1), ceiling)
	}
	t.broadcast()
}

// setCeiling sets the most chunks in flight; the first call also sets the starting limit.
func (t *throttle) setCeiling(ceiling int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ceiling == 0 {
		t.limit = ceiling
	}
	t.ceiling = ceiling
	t.limit = min(t.limit, ceiling)
	t.broadcast()
}

// acquire waits for a free slot.
func (t *throttle) acquire(ctx context.Context) error {
	return t.waitFor(ctx, func() bool {
		if t.inFlight >= t.limit {
			return false
		}
		t.inFlight++
		return true
	})
}

// startSending waits until a chunk that has a slot may go out. The caller calls sent when its last byte is out, or
// when the attempt ends before that; calling it again does nothing.
//
// The server answers a chunk only when it is stored, seconds after the last byte. Chunks that start together also end
// together, and then nothing is sent until the answers are there. So only half of the chunks in flight (at least one)
// are sent at the same time, and the other half goes out while the first waits for its answers.
func (t *throttle) startSending(ctx context.Context) (sent func(), err error) {
	err = t.waitFor(ctx, func() bool {
		if t.sending >= (t.limit+1)/2 {
			return false
		}
		t.sending++
		return true
	})
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.sending--
		t.broadcast()
	}), nil
}

// waitFor returns when take, which runs under the lock, has taken what it wants.
func (t *throttle) waitFor(ctx context.Context, take func() bool) error {
	for {
		t.mu.Lock()
		taken, changed := take(), t.changed
		t.mu.Unlock()
		if taken {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// release frees a slot; ok says the chunk arrived, which counts toward recovery.
func (t *throttle) release(ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inFlight--
	if ok {
		t.successes++
		if t.limit < t.ceiling && t.successes >= t.limit {
			t.limit++
			t.successes = 0
		}
	}
	t.broadcast()
}

func (t *throttle) shrink() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.limit, t.successes = max(1, t.limit/2), 0
}

// current returns the present limit.
func (t *throttle) current() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.limit
}

func (t *throttle) broadcast() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// ceilingValue returns the most chunks in flight.
func (t *throttle) ceilingValue() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ceiling
}
