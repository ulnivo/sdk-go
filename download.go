package ulnivo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	if err := e.keys.checkOpen(); err != nil {
		return nil, err
	}
	m, err := e.client.Manifest(ctx, e.driveID, fileID)
	if err != nil {
		return nil, err
	}
	if err := e.prepareKeys(ctx, m.KeyVersion); err != nil {
		return nil, err
	}
	fileKey, meta, err := e.openFile(fileID, m.WrappedDataKey, m.EncryptedMetadata, m.KeyVersion)
	if err != nil {
		return nil, err
	}
	return newDownloadPlan(m, fileKey, meta)
}

// newDownloadPlan checks that the manifest and the sealed metadata agree and prepares the cipher.
func newDownloadPlan(m api.Manifest, fileKey []byte, meta crypto.FileMetadata) (*downloadPlan, error) {
	if err := checkManifest(m, meta); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDamaged, err)
	}
	prefix, err := crypto.DecodeBase64URL(m.NoncePrefix)
	if err != nil {
		return nil, fmt.Errorf("%w: nonce prefix: %v", ErrDamaged, err)
	}
	cc, err := crypto.NewChunkCipher(fileKey, prefix, m.FileID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDamaged, err)
	}
	file := File{ID: m.FileID, Name: meta.Name, ContentType: meta.ContentType, Size: meta.PlaintextSize, ChunkCount: meta.ChunkCount}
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
	run, err := startRun(plan, dst, opts)
	if err != nil {
		return err
	}
	e.throttle.begin(e.parallelism(limits))
	return e.fetchChunks(ctx, run)
}

// downloadRun is one download of a plan: where it goes, what is left to fetch and who is told about it.
type downloadRun struct {
	plan     *downloadPlan
	dst      io.WriterAt
	pending  []int
	progress *progressTracker
	done     func(int)
	live     *liveReporter
}

// startRun sizes the destination and counts the chunks that are already there.
func startRun(plan *downloadPlan, dst io.WriterAt, opts DownloadOptions) (*downloadRun, error) {
	if t, ok := dst.(interface{ Truncate(int64) error }); ok {
		if err := t.Truncate(plan.file.Size); err != nil {
			return nil, fmt.Errorf("sizing the destination: %w", err)
		}
	}
	run := &downloadRun{
		plan: plan, dst: dst, done: opts.ChunkDone, live: newLiveReporter(opts.ChunkProgress),
		progress: &progressTracker{total: Progress{BytesTotal: plan.file.Size, ChunksTotal: plan.manifest.ChunkCount}, report: opts.Progress},
	}
	for index := 0; index < plan.manifest.ChunkCount; index++ {
		if opts.SkipChunk != nil && opts.SkipChunk(index) {
			run.live.finished(index, plan.plaintextLen(index))
			run.progress.add(plan.plaintextLen(index), nil)
			continue
		}
		run.pending = append(run.pending, index)
	}
	return run, nil
}

// store opens a sealed chunk in place and writes it. The error is ErrDamaged when the chunk is not the right one.
func (r *downloadRun) store(index int, sealed []byte) error {
	if want := r.plan.manifest.Chunks[index].SHA256; want != nil {
		if sum := sha256.Sum256(sealed); hex.EncodeToString(sum[:]) != *want {
			return fmt.Errorf("%w: chunk %d differs from the manifest hash", ErrDamaged, index)
		}
	}
	plain, err := r.plan.cipher.Open(sealed[:0], uint32(index), sealed)
	if err != nil || int64(len(plain)) != r.plan.plaintextLen(index) {
		return fmt.Errorf("%w: chunk %d does not open", ErrDamaged, index)
	}
	if _, err := r.dst.WriteAt(plain, int64(index)*r.plan.manifest.ChunkSizeBytes); err != nil {
		return fmt.Errorf("writing chunk %d: %w", index, err)
	}
	return nil
}

// finished counts a chunk that has been written.
func (r *downloadRun) finished(index int) {
	size := r.plan.plaintextLen(index)
	r.live.finished(index, size) // before the total moves, so a listener never counts the chunk twice
	r.progress.add(size, func() {
		if r.done != nil {
			r.done(index)
		}
	})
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
func (e *Engine) fetchChunks(ctx context.Context, run *downloadRun) error {
	workers := min(e.throttle.ceilingValue(), len(run.pending))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	queue := make(chan int)
	go func() {
		defer close(queue)
		for _, i := range run.pending {
			select {
			case queue <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	bufSize := run.plan.manifest.ChunkSizeBytes + crypto.SealedOverhead
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, bufSize)
			for index := range queue {
				if err := e.fetchChunk(ctx, run, index, buf); err != nil {
					cancel(err)
					return
				}
				run.finished(index)
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}

// fetchChunk downloads, verifies, decrypts and writes one chunk; a damaged copy is fetched again.
func (e *Engine) fetchChunk(ctx context.Context, run *downloadRun, index int, buf []byte) error {
	size := int(run.plan.manifest.Chunks[index].SealedSizeBytes)
	return retryDamaged(func() error {
		if err := e.keys.checkOpen(); err != nil {
			return err
		}
		if err := e.throttle.acquire(ctx); err != nil {
			return err
		}
		err := e.client.GetChunkProgress(ctx, e.driveID, run.plan.file.ID, index, buf, size, run.live.forChunk(index, int64(size), run.plan.plaintextLen(index)))
		e.throttle.release(err == nil)
		if err != nil {
			return fmt.Errorf("chunk %d: %w", index, err)
		}
		return run.store(index, buf[:size])
	})
}

// retryDamaged runs fetch again while what it got is damaged, a few times.
func retryDamaged(fetch func() error) error {
	var err error
	for try := 0; try < maxChunkTries; try++ {
		if err = fetch(); !errors.Is(err, ErrDamaged) {
			return err
		}
	}
	return err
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
