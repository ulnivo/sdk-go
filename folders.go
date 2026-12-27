package ulnivo

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

var (
	// ErrFolderNotFound means no folder with that name is in that place.
	ErrFolderNotFound = errors.New("ulnivo: folder not found")
	// ErrFolderExists means a folder with that name (ignoring capitals and accent form) is already there.
	ErrFolderExists = errors.New("ulnivo: a folder with that name already exists")
	// ErrMissingScope means the token lacks a scope the call needs; the message names it.
	ErrMissingScope = errors.New("ulnivo: the token lacks a needed scope")
	// ErrPersonalDriveOnly means the token may only make folders in its own personal drive.
	ErrPersonalDriveOnly = errors.New("ulnivo: a token can make folders in a personal drive only")
	// ErrInvalidFolderName means a folder name is empty or not valid text.
	ErrInvalidFolderName = crypto.ErrInvalidFolderName
)

const (
	// RootFolder is the parent id that means the top level of the drive.
	RootFolder = "root"
)

// Folder is a folder of the drive. Name is empty when the sealed name did not open (see Err), and mostly also from
// FindFolder, which reads names only when it has to.
type Folder struct {
	ID string
	// ParentID is empty at the top level.
	ParentID  string
	Name      string
	CreatedAt time.Time
	// Err is set when the sealed name did not open.
	Err error
}

// ListFoldersOptions selects folders. An empty ParentID lists every folder, RootFolder the top level.
type ListFoldersOptions struct {
	ParentID string
}

// ListFolders lists folders with their decrypted names. It needs the read scope.
func (e *Engine) ListFolders(ctx context.Context, opts ListFoldersOptions) ([]Folder, error) {
	if err := e.keys.checkOpen(); err != nil {
		return nil, err
	}
	list, err := e.client.ListFolders(ctx, e.driveID, api.ListFoldersParams{ParentID: opts.ParentID})
	if err != nil {
		return nil, scopeError(err, "read", "list folders")
	}
	versions := make([]int, len(list.Items))
	for position, item := range list.Items {
		versions[position] = item.KeyVersion
	}
	if err := e.prepareKeys(ctx, versions...); err != nil {
		return nil, err
	}
	folders := make([]Folder, 0, len(list.Items))
	for _, item := range list.Items {
		folders = append(folders, e.describeFolder(item))
	}
	return folders, nil
}

func (e *Engine) describeFolder(item api.FolderSummary) Folder {
	f := folderOf(item)
	key, err := e.openFolderKey(item)
	if err == nil {
		f.Name, err = openFolderName(key, item)
	}
	if err != nil {
		f.Err = err
	}
	return f
}

func folderOf(item api.FolderSummary) Folder {
	f := Folder{ID: item.ID, CreatedAt: item.CreatedAt}
	if item.ParentID != nil {
		f.ParentID = *item.ParentID
	}
	return f
}

func (e *Engine) openFolderKey(item api.FolderSummary) ([]byte, error) {
	wrapped, err := crypto.DecodeBase64URL(item.WrappedKey)
	if err != nil {
		return nil, fmt.Errorf("%w: folder key: %v", ErrDamaged, err)
	}
	driveKey, err := e.keys.get(item.KeyVersion)
	if err != nil {
		return nil, err
	}
	defer clear(driveKey)
	key, err := crypto.UnwrapKey(driveKey, wrapped, crypto.PurposeFolderKey, item.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: folder key: %v", ErrDamaged, err)
	}
	return key, nil
}

func openFolderName(key []byte, item api.FolderSummary) (string, error) {
	sealed, err := crypto.DecodeBase64URL(item.EncryptedMetadata)
	if err != nil {
		return "", fmt.Errorf("%w: folder name: %v", ErrDamaged, err)
	}
	name, err := crypto.OpenFolderName(key, sealed, item.ID)
	if err != nil {
		return "", fmt.Errorf("%w: folder name: %v", ErrDamaged, err)
	}
	return name, nil
}

// nameHash is the base64url name hash of a folder name under a drive key.
func nameHash(driveKey []byte, name string) (string, error) {
	indexKey, err := crypto.FolderNameIndexKey(driveKey)
	if err != nil {
		return "", err
	}
	hash, err := crypto.FolderNameHash(indexKey, name)
	if err != nil {
		return "", err
	}
	return crypto.EncodeBase64URL(hash), nil
}

// FindFolder looks a folder up by its parent (empty or RootFolder for the top level) and name. Capitals and accent
// form do not matter. It needs the read scope. The name hash is asked for first, so normally no folder names are
// downloaded. The hash depends on the drive's key, and after a key change a folder keeps its old hash until a browser
// has moved it, so a miss is checked again against the names in that place. The returned Folder may have no Name.
func (e *Engine) FindFolder(ctx context.Context, parentID, name string) (Folder, error) {
	driveKey, _, err := e.keys.current()
	if err != nil {
		return Folder{}, err
	}
	defer clear(driveKey)
	hash, err := nameHash(driveKey, name)
	if err != nil {
		return Folder{}, err
	}
	if parentID == "" {
		parentID = RootFolder
	}
	list, err := e.client.ListFolders(ctx, e.driveID, api.ListFoldersParams{ParentID: parentID, NameHash: hash})
	if err != nil {
		return Folder{}, scopeError(err, "read", "look up folders")
	}
	if len(list.Items) > 0 {
		return folderOf(list.Items[0]), nil
	}
	return e.findFolderByName(ctx, parentID, name)
}

