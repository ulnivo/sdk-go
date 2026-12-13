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
	client     *api.Client
	driveID    string
	drive      Drive
	drives     []Drive
	accountKey []byte
	// driveKeys holds the organization keys by key version; it is nil in the personal drive, where the account key is
	// the drive key. keyVersion is the version new files and folders use.
	driveKeys   map[int][]byte
	keyVersion  int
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
	e.drives = drivesOf(material)
	chosen, err := chooseDrive(e.drives, cfg.DriveID)
	if err != nil {
		e.Close()
		return nil, err
	}
	e.drive, e.driveID = chosen, chosen.ID
	e.keyVersion = 1
	if chosen.Organization {
		if err = e.openOrganizationKeys(ctx, material); err != nil {
			e.Close()
			return nil, err
		}
	}
	return e, nil
}

var (
	// ErrDriveNotAllowed means the token is limited to drives that do not include the one asked for. It is found at
	// sign-in, so a transfer does not fail on its first request.
	ErrDriveNotAllowed = errors.New("ulnivo: this token may not use that drive; make a token that names it")
	// ErrNoDrive means the server lists no drive for this token (for example it names only an organization the person
	// has left).
	ErrNoDrive = errors.New("ulnivo: this token can work in no drive; make a token that names a drive you belong to")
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
	// Organization says whether the drive is an organization's (its key comes from the organization).
	Organization bool
}

func drivesOf(material api.KeyMaterial) []Drive {
	drives := make([]Drive, len(material.Drives))
	for position, drive := range material.Drives {
		drives[position] = Drive{ID: strings.ToLower(drive.ID), Name: drive.Name, Organization: drive.Type == "organization"}
	}
	return drives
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
// work in. The server lists a drive only if the token names it (or has no drive list, which gives the personal
// drive), and the user still belongs to it, so an organization drive is never picked for a token that does not name it.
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

// ListDrives asks the server which drives the token can work in, without opening any key. A token with no drive list
// can work in the personal drive; a token that names organizations can work in each one the person still belongs to.
func ListDrives(ctx context.Context, cfg Config) ([]Drive, error) {
	token, err := crypto.ParseToken(cfg.Token)
	if err != nil {
		return nil, err
	}
	client, err := api.New(api.Config{BaseURL: cfg.BaseURL, Bearer: token.Bearer(), HTTPClient: cfg.HTTPClient,
		Retry:     retry.Policy{MaxAttempts: cfg.Retry.MaxAttempts, BaseDelay: cfg.Retry.BaseDelay, MaxDelay: cfg.Retry.MaxDelay, Sleep: cfg.sleep, Jitter: cfg.jitter},
		UserAgent: cfg.UserAgent})
	if err != nil {
		return nil, err
	}
	material, err := client.KeyMaterial(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching key material: %w", err)
	}
	return drivesOf(material), nil
}

// openOrganizationKeys fetches the sealed copies of the organization key and opens each with the account's private key.
func (e *Engine) openOrganizationKeys(ctx context.Context, material api.KeyMaterial) error {
	wrappedPrivate, err := crypto.DecodeBase64URL(material.WrappedPrivateKey)
	if err != nil || material.PublicKey == "" {
		return fmt.Errorf("key material: private key: %w", ErrDamaged)
	}
	publicKey, err := crypto.DecodeBase64URL(material.PublicKey)
	if err != nil {
		return fmt.Errorf("key material: public key: %w", ErrDamaged)
	}
	privateScalar, err := crypto.OpenPrivateKey(e.accountKey, wrappedPrivate, material.PublicKey)
	if err != nil {
		return fmt.Errorf("%w: private key: %v", ErrDamaged, err)
	}
	defer clear(privateScalar)
	keys, err := e.client.OrganizationKeys(ctx, e.driveID)
	if err != nil {
		return fmt.Errorf("fetching the organization key: %w", err)
	}
	e.driveKeys = map[int][]byte{}
	for _, item := range keys.Keys {
		sealed, err := crypto.DecodeBase64URL(item.SealedOrganizationKey)
		if err != nil {
			return fmt.Errorf("%w: sealed organization key: %v", ErrDamaged, err)
		}
		key, err := crypto.OpenSealedOrganizationKey(privateScalar, publicKey, sealed, item.KeyVersion)
		if err != nil {
			return fmt.Errorf("%w: organization key version %d: %v", ErrDamaged, item.KeyVersion, err)
		}
		e.driveKeys[item.KeyVersion] = key
	}
	e.keyVersion = keys.CurrentKeyVersion
	if _, ok := e.driveKeys[e.keyVersion]; !ok {
		return fmt.Errorf("%w: the server sent no copy of the current organization key (version %d)", ErrDamaged, e.keyVersion)
	}
	return nil
}

// DriveID is the id of the drive this engine works in.
func (e *Engine) DriveID() string { return e.driveID }

// Drive is the drive this engine works in.
func (e *Engine) Drive() Drive { return e.drive }

// Drives are all the drives the token can work in.
func (e *Engine) Drives() []Drive { return slices.Clone(e.drives) }

// driveKey is the key that wraps the file, folder and tag keys of the given key version: the account key in the
// personal drive, the organization key of that version in an organization drive.
func (e *Engine) driveKey(version int) ([]byte, error) {
	if e.driveKeys == nil {
		return e.accountKey, nil
	}
	key, ok := e.driveKeys[version]
	if !ok {
		return nil, fmt.Errorf("%w: no organization key for version %d (issue the token again after a key rotation)", ErrDamaged, version)
	}
	return key, nil
}

// newItemKey is the drive key and version new files and folders are wrapped with.
func (e *Engine) newItemKey() ([]byte, int) {
	key, _ := e.driveKey(e.keyVersion)
	return key, e.keyVersion
}

// Close wipes the keys from memory. The Engine must not be used afterwards.
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		clear(e.accountKey)
		for _, key := range e.driveKeys {
			clear(key)
		}
	})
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
