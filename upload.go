package ulnivo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

// maxBusyRounds is how often one chunk goes again after the server stayed busy through all client retries.
const maxBusyRounds = 8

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
	// ChunkProgress is optional. It is called while a chunk is being sent, with how much of it has gone out.
	// Calls never overlap.
	ChunkProgress func(ChunkProgress)
}

// Upload encrypts size bytes of src chunk by chunk and uploads them, several chunks at a time within the server's limits.
// A failed chunk is sent again with the same sealed bytes. The file appears only when the upload completes.
func (e *Engine) Upload(ctx context.Context, src io.ReaderAt, size int64, opts UploadOptions) (File, error) {
	if opts.Name == "" || size < 0 {
		return File{}, errors.New("ulnivo: upload needs a name and a non-negative size")
	}
	if err := e.keys.checkOpen(); err != nil {
		return File{}, err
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
	e.throttle.begin(e.uploadParallelism(limits))
	started, err := e.client.StartUpload(ctx, e.driveID, opts.FolderID)
	if err != nil {
		return File{}, err
	}
	// The server names the key the finished file must be wrapped with. A token that lacks it stops here, before any
	// content is sent, and not after the last chunk.
	if err := e.requireNewest(ctx, started.KeyVersion); err != nil {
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
	if err := e.uploadChunks(ctx, started.FileID, src, size, chunkSize, cc, opts.Progress, newLiveReporter(opts.ChunkProgress)); err != nil {
		return File{}, err
	}
	file := File{ID: started.FileID, Name: opts.Name, ContentType: opts.ContentType, Size: size, ChunkCount: int64(chunkCount), FolderID: opts.FolderID}
	return file, e.completeUpload(ctx, file, fileKey, prefix)
}

// uploadChunks seals and sends the chunks with several workers, each with its own buffer. The throttle keeps the
// number of chunks in flight within the server's limits, lets some go out while others wait for their answer, and backs
// off on busy answers.
func (e *Engine) uploadChunks(ctx context.Context, fileID string, src io.ReaderAt, size, chunkSize int64, cc *crypto.ChunkCipher, report func(Progress), live *liveReporter) error {
	chunkCount := int((size + chunkSize - 1) / chunkSize)
	progress := &progressTracker{total: Progress{BytesTotal: size, ChunksTotal: chunkCount}, report: report}
	workers := min(e.throttle.ceilingValue(), chunkCount)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	queue := make(chan int)
	go func() {
		defer close(queue)
		for index := 0; index < chunkCount; index++ {
			select {
			case queue <- index:
			case <-ctx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, chunkSize+crypto.SealedOverhead)
			for index := range queue {
				n, err := e.sendChunk(ctx, fileID, src, size, chunkSize, cc, index, buf, live)
				if err != nil {
					cancel(err)
					return
				}
				live.finished(index, n) // before the total moves, so a listener never counts the chunk twice
				progress.add(n, nil)
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}

// sendChunk reads, seals and sends one chunk, and returns its plain size.
func (e *Engine) sendChunk(ctx context.Context, fileID string, src io.ReaderAt, size, chunkSize int64, cc *crypto.ChunkCipher, index int, buf []byte, live *liveReporter) (int64, error) {
	offset := int64(index) * chunkSize
	n := min(chunkSize, size-offset)
	if read, err := src.ReadAt(buf[:n], offset); int64(read) < n {
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, fmt.Errorf("reading chunk %d of the source: %w", index, err)
	}
	sealed := cc.Seal(buf[:0], uint32(index), buf[:n])
	// A busy answer that survived the client's own retries means the gate is tighter than the limits said. The
	// throttle has already backed off, so the chunk goes again with fewer neighbours instead of failing the upload.
	for round := 0; ; round++ {
		if err := e.keys.checkOpen(); err != nil {
			return 0, err // the finished file could not be locked any more
		}
		if err := e.throttle.acquire(ctx); err != nil {
			return 0, err
		}
		err := e.putChunk(ctx, fileID, index, sealed, live.forChunk(index, int64(len(sealed)), n))
		e.throttle.release(err == nil)
		if err == nil {
			break
		}
		if !api.IsBusy(err) || round >= maxBusyRounds || ctx.Err() != nil {
			return 0, fmt.Errorf("chunk %d: %w", index, err)
		}
	}
	return n, nil
}

// putChunk stores a sealed chunk; a 409 after a lost answer counts as stored when the server lists the index.
func (e *Engine) putChunk(ctx context.Context, fileID string, index int, sealed []byte, onSent func(int64)) error {
	err := e.client.PutChunkWatched(ctx, e.driveID, fileID, index, sealed, api.ChunkWatch{Start: e.startSending, OnSent: onSent})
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

// startSending waits for the chunk's turn to go out. The wait can be long, so it looks again whether the Engine is open.
func (e *Engine) startSending(ctx context.Context) (sent func(), err error) {
	if sent, err = e.throttle.startSending(ctx); err != nil {
		return nil, err
	}
	if err = e.keys.checkOpen(); err != nil {
		sent()
		return nil, err
	}
	return sent, nil
}

func (e *Engine) completeUpload(ctx context.Context, file File, fileKey, prefix []byte) error {
	meta, err := crypto.SealFileMetadata(fileKey, file.ID, crypto.FileMetadata{
		Name: file.Name, ContentType: file.ContentType, PlaintextSize: file.Size, ChunkCount: file.ChunkCount,
	})
	if err != nil {
		return err
	}
	return e.withNewestKey(ctx, func(driveKey []byte, keyVersion int) error {
		wrapped, err := crypto.WrapKey(driveKey, fileKey, crypto.PurposeFileKey, file.ID)
		if err != nil {
			return err
		}
		_, err = e.client.CompleteUpload(ctx, e.driveID, file.ID, api.CompleteUpload{
			ChunkCount: int(file.ChunkCount), EncryptedMetadata: crypto.EncodeBase64URL(meta),
			WrappedDataKey: crypto.EncodeBase64URL(wrapped), NoncePrefix: crypto.EncodeBase64URL(prefix), KeyVersion: keyVersion,
		})
		return err
	})
}
