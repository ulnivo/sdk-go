package ulnivo

import (
	"context"
	"fmt"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

// File is a stored file with its decrypted properties.
type File struct {
	ID          string
	Name        string
	ContentType string
	// Size is the plaintext size in bytes.
	Size       int64
	ChunkCount int64
	// FolderID is empty at the top level.
	FolderID  string
	CreatedAt time.Time
	// Err is set when the sealed metadata did not open; the other decrypted fields are then empty.
	Err error
}

// ListOptions selects files. An empty FolderID lists files anywhere, "root" the top level.
type ListOptions struct {
	FolderID string
}

// ListFiles lists the files of the token's own drive, all pages.
func (e *Engine) ListFiles(ctx context.Context, opts ListOptions) ([]File, error) {
	if err := e.keys.checkOpen(); err != nil {
		return nil, err
	}
	var files []File
	params := api.ListFilesParams{FolderID: opts.FolderID}
	for {
		page, err := e.client.ListFiles(ctx, e.driveID, params)
		if err != nil {
			return nil, err
		}
		versions := make([]int, len(page.Items))
		for position, item := range page.Items {
			versions[position] = item.KeyVersion
		}
		if err := e.prepareKeys(ctx, versions...); err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			files = append(files, e.describe(item))
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return files, nil
		}
		params.Cursor = *page.NextCursor
	}
}

func (e *Engine) describe(item api.FileSummary) File {
	f := File{ID: item.ID, CreatedAt: item.CreatedAt}
	if item.FolderID != nil {
		f.FolderID = *item.FolderID
	}
	_, meta, err := e.openFile(item.ID, item.WrappedDataKey, item.EncryptedMetadata, item.KeyVersion)
	if err != nil {
		f.Err = err
		return f
	}
	f.Name, f.ContentType, f.Size, f.ChunkCount = meta.Name, meta.ContentType, meta.PlaintextSize, meta.ChunkCount
	return f
}

// openFile opens a file's key and metadata from the texts the server stores.
func (e *Engine) openFile(fileID, wrappedKey, sealedMetadata string, keyVersion int) (fileKey []byte, meta crypto.FileMetadata, err error) {
	wrapped, err := crypto.DecodeBase64URL(wrappedKey)
	if err != nil {
		return nil, meta, fmt.Errorf("%w: wrapped key: %v", ErrDamaged, err)
	}
	driveKey, err := e.keys.get(keyVersion)
	if err != nil {
		return nil, meta, err
	}
	defer clear(driveKey)
	if fileKey, err = crypto.UnwrapKey(driveKey, wrapped, crypto.PurposeFileKey, fileID); err != nil {
		return nil, meta, fmt.Errorf("%w: file key: %v", ErrDamaged, err)
	}
	sealed, err := crypto.DecodeBase64URL(sealedMetadata)
	if err != nil {
		return nil, meta, fmt.Errorf("%w: metadata: %v", ErrDamaged, err)
	}
	if meta, err = crypto.OpenFileMetadata(fileKey, sealed, fileID); err != nil {
		return nil, meta, fmt.Errorf("%w: metadata: %v", ErrDamaged, err)
	}
	return fileKey, meta, nil
}
