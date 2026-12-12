package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errBoom = errors.New("boom")

func testPolicy(sleeps *[]time.Duration) Policy {
	return Policy{
		MaxAttempts: 4, BaseDelay: time.Second, MaxDelay: 3 * time.Second, MaxRetryAfter: time.Minute,
		Jitter: func() float64 { return 1 },
		Sleep:  func(_ context.Context, d time.Duration) error { *sleeps = append(*sleeps, d); return nil },
	}
}

func always() func(error) Advice { return func(error) Advice { return Advice{Retry: true} } }

func TestSucceedsAfterFailures(t *testing.T) {
	var sleeps []time.Duration
	calls := 0
	err := testPolicy(&sleeps).Do(context.Background(), always(), func(int) error {
		calls++
		if calls < 3 {
			return errBoom
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	want := []time.Duration{time.Second, 2 * time.Second}
	if len(sleeps) != 2 || sleeps[0] != want[0] || sleeps[1] != want[1] {
		t.Errorf("sleeps = %v, want %v", sleeps, want)
	}
}

func TestBackoffIsCapped(t *testing.T) {
	var sleeps []time.Duration
	err := testPolicy(&sleeps).Do(context.Background(), always(), func(int) error { return errBoom })
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
	if len(sleeps) != 3 || sleeps[2] != 3*time.Second {
		t.Errorf("sleeps = %v, want the third capped at 3s", sleeps)
	}
}

func TestStopsOnPermanentError(t *testing.T) {
	var sleeps []time.Duration
	calls := 0
	err := testPolicy(&sleeps).Do(context.Background(), func(error) Advice { return Advice{} }, func(int) error {
		calls++
		return errBoom
	})
	if err != errBoom || calls != 1 || len(sleeps) != 0 {
		t.Errorf("err = %v, calls = %d, sleeps = %v", err, calls, sleeps)
	}
}

func TestServerDelayIsHonoredWithJitter(t *testing.T) {
	var sleeps []time.Duration
	retryAfter := func(error) Advice { return Advice{Retry: true, After: 4 * time.Second} }
	calls := 0
	_ = testPolicy(&sleeps).Do(context.Background(), retryAfter, func(int) error {
		calls++
		if calls == 1 {
			return errBoom
		}
		return nil
	})
	if len(sleeps) != 1 || sleeps[0] != 5*time.Second {
		t.Errorf("sleeps = %v, want [5s] (4s plus 25%% jitter)", sleeps)
	}
}

func TestDelayAboveLimitIsNotWaited(t *testing.T) {
	var sleeps []time.Duration
	tooLong := func(error) Advice { return Advice{Retry: true, After: time.Hour} }
	err := testPolicy(&sleeps).Do(context.Background(), tooLong, func(int) error { return errBoom })
	if err != errBoom || len(sleeps) != 0 {
		t.Errorf("err = %v, sleeps = %v", err, sleeps)
	}
}

func TestContextCancelStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := Policy{MaxAttempts: 5}
	err := p.Do(ctx, always(), func(int) error { cancel(); return errBoom })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
