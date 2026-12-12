package ulnivo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

const defaultContentType = "application/octet-stream"

// ErrTooLarge means the file is bigger than the server accepts.
var ErrTooLarge = errors.New("ulnivo: file is larger than the server allows")

// UploadOptions describe the file to upload.
type UploadOptions struct {
	// Name is the file name stored (sealed) with the file; it is required.
	Name string
	// ContentType defaults to application/octet-stream.
	ContentType string
	// FolderID is empty for the top level.
	FolderID string
	// Progress is called after each chunk.
	Progress func(Progress)
}

// Upload encrypts size bytes of src chunk by chunk and uploads them, one chunk at a time as the server allows.
// A failed chunk is sent again with the same sealed bytes. The file appears only when the upload completes.
func (e *Engine) Upload(ctx context.Context, src io.ReaderAt, size int64, opts UploadOptions) (File, error) {
	if opts.Name == "" || size < 0 {
		return File{}, errors.New("ulnivo: upload needs a name and a non-negative size")
	}
	if opts.ContentType == "" {
		opts.ContentType = defaultContentType
	}
	limits, err := e.Limits(ctx)
	if err != nil {
		return File{}, err
	}
	if err := limits.checkAvailable(); err != nil {
		return File{}, err
	}
	if limits.MaxFileSizeBytes > 0 && size > limits.MaxFileSizeBytes {
		return File{}, fmt.Errorf("%w: %d bytes, the limit is %d", ErrTooLarge, size, limits.MaxFileSizeBytes)
	}
	started, err := e.client.StartUpload(ctx, e.driveID, opts.FolderID)
	if err != nil {
		return File{}, err
	}
	chunkSize := started.ChunkSizeBytes
	if chunkSize <= 0 || chunkSize > maxChunkSizeBytes {
		return File{}, fmt.Errorf("server chose an unusable chunk size %d", chunkSize)
	}
	fileKey, err := crypto.RandomBytes(crypto.KeySize)
	if err != nil {
		return File{}, err
	}
	defer clear(fileKey)
	prefix, err := crypto.RandomBytes(crypto.NoncePrefixSize)
	if err != nil {
		return File{}, err
	}
	cc, err := crypto.NewChunkCipher(fileKey, prefix, started.FileID)
	if err != nil {
		return File{}, err
	}

	chunkCount := int((size + chunkSize - 1) / chunkSize)
	if err := e.uploadChunks(ctx, started.FileID, src, size, chunkSize, cc, opts.Progress); err != nil {
		return File{}, err
	}
	file := File{ID: started.FileID, Name: opts.Name, ContentType: opts.ContentType, Size: size, ChunkCount: int64(chunkCount), FolderID: opts.FolderID}
	return file, e.completeUpload(ctx, file, fileKey, prefix)
}

func (e *Engine) uploadChunks(ctx context.Context, fileID string, src io.ReaderAt, size, chunkSize int64, cc *crypto.ChunkCipher, report func(Progress)) error {
	chunkCount := int((size + chunkSize - 1) / chunkSize)
	buf := make([]byte, chunkSize+crypto.SealedOverhead)
	progress := &progressTracker{total: Progress{BytesTotal: size, ChunksTotal: chunkCount}, report: report}
	for index := 0; index < chunkCount; index++ {
		offset := int64(index) * chunkSize
		n := min(chunkSize, size-offset)
		if read, err := src.ReadAt(buf[:n], offset); int64(read) < n {
			if err == nil || err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("reading chunk %d of the source: %w", index, err)
		}
		sealed := cc.Seal(buf[:0], uint32(index), buf[:n])
		if err := e.putChunk(ctx, fileID, index, sealed); err != nil {
			return fmt.Errorf("chunk %d: %w", index, err)
		}
		progress.add(n, nil)
	}
	return nil
}

// putChunk stores a sealed chunk; a 409 after a lost answer counts as stored when the server lists the index.
func (e *Engine) putChunk(ctx context.Context, fileID string, index int, sealed []byte) error {
	err := e.client.PutChunk(ctx, e.driveID, fileID, index, sealed)
	if !api.HasCode(err, "already_exists") {
		return err
	}
	status, statusErr := e.client.UploadStatus(ctx, e.driveID, fileID)
	if statusErr != nil {
		return statusErr
	}
	if !slices.Contains(status.StoredChunkIndexes, index) {
		return err
	}
	return nil
}

func (e *Engine) completeUpload(ctx context.Context, file File, fileKey, prefix []byte) error {
	meta, err := crypto.SealFileMetadata(fileKey, file.ID, crypto.FileMetadata{
		Name: file.Name, ContentType: file.ContentType, PlaintextSize: file.Size, ChunkCount: file.ChunkCount,
	})
	if err != nil {
		return err
	}
	wrapped, err := crypto.WrapKey(e.accountKey, fileKey, crypto.PurposeFileKey, file.ID)
	if err != nil {
		return err
	}
	_, err = e.client.CompleteUpload(ctx, e.driveID, file.ID, api.CompleteUpload{
		ChunkCount: int(file.ChunkCount), EncryptedMetadata: crypto.EncodeBase64URL(meta),
		WrappedDataKey: crypto.EncodeBase64URL(wrapped), NoncePrefix: crypto.EncodeBase64URL(prefix), KeyVersion: 1,
	})
	return err
}
