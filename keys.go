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

// driveKeys are the versions of one drive's key that the token carries. It is safe for concurrent use.
type driveKeys struct {
	mu     sync.RWMutex
	keys   map[int][]byte
	newest int
}

func (d *driveKeys) get(version int) ([]byte, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	key, ok := d.keys[version]
	return key, ok
}

func (d *driveKeys) current() (key []byte, version int) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.keys[d.newest], d.newest
}

// add keeps the versions not held yet. A version never changes, and a transfer may be using the one that is held.
func (d *driveKeys) add(versions map[int][]byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for version, key := range versions {
		if _, held := d.keys[version]; held {
			clear(key)
			continue
		}
		d.keys[version] = key
		d.newest = max(d.newest, version)
	}
}

func (d *driveKeys) wipe() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, key := range d.keys {
		clear(key)
	}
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
	e.keys.add(keys)
	return nil
}

// prepareKeys makes sure the engine asked for the key versions of a list of items before they are opened, once for
// the whole list. A version the token still lacks afterwards is an error of the items that need it.
func (e *Engine) prepareKeys(ctx context.Context, versions ...int) error {
	for _, version := range versions {
		if _, held := e.keys.get(version); !held {
			return e.refreshKeys(ctx)
		}
	}
	return nil
}

// requireNewest makes sure new content can be wrapped with the version the server names.
func (e *Engine) requireNewest(ctx context.Context, version int) error {
	if _, newest := e.keys.current(); newest >= version {
		return nil
	}
	if err := e.refreshKeys(ctx); err != nil {
		return err
	}
	if _, newest := e.keys.current(); newest < version {
		return ErrNewKeyNeeded
	}
	return nil
}

// driveKey is the key that wraps the file and folder keys of the given key version.
func (e *Engine) driveKey(version int) ([]byte, error) {
	key, held := e.keys.get(version)
	if !held {
		return nil, fmt.Errorf("%w (key version %d)", ErrNewKeyNeeded, version)
	}
	return key, nil
}

// withNewestKey runs write with the newest key. When the server says the drive's key changed in the meantime, it
// fetches the keys again and repeats write with the new one, so nothing already sent is lost.
func (e *Engine) withNewestKey(ctx context.Context, write func(driveKey []byte, keyVersion int) error) error {
	for {
		key, version := e.keys.current()
		err := write(key, version)
		if !api.HasCode(err, keyVersionChanged) {
			return err
		}
		if refreshErr := e.refreshKeys(ctx); refreshErr != nil {
			return refreshErr
		}
		if _, newest := e.keys.current(); newest <= version {
			return fmt.Errorf("%w: %w", ErrNewKeyNeeded, err)
		}
	}
}
