package ulnivo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

// ErrNewKeyNeeded means the drive got a new key (someone was removed from the organization, or the owner replaced
// their keys) and this token has not received it yet. A browser adds it: open Ulnivo there once, unlock it, and try
// again. The server cannot do this, because it never sees the keys.
var ErrNewKeyNeeded = errors.New("ulnivo: this drive has a new key that the token does not have yet; open Ulnivo in the browser once, unlock it, and try again")

// keyVersionChanged is the server's answer to content wrapped with another key than the drive's current one.
const keyVersionChanged = "key_version_changed"

// ErrClosed means the Engine was closed: its keys are erased, so it can neither open nor lock anything any more. A
// transfer that was running when Close was called ends with it, too. Open a new Engine to go on.
var ErrClosed = errors.New("ulnivo: the engine is closed and its keys are erased; open a new one")

// driveKeys are the versions of one drive's key that the token carries. It is safe for concurrent use. It hands out
// copies and never the held keys: wipe erases those, and content locked with an erased key would be lost to its owner
// and open to everybody. Whoever gets a copy clears it after use.
type driveKeys struct {
	mu     sync.RWMutex
	keys   map[int][]byte
	newest int
	closed bool
}

// get returns a copy of the key with the given version, or ErrNewKeyNeeded or ErrClosed.
func (d *driveKeys) get(version int) ([]byte, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil, ErrClosed
	}
	key, held := d.keys[version]
	if !held {
		return nil, fmt.Errorf("%w (key version %d)", ErrNewKeyNeeded, version)
	}
	return slices.Clone(key), nil
}

// current returns a copy of the newest key and its version, or ErrClosed.
func (d *driveKeys) current() (key []byte, version int, err error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil, 0, ErrClosed
	}
	return slices.Clone(d.keys[d.newest]), d.newest, nil
}

// newestVersion is the version of the newest key, or ErrClosed.
func (d *driveKeys) newestVersion() (int, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return 0, ErrClosed
	}
	return d.newest, nil
}

// holdsAll says whether none of the versions is missing. It is ErrClosed after wipe.
func (d *driveKeys) holdsAll(versions []int) (bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return false, ErrClosed
	}
	for _, version := range versions {
		if _, held := d.keys[version]; !held {
			return false, nil
		}
	}
	return true, nil
}

// checkOpen is ErrClosed after wipe.
func (d *driveKeys) checkOpen() error {
	_, err := d.newestVersion()
	return err
}

// add keeps the versions not held yet; a version never changes. After wipe it keeps nothing and returns ErrClosed, so
// an answer of the server that comes too late does not bring the keys back.
func (d *driveKeys) add(versions map[int][]byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for version, key := range versions {
		if _, held := d.keys[version]; held || d.closed {
			clear(key)
			continue
		}
		d.keys[version] = key
		d.newest = max(d.newest, version)
	}
	if d.closed {
		return ErrClosed
	}
	return nil
}

// wipe erases the keys. From then on every other method answers ErrClosed.
func (d *driveKeys) wipe() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for _, key := range d.keys {
		clear(key)
	}
	clear(d.keys)
}

// openDriveKeys opens every version of the drive's key that the key material carries for this token.
func openDriveKeys(token crypto.Token, material api.KeyMaterial, driveID string) (map[int][]byte, error) {
	if material.Drives == nil {
		return nil, ErrServerTooOld
	}
	position := slices.IndexFunc(*material.Drives, func(drive api.Drive) bool { return strings.EqualFold(drive.ID, driveID) })
	if position < 0 {
		return nil, ErrDriveNotAllowed
	}
	items := (*material.Drives)[position].Keys
	if len(items) == 0 {
		return nil, ErrServerTooOld
	}
	keys := make(map[int][]byte, len(items))
	for _, item := range items {
		wrapped, err := crypto.DecodeBase64URL(item.WrappedKey)
		if err != nil {
			return nil, fmt.Errorf("%w: drive key version %d: %v", ErrDamaged, item.KeyVersion, err)
		}
		if keys[item.KeyVersion], err = token.OpenDriveKey(driveID, item.KeyVersion, wrapped); err != nil {
			return nil, fmt.Errorf("opening drive key version %d with the token's unlock part: %w", item.KeyVersion, err)
		}
	}
	return keys, nil
}

// refreshKeys asks the server for the token's keys again, for a drive whose key changed while the app was open.
func (e *Engine) refreshKeys(ctx context.Context) error {
	material, err := e.client.KeyMaterial(ctx)
	if err != nil {
		return fmt.Errorf("fetching key material: %w", err)
	}
	keys, err := openDriveKeys(e.token, material, e.drive.ID)
	if err != nil {
		return err
	}
	return e.keys.add(keys)
}

// prepareKeys makes sure the engine asked for the key versions of a list of items before they are opened, once for
// the whole list. A version the token still lacks afterwards is an error of the items that need it.
func (e *Engine) prepareKeys(ctx context.Context, versions ...int) error {
	if complete, err := e.keys.holdsAll(versions); err != nil || complete {
		return err
	}
	return e.refreshKeys(ctx)
}

// requireNewest makes sure new content can be wrapped with the version the server names.
func (e *Engine) requireNewest(ctx context.Context, version int) error {
	if newest, err := e.keys.newestVersion(); err != nil || newest >= version {
		return err
	}
	if err := e.refreshKeys(ctx); err != nil {
		return err
	}
	newest, err := e.keys.newestVersion()
	if err == nil && newest < version {
		err = ErrNewKeyNeeded
	}
	return err
}

// withNewestKey runs write with the newest key. When the server says the drive's key changed in the meantime, it
// fetches the keys again and repeats write with the new one, so nothing already sent is lost.
func (e *Engine) withNewestKey(ctx context.Context, write func(driveKey []byte, keyVersion int) error) error {
	for {
		key, version, err := e.keys.current()
		if err != nil {
			return err
		}
		err = write(key, version)
		clear(key)
		if !api.HasCode(err, keyVersionChanged) {
			return err
		}
		if refreshErr := e.refreshKeys(ctx); refreshErr != nil {
			return refreshErr
		}
		newest, closedErr := e.keys.newestVersion()
		if closedErr != nil {
			return closedErr
		}
		if newest <= version {
			return fmt.Errorf("%w: %w", ErrNewKeyNeeded, err)
		}
	}
}
