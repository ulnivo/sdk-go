package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ulnivo/sdk-go/internal/retry"
)

// Error is an error answer of the server (spec/openapi.yaml, schema Error).
type Error struct {
	Status     int
	Code       string
	Title      string
	Detail     string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	text := fmt.Sprintf("ulnivo server answered %d %s", e.Status, e.Code)
	if e.Detail != "" {
		text += ": " + e.Detail
	}
	if e.RetryAfter > 0 {
		text += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return text
}

// transportError is a failure to send a request or to read an answer.
type transportError struct{ err error }

func (e *transportError) Error() string { return "ulnivo request failed: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

// HasCode reports whether err is a server error with this code.
func HasCode(err error, code string) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// RetryAdvice classifies any error of this package for the retry policy.
func RetryAdvice(err error) retry.Advice {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return retry.Advice{Retry: true, After: apiErr.RetryAfter}
		}
		return retry.Advice{}
	}
	var transport *transportError
	if errors.As(err, &transport) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return retry.Advice{Retry: true}
	}
	return retry.Advice{}
}

// refusedAdvice retries only answers that say the server did not act on the request.
func refusedAdvice(err error) retry.Advice {
	var apiErr *Error
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusTooManyRequests || apiErr.Status == http.StatusServiceUnavailable) {
		return RetryAdvice(err)
	}
	return retry.Advice{}
}

// IsBusy reports whether err means the server asked the client to slow down (429 or 503).
func IsBusy(err error) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusTooManyRequests || apiErr.Status == http.StatusServiceUnavailable)
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Duration(max(seconds, 0)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}
