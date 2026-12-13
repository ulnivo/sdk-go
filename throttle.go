package ulnivo

import (
	"context"
	"sync"
)

// throttle limits how many chunk downloads run at once. It halves on busy answers and recovers one step
// at a time after as many successes as the current limit, never above its ceiling.
type throttle struct {
	mu        sync.Mutex
	ceiling   int
	limit     int
	inFlight  int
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
	for {
		t.mu.Lock()
		if t.inFlight < t.limit {
			t.inFlight++
			t.mu.Unlock()
			return nil
		}
		changed := t.changed
		t.mu.Unlock()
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
