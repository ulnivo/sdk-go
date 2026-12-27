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
	"slices"
	"strings"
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
	// DriveID is the drive to work in, by name ("Personal drive" or the organization's name) or by id. Empty works when
	// the token can work in exactly one drive; with several it is ErrDriveRequired. ListDrives shows the choices. An
	// organization drive needs a token whose drive list names it.
	DriveID string
	// Token is the whole API token: ulnivo_pat_<authPart>.<unlockPart>. Only the part before the dot is sent.
	Token string
	// HTTPClient is optional; the default has no overall timeout, so use contexts to bound a transfer.
	HTTPClient *http.Client
	// MaxParallelChunks caps chunks in flight per transfer; 0 means 4. The server's limit also applies.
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

// Engine does transfers for one API token. It is safe for concurrent use, and Close may be called at any time.
type Engine struct {
	client      *api.Client
	token       crypto.Token
	driveID     string
	drive       Drive
	drives      []Drive
	keys        *driveKeys
	maxParallel int
	throttle    *throttle
	closeOnce   sync.Once
}

// Open signs in with the token: it fetches the token's key material and opens the keys of the chosen drive with the
// unlock part. The token carries nothing but the keys of its drives, so nothing else of the account can be opened.
func Open(ctx context.Context, cfg Config) (*Engine, error) {
	token, err := crypto.ParseToken(cfg.Token)
	if err != nil {
		return nil, err
	}
	e := &Engine{token: token, keys: &driveKeys{keys: map[int][]byte{}}, maxParallel: cfg.MaxParallelChunks, throttle: newThrottle()}
	if e.maxParallel <= 0 {
		e.maxParallel = defaultParallelChunks
	}
	if e.client, err = api.New(clientConfig(cfg, token.Bearer(), e.noteRetry)); err != nil {
		return nil, err
	}
	material, err := e.client.KeyMaterial(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching key material: %w", err)
	}
	if e.drives, err = drivesOf(material); err != nil {
		return nil, err
	}
	if e.drive, err = chooseDrive(e.drives, cfg.DriveID); err != nil {
		return nil, err
	}
	e.driveID = e.drive.ID
	keys, err := openDriveKeys(token, material, e.driveID)
	if err != nil {
		return nil, err
	}
	return e, e.keys.add(keys)
}

// clientConfig is the configuration of the API client. The public endpoints need no bearer.
func clientConfig(cfg Config, bearer string, onRetry func(error)) api.Config {
	policy := retry.Policy{
		MaxAttempts: cfg.Retry.MaxAttempts, BaseDelay: cfg.Retry.BaseDelay, MaxDelay: cfg.Retry.MaxDelay,
		OnRetry: onRetry, Sleep: cfg.sleep, Jitter: cfg.jitter,
	}
	return api.Config{BaseURL: cfg.BaseURL, Bearer: bearer, HTTPClient: cfg.HTTPClient, Retry: policy, UserAgent: cfg.UserAgent}
}

var (
	// ErrDriveNotAllowed means the token is limited to drives that do not include the one asked for. It is found at
	// sign-in, so a transfer does not fail on its first request.
	ErrDriveNotAllowed = errors.New("ulnivo: this token may not use that drive; make a token that names it")
	// ErrServerTooOld means the server does not list the drives of the token with their keys: it is older than this SDK.
	// Update the server, or use an older SDK.
	ErrServerTooOld = errors.New("ulnivo: this server is too old for this version: it does not list the drives of a token with their keys (update the server)")
	// ErrNoDrive means the server answered with an empty drive list for this token: it names only organizations the
	// person no longer belongs to.
	ErrNoDrive = errors.New("ulnivo: this token names only organizations you no longer belong to; make a new token")
	// ErrDriveRequired means the token can work in several drives and Config.DriveID does not say which to use (it is a
	// name or an id), or a name matches more than one drive.
	ErrDriveRequired = errors.New("ulnivo: this token can work in several drives; say which one to use")
)

// Drive is a drive a token can work in. People choose one by Name or by ID.
type Drive struct {
	// ID is the drive id used in the API: your own id for the personal drive, or an organization id.
	ID string
	// Name is "Personal drive" or the organization's name.
	Name string
	// Organization says whether the drive is an organization's.
	Organization bool
}

func drivesOf(material api.KeyMaterial) ([]Drive, error) {
	if material.Drives == nil {
		return nil, ErrServerTooOld
	}
	drives := make([]Drive, len(*material.Drives))
	for position, drive := range *material.Drives {
		drives[position] = Drive{ID: strings.ToLower(drive.ID), Name: drive.Name, Organization: drive.Type == "organization"}
	}
	return drives, nil
}

// describeDrives lists drives as "Name (id)" for error messages.
func describeDrives(drives []Drive) string {
	parts := make([]string, len(drives))
	for position, drive := range drives {
		parts[position] = fmt.Sprintf("%s (%s)", drive.Name, drive.ID)
	}
	return strings.Join(parts, ", ")
}

// chooseDrive picks the drive from Config.DriveID (an id, or a name) and the drives the server says the token can
// work in. The server lists a drive only if the token names it and the user still belongs to it.
func chooseDrive(drives []Drive, requested string) (Drive, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		switch len(drives) {
		case 0:
			return Drive{}, ErrNoDrive
		case 1:
			return drives[0], nil
		default:
			return Drive{}, fmt.Errorf("%w: %s", ErrDriveRequired, describeDrives(drives))
		}
	}
	var byName []Drive
	for _, drive := range drives {
		if strings.EqualFold(drive.ID, requested) {
			return drive, nil
		}
		if strings.EqualFold(drive.Name, requested) {
			byName = append(byName, drive)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return Drive{}, fmt.Errorf("%w: %q is not one of %s", ErrDriveNotAllowed, requested, describeDrives(drives))
	default:
		return Drive{}, fmt.Errorf("%w: %q names several drives, use the id: %s", ErrDriveRequired, requested, describeDrives(byName))
	}
}

// ListDrives asks the server which drives the token can work in, without opening any key: those it was made for and
// that the person still belongs to.
func ListDrives(ctx context.Context, cfg Config) ([]Drive, error) {
	token, err := crypto.ParseToken(cfg.Token)
	if err != nil {
		return nil, err
	}
	client, err := api.New(clientConfig(cfg, token.Bearer(), nil))
	if err != nil {
		return nil, err
	}
	material, err := client.KeyMaterial(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching key material: %w", err)
	}
	return drivesOf(material)
}

// DriveID is the id of the drive this engine works in.
func (e *Engine) DriveID() string { return e.driveID }

// Drive is the drive this engine works in.
func (e *Engine) Drive() Drive { return e.drive }

// Drives are all the drives the token can work in.
func (e *Engine) Drives() []Drive { return slices.Clone(e.drives) }

// Close erases the keys from memory. Everything that needs them answers ErrClosed from then on, and a running transfer
// ends with ErrClosed before its next chunk: a file is never finished without its key. Close does not wait for that.
func (e *Engine) Close() {
	e.closeOnce.Do(e.keys.wipe)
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
