// Package ulnivo is the Ulnivo Go SDK (transfer engine): with an API token it encrypts and uploads files, and downloads
// and decrypts them with parallel chunks, retries and resume. It has no command-line or UI code.
//
// The SDK implements spec/WIRE-FORMAT.md and the sdk endpoints of spec/openapi.yaml. All cryptography runs
// on this device; the server only sees sealed bytes.
package ulnivo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
	"github.com/ulnivo/sdk-go/internal/retry"
)

const defaultParallelChunks = 4

var (
	// ErrDamaged means downloaded data did not open or its sizes did not add up (damaged or foreign data).
	ErrDamaged = errors.New("ulnivo: file is damaged")
	// ErrUnavailable means the server's API is paused or switched off right now.
	ErrUnavailable = errors.New("ulnivo: the API is not available right now")
)

// ServerError is an error answer of the server. Switch on its Code, never on its Detail.
type ServerError = api.Error

// Config configures Open.
type Config struct {
	// BaseURL is the server address, with or without the /api/v1 suffix.
	BaseURL string
	// Token is the whole API token: ulnivo_pat_<authPart>.<unlockPart>. Only the part before the dot is sent.
	Token string
	// HTTPClient is optional; the default has no overall timeout, so use contexts to bound a transfer.
	HTTPClient *http.Client
	// MaxParallelChunks caps chunks in flight per download; 0 means 4. The server's limit also applies.
	MaxParallelChunks int
	// Retry sets the attempts and waits for failed requests; zero fields use the defaults.
	Retry RetryConfig
	// UserAgent is optional.
	UserAgent string

	sleep  func(context.Context, time.Duration) error
	jitter func() float64
}

// RetryConfig controls how failed requests are repeated.
type RetryConfig struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// Engine does transfers for one API token. It is safe for concurrent use until Close.
type Engine struct {
	client      *api.Client
	driveID     string
	accountKey  []byte
	maxParallel int
	throttle    *throttle
	closeOnce   sync.Once
}

// Open signs in with the token: it fetches the token's key material and opens the account key with the unlock part.
func Open(ctx context.Context, cfg Config) (*Engine, error) {
	token, err := crypto.ParseToken(cfg.Token)
	if err != nil {
		return nil, err
	}
	e := &Engine{maxParallel: cfg.MaxParallelChunks, throttle: newThrottle()}
	if e.maxParallel <= 0 {
		e.maxParallel = defaultParallelChunks
	}
	policy := retry.Policy{
		MaxAttempts: cfg.Retry.MaxAttempts, BaseDelay: cfg.Retry.BaseDelay, MaxDelay: cfg.Retry.MaxDelay,
		OnRetry: e.noteRetry, Sleep: cfg.sleep, Jitter: cfg.jitter,
	}
	e.client, err = api.New(api.Config{BaseURL: cfg.BaseURL, Bearer: token.Bearer(), HTTPClient: cfg.HTTPClient, Retry: policy, UserAgent: cfg.UserAgent})
	if err != nil {
		return nil, err
	}
	material, err := e.client.KeyMaterial(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching key material: %w", err)
	}
	wrapped, err := crypto.DecodeBase64URL(material.WrappedAccountKey)
	if err != nil {
		return nil, fmt.Errorf("key material: wrapped account key: %w", err)
	}
	if e.accountKey, err = token.OpenAccountKey(material.TokenID, wrapped); err != nil {
		return nil, fmt.Errorf("opening the account key with the token's unlock part: %w", err)
	}
	e.driveID = material.UserID
	return e, nil
}

// Close wipes the account key from memory. The Engine must not be used afterwards.
func (e *Engine) Close() {
	e.closeOnce.Do(func() { clear(e.accountKey) })
}

// Limits is what the server currently allows this token. Nil numbers mean "no limit stated".
type Limits struct {
	State                    string
	MaxChunksInFlight        int
	MaxChunksInFlightPerFile int
	// MaxChunkUploadsInFlight and ...PerFile are the upload limits; 0 means the server did not say (an older server).
	MaxChunkUploadsInFlight         int
	MaxChunkUploadsInFlightPerFile  int
	BytesPerSecond                  *int64
	RemainingDownloadBytesToday     *int64
	RemainingDownloadBytesThisMonth *int64
	RemainingUploadBytesToday       *int64
	MaxFileSizeBytes                int64
	ChunkSizeBytes                  int64
	RetryAfter                      time.Duration
}

// Limits fetches the current limits.
func (e *Engine) Limits(ctx context.Context) (Limits, error) {
	l, err := e.client.Limits(ctx)
	if err != nil {
		return Limits{}, err
	}
	out := Limits{
		State: l.APIState, MaxChunksInFlight: l.MaxChunksInFlight, MaxChunksInFlightPerFile: l.MaxChunksInFlightPerFile,
		MaxChunkUploadsInFlight: l.MaxChunkUploadsInFlight, MaxChunkUploadsInFlightPerFile: l.MaxChunkUploadsInFlightPerFile,
		BytesPerSecond: l.BytesPerSecond, RemainingDownloadBytesToday: l.RemainingDownloadBytesToday,
		RemainingDownloadBytesThisMonth: l.RemainingDownloadBytesThisMonth, RemainingUploadBytesToday: l.RemainingUploadBytesToday,
		MaxFileSizeBytes: l.MaxFileSizeBytes, ChunkSizeBytes: l.ChunkSizeBytes,
	}
	if l.RetryAfterSeconds != nil {
		out.RetryAfter = time.Duration(*l.RetryAfterSeconds) * time.Second
	}
	return out, nil
}

// checkAvailable refuses transfers while the server says the API is paused or off.
func (l Limits) checkAvailable() error {
	if l.State == "paused" || l.State == "disabled" {
		if l.RetryAfter > 0 {
			return fmt.Errorf("%w: state %q, retry in %s", ErrUnavailable, l.State, l.RetryAfter)
		}
		return fmt.Errorf("%w: state %q", ErrUnavailable, l.State)
	}
	return nil
}

// noteRetry makes parallel downloads back off when the server answers 429 or 503.
func (e *Engine) noteRetry(err error) {
	if api.IsBusy(err) {
		e.throttle.shrink()
	}
}

// ErrorCode returns the server's stable error code inside err, or "" when err is not a server error.
func ErrorCode(err error) string {
	var se *ServerError
	if errors.As(err, &se) {
		return se.Code
	}
	return ""
}
