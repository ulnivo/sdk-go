package ulnivo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

const (
	maxChunkSizeBytes = 1 << 30
	maxChunkTries     = 3
)

// Progress reports a transfer in plaintext bytes and chunks.
type Progress struct {
	BytesDone   int64
	BytesTotal  int64
	ChunksDone  int
	ChunksTotal int
}

// DownloadOptions are all optional.
type DownloadOptions struct {
	// Progress is called after each chunk; calls never overlap.
	Progress func(Progress)
	// SkipChunk says a chunk is already in dst (resume); it is neither fetched nor counted as new work.
	SkipChunk func(index int) bool
	// ChunkDone is called after a chunk has been written to dst; calls never overlap.
	ChunkDone func(index int)
	// ChunkProgress is optional. It is called while chunks are arriving, with how much of each has come in.
	// Calls never overlap, even with several chunks in flight.
	ChunkProgress func(ChunkProgress)
}

// downloadPlan is a checked manifest with the keys to open it.
type downloadPlan struct {
	manifest api.Manifest
	file     File
	cipher   *crypto.ChunkCipher
}

// plaintextLen is the plaintext size of chunk index.
func (p *downloadPlan) plaintextLen(index int) int64 {
	if index < p.manifest.ChunkCount-1 {
		return p.manifest.ChunkSizeBytes
	}
	return p.file.Size - int64(p.manifest.ChunkCount-1)*p.manifest.ChunkSizeBytes
}

// planDownload fetches the manifest, opens the keys and checks the sizes (WIRE-FORMAT section 6).
func (e *Engine) planDownload(ctx context.Context, fileID string) (*downloadPlan, error) {
	m, err := e.client.Manifest(ctx, e.driveID, fileID)
	if err != nil {
		return nil, err
	}
	fileKey, meta, err := e.openFile(fileID, m.WrappedDataKey, m.EncryptedMetadata, m.KeyVersion)
	if err != nil {
		return nil, err
	}
	if err := checkManifest(m, meta); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDamaged, err)
	}
	prefix, err := crypto.DecodeBase64URL(m.NoncePrefix)
	if err != nil {
		return nil, fmt.Errorf("%w: nonce prefix: %v", ErrDamaged, err)
	}
	cc, err := crypto.NewChunkCipher(fileKey, prefix, fileID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDamaged, err)
	}
	file := File{ID: fileID, Name: meta.Name, ContentType: meta.ContentType, Size: meta.PlaintextSize, ChunkCount: meta.ChunkCount}
	return &downloadPlan{manifest: m, file: file, cipher: cc}, nil
}

// checkManifest applies the reader checks of WIRE-FORMAT section 6 that need no decryption.
func checkManifest(m api.Manifest, meta crypto.FileMetadata) error {
	chunkSize := m.ChunkSizeBytes
	if chunkSize <= 0 || chunkSize > maxChunkSizeBytes {
		return fmt.Errorf("chunk size %d is not usable", chunkSize)
	}
	wantCount := (meta.PlaintextSize + chunkSize - 1) / chunkSize
	if meta.ChunkCount != wantCount || int64(m.ChunkCount) != wantCount || int64(len(m.Chunks)) != wantCount {
		return fmt.Errorf("chunk count disagrees: metadata %d, manifest %d (%d listed), size needs %d", meta.ChunkCount, m.ChunkCount, len(m.Chunks), wantCount)
	}
	if want := meta.PlaintextSize + int64(crypto.SealedOverhead)*wantCount; m.CipherSizeBytes != want {
		return fmt.Errorf("stored size %d, expected %d", m.CipherSizeBytes, want)
	}
	for i, c := range m.Chunks {
		last := i == len(m.Chunks)-1
		want := chunkSize + crypto.SealedOverhead
		if last {
			want = meta.PlaintextSize - int64(i)*chunkSize + crypto.SealedOverhead
		}
		if c.Index != i || c.SealedSizeBytes != want {
			return fmt.Errorf("chunk %d: index %d, size %d, expected %d", i, c.Index, c.SealedSizeBytes, want)
		}
	}
	return nil
}

// Download downloads and decrypts a file into dst, several chunks at a time, and returns its properties.
// When dst has a Truncate method (an *os.File), it is sized first.
func (e *Engine) Download(ctx context.Context, fileID string, dst io.WriterAt, opts DownloadOptions) (File, error) {
	plan, err := e.planDownload(ctx, fileID)
	if err != nil {
		return File{}, err
	}
	return plan.file, e.runDownload(ctx, plan, dst, opts)
}