// findFolderByName compares the decrypted names of the folders in parentID.
func (e *Engine) findFolderByName(ctx context.Context, parentID, name string) (Folder, error) {
	wanted, err := crypto.NormalizeFolderName(name)
	if err != nil {
		return Folder{}, err
	}
	folders, err := e.ListFolders(ctx, ListFoldersOptions{ParentID: parentID})
	if err != nil {
		return Folder{}, err
	}
	for _, folder := range folders {
		if normalized, err := crypto.NormalizeFolderName(folder.Name); folder.Err == nil && err == nil && bytes.Equal(normalized, wanted) {
			return folder, nil
		}
	}
	return Folder{}, fmt.Errorf("%w: %q", ErrFolderNotFound, name)
}

// CreateFolder makes a folder inside parentID (empty or RootFolder for the top level). It needs the folder
// scope. When the name is taken it returns ErrFolderExists.
func (e *Engine) CreateFolder(ctx context.Context, parentID, name string) (Folder, error) {
	id, err := newID()
	if err != nil {
		return Folder{}, err
	}
	folderKey, err := crypto.RandomBytes(crypto.KeySize)
	if err != nil {
		return Folder{}, err
	}
	defer clear(folderKey)
	sealedName, err := crypto.SealFolderName(folderKey, id, name)
	if err != nil {
		return Folder{}, err
	}
	body := api.CreateFolder{ID: id, EncryptedMetadata: crypto.EncodeBase64URL(sealedName)}
	if parentID != "" && parentID != RootFolder {
		body.ParentID = &parentID
	}
	var created api.FolderSummary
	err = e.withNewestKey(ctx, func(driveKey []byte, keyVersion int) error {
		if body.NameHash, err = nameHash(driveKey, name); err != nil {
			return err
		}
		wrapped, err := crypto.WrapKey(driveKey, folderKey, crypto.PurposeFolderKey, id)
		if err != nil {
			return err
		}
		body.WrappedKey, body.KeyVersion = crypto.EncodeBase64URL(wrapped), keyVersion
		created, err = e.client.CreateFolder(ctx, e.driveID, body)
		return err
	})
	if err != nil {
		if api.HasCode(err, "folder_exists") {
			return Folder{}, fmt.Errorf("%w: %q: %w", ErrFolderExists, name, err)
		}
		return Folder{}, scopeError(err, "folder", "create folders")
	}
	f := folderOf(created)
	f.Name = name
	return f, nil
}

// FolderPathOptions control ResolveFolder.
type FolderPathOptions struct {
	// Create makes the folders that are missing; it needs the folder scope as well as read.
	Create bool
}

// FolderPath is a folder found or made by ResolveFolder.
type FolderPath struct {
	ID string
	// Created lists the names of the folders that were made, in order.
	Created []string
}

// ResolveFolder walks names from the top level (for example "releases", "desktop") and returns the last
// folder. Without Create a missing folder gives ErrFolderNotFound. With Create, a folder made by someone
// else in the meantime (ErrFolderExists) is looked up again and used. An empty names list is the top level.
func (e *Engine) ResolveFolder(ctx context.Context, names []string, opts FolderPathOptions) (FolderPath, error) {
	var result FolderPath
	parent := RootFolder
	for _, name := range names {
		f, err := e.FindFolder(ctx, parent, name)
		if errors.Is(err, ErrFolderNotFound) && opts.Create {
			f, err = e.CreateFolder(ctx, parent, name)
			if errors.Is(err, ErrFolderExists) {
				f, err = e.FindFolder(ctx, parent, name)
			} else if err == nil {
				result.Created = append(result.Created, name)
			}
		}
		if err != nil {
			return result, err
		}
		parent = f.ID
	}
	if len(names) > 0 {
		result.ID = parent
	}
	return result, nil
}

// scopeError names the missing scope when the server refused the call for that reason.
func scopeError(err error, scope, action string) error {
	switch {
	case api.HasCode(err, "insufficient_scope"):
		return fmt.Errorf("%w: the %q scope is needed to %s: %w", ErrMissingScope, scope, action, err)
	case api.HasCode(err, "personal_drive_only"):
		return fmt.Errorf("%w: %w", ErrPersonalDriveOnly, err)
	}
	return err
}

// newID makes a random version 4 UUID, the form the server expects for folder ids.
func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := fmt.Sprintf("%x", b)
	return strings.Join([]string{h[:8], h[8:12], h[12:16], h[16:20], h[20:]}, "-"), nil
}
