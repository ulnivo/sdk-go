// Package retry runs an operation again after errors that may pass, with exponential backoff and jitter.
package retry

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"
)

// Advice says whether an error is worth another attempt and how long the server asked to wait.
type Advice struct {
	Retry bool
	After time.Duration
}

// Policy sets how often and how long to wait. The zero value is replaced by DefaultPolicy.
type Policy struct {
	MaxAttempts   int
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	MaxRetryAfter time.Duration

	// OnRetry is called with the error before each wait.
	OnRetry func(error)

	// Sleep and Jitter exist so tests need no real time; nil uses the clock and math/rand.
	Sleep  func(context.Context, time.Duration) error
	Jitter func() float64
}

// DefaultPolicy is five attempts, 500 ms doubling up to 20 s, and no waiting for server delays above two minutes.
func DefaultPolicy() Policy {
	return Policy{MaxAttempts: 5, BaseDelay: 500 * time.Millisecond, MaxDelay: 20 * time.Second, MaxRetryAfter: 2 * time.Minute}
}

// Do calls fn until it succeeds, classify says stop, or the attempts are used up. fn gets the attempt number from 0.
func (p Policy) Do(ctx context.Context, classify func(error) Advice, fn func(attempt int) error) error {
	p = p.withDefaults()
	for attempt := 0; ; attempt++ {
		err := fn(attempt)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		advice := classify(err)
		if !advice.Retry || advice.After > p.MaxRetryAfter {
			return err
		}
		if attempt+1 >= p.MaxAttempts {
			return fmt.Errorf("giving up after %d attempts: %w", p.MaxAttempts, err)
		}
		if p.OnRetry != nil {
			p.OnRetry(err)
		}
		if err := p.Sleep(ctx, p.delay(attempt, advice.After)); err != nil {
			return err
		}
	}
}

// delay is the server's Retry-After plus up to 25% jitter, or the jittered backoff for this attempt.
func (p Policy) delay(attempt int, after time.Duration) time.Duration {
	if after > 0 {
		return after + time.Duration(float64(after)*0.25*p.Jitter())
	}
	backoff := p.BaseDelay << min(attempt, 30)
	if backoff <= 0 || backoff > p.MaxDelay {
		backoff = p.MaxDelay
	}
	return time.Duration(float64(backoff) * (0.5 + 0.5*p.Jitter()))
}

func (p Policy) withDefaults() Policy {
	d := DefaultPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = d.BaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = d.MaxDelay
	}
	if p.MaxRetryAfter <= 0 {
		p.MaxRetryAfter = d.MaxRetryAfter
	}
	if p.Sleep == nil {
		p.Sleep = sleepContext
	}
	if p.Jitter == nil {
		p.Jitter = rand.Float64
	}
	return p
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