func (e *Engine) runDownload(ctx context.Context, plan *downloadPlan, dst io.WriterAt, opts DownloadOptions) error {
	limits, err := e.Limits(ctx)
	if err != nil {
		return err
	}
	if err := limits.checkAvailable(); err != nil {
		return err
	}
	if t, ok := dst.(interface{ Truncate(int64) error }); ok {
		if err := t.Truncate(plan.file.Size); err != nil {
			return fmt.Errorf("sizing the destination: %w", err)
		}
	}
	e.throttle.begin(e.parallelism(limits))

	progress := &progressTracker{total: Progress{BytesTotal: plan.file.Size, ChunksTotal: plan.manifest.ChunkCount}, report: opts.Progress}
	live := newLiveReporter(opts.ChunkProgress)
	var pending []int
	for i := 0; i < plan.manifest.ChunkCount; i++ {
		if opts.SkipChunk != nil && opts.SkipChunk(i) {
			live.finished(i, plan.plaintextLen(i))
			progress.add(plan.plaintextLen(i), nil)
			continue
		}
		pending = append(pending, i)
	}
	return e.fetchChunks(ctx, plan, dst, pending, progress, opts.ChunkDone, live)
}

// parallelism is the most chunks in flight: the configured cap within the server's limits.
func (e *Engine) parallelism(l Limits) int {
	n := e.maxParallel
	if l.MaxChunksInFlight > 0 {
		n = min(n, l.MaxChunksInFlight)
	}
	if l.MaxChunksInFlightPerFile > 0 {
		n = min(n, l.MaxChunksInFlightPerFile)
	}
	return max(n, 1)
}

// uploadParallelism is the most chunks sent at once: the configured cap within the server's upload limits.
// A server that states no upload limits is an older one, so the upload stays at one chunk at a time.
func (e *Engine) uploadParallelism(l Limits) int {
	if l.MaxChunkUploadsInFlight <= 0 && l.MaxChunkUploadsInFlightPerFile <= 0 {
		return 1
	}
	n := e.maxParallel
	if l.MaxChunkUploadsInFlight > 0 {
		n = min(n, l.MaxChunkUploadsInFlight)
	}
	if l.MaxChunkUploadsInFlightPerFile > 0 {
		n = min(n, l.MaxChunkUploadsInFlightPerFile)
	}
	return max(n, 1)
}

// fetchChunks downloads the chunks in ascending order with a fixed number of workers, each with one buffer.
func (e *Engine) fetchChunks(ctx context.Context, plan *downloadPlan, dst io.WriterAt, indexes []int, progress *progressTracker, done func(int), live *liveReporter) error {
	workers := min(e.throttle.ceilingValue(), len(indexes))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	queue := make(chan int)
	go func() {
		defer close(queue)
		for _, i := range indexes {
			select {
			case queue <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	bufSize := plan.manifest.ChunkSizeBytes + crypto.SealedOverhead
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, bufSize)
			for index := range queue {
				if err := e.fetchChunk(ctx, plan, dst, index, buf, live); err != nil {
					cancel(err)
					return
				}
				live.finished(index, plan.plaintextLen(index)) // before the total moves, so a listener never counts the chunk twice
				progress.add(plan.plaintextLen(index), func() {
					if done != nil {
						done(index)
					}
				})
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}

// fetchChunk downloads, verifies, decrypts and writes one chunk; a damaged copy is fetched again.
func (e *Engine) fetchChunk(ctx context.Context, plan *downloadPlan, dst io.WriterAt, index int, buf []byte, live *liveReporter) error {
	info := plan.manifest.Chunks[index]
	size := int(info.SealedSizeBytes)
	var damage error
	for try := 0; try < maxChunkTries; try++ {
		if err := e.throttle.acquire(ctx); err != nil {
			return err
		}
		err := e.client.GetChunkProgress(ctx, e.driveID, plan.file.ID, index, buf, size, live.forChunk(index, int64(size), plan.plaintextLen(index)))
		e.throttle.release(err == nil)
		if err != nil {
			return fmt.Errorf("chunk %d: %w", index, err)
		}
		if info.SHA256 != nil {
			if sum := sha256.Sum256(buf[:size]); hex.EncodeToString(sum[:]) != *info.SHA256 {
				damage = fmt.Errorf("%w: chunk %d differs from the manifest hash", ErrDamaged, index)
				continue
			}
		}
		plain, err := plan.cipher.Open(buf[:0], uint32(index), buf[:size])
		if err != nil || int64(len(plain)) != plan.plaintextLen(index) {
			damage = fmt.Errorf("%w: chunk %d does not open", ErrDamaged, index)
			continue
		}
		if _, err := dst.WriteAt(plain, int64(index)*plan.manifest.ChunkSizeBytes); err != nil {
			return fmt.Errorf("writing chunk %d: %w", index, err)
		}
		return nil
	}
	return damage
}

// progressTracker serializes progress and chunk-done callbacks.
type progressTracker struct {
	mu     sync.Mutex
	total  Progress
	done   Progress
	report func(Progress)
}

func (p *progressTracker) add(bytes int64, after func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done.BytesDone += bytes
	p.done.ChunksDone++
	if after != nil {
		after()
	}
	if p.report != nil {
		p.report(Progress{BytesDone: p.done.BytesDone, BytesTotal: p.total.BytesTotal, ChunksDone: p.done.ChunksDone, ChunksTotal: p.total.ChunksTotal})
	}
}
