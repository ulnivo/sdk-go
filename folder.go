package ulnivo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/ulnivo/sdk-go/internal/api"
)

const (
	partSuffix          = ".ulnivo-part"
	sidecarSuffix       = ".json"
	sidecarVersion      = 2
	chunksPerCheckpoint = 8
)

// FolderDownloadOptions are all optional.
type FolderDownloadOptions struct {
	// Progress is called after each chunk; a resumed download starts with the finished chunks counted.
	Progress func(Progress)
	// ChunkProgress is optional. It is called while chunks are arriving, with how much of each has come in.
	ChunkProgress func(ChunkProgress)
}

// sidecar is the resume record next to the part file. It holds no key. Each finished chunk is listed with the
// SHA-256 of its plaintext as written, so a resume can tell whether the part file still holds what was written.
type sidecar struct {
	Version      int         `json:"version"`
	FileID       string      `json:"fileId"`
	ManifestHash string      `json:"manifestHash"`
	KeyVersion   int         `json:"keyVersion"`
	ChunkSize    int64       `json:"chunkSize"`
	Done         []doneChunk `json:"done"`
}

type doneChunk struct {
	Index  int    `json:"index"`
	SHA256 string `json:"sha256"`
}

// PartialDownload describes an unfinished DownloadToFolder that a rerun would continue.
type PartialDownload struct {
	// Path is the part file.
	Path        string
	ChunksDone  int
	ChunksTotal int
	BytesDone   int64
	BytesTotal  int64
}

// partPaths returns the part file and its record for file in dir, as DownloadToFolder names them.
func partPaths(file File, dir string) (part, record string) {
	part = filepath.Join(dir, SafeFileName(file.Name, file.ID)+partSuffix)
	return part, part + sidecarSuffix
}

// FindPartialDownload says whether dir holds an unfinished download of file that DownloadToFolder would continue,
// and how far it got. It reads only local files, so it also works offline. The check is the cheap one (the record
// belongs to this file and the part file has the right size); the server's current manifest and the part file's
// contents are checked when the download runs, and a download that no longer matches starts over.
func FindPartialDownload(file File, dir string) (PartialDownload, bool) {
	partPath, recordPath := partPaths(file, dir)
	info, err := os.Stat(partPath)
	if err != nil || info.Size() != file.Size {
		return PartialDownload{}, false
	}
	record, err := readSidecar(recordPath)
	if err != nil || record.Version != sidecarVersion || record.FileID != file.ID || record.ChunkSize <= 0 {
		return PartialDownload{}, false
	}
	partial := PartialDownload{Path: partPath, BytesTotal: file.Size, ChunksTotal: int((file.Size + record.ChunkSize - 1) / record.ChunkSize)}
	seen := map[int]bool{}
	for _, c := range record.Done {
		if c.Index < 0 || c.Index >= partial.ChunksTotal || seen[c.Index] {
			continue
		}
		seen[c.Index] = true
		partial.ChunksDone++
		partial.BytesDone += chunkLen(c.Index, record.ChunkSize, file.Size)
	}
	return partial, true
}

// DiscardPartialDownload deletes the part file and record of an unfinished download of file in dir. Nothing to
// delete is not an error.
func DiscardPartialDownload(file File, dir string) error {
	partPath, recordPath := partPaths(file, dir)
	var errs []error
	for _, p := range []string{partPath, recordPath, recordPath + ".tmp"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// chunkLen is the plaintext size of chunk index in a file of size bytes cut in chunkSize pieces.
func chunkLen(index int, chunkSize, size int64) int64 {
	return min(chunkSize, size-int64(index)*chunkSize)
}

// DownloadToFolder downloads a file into dir under a safe version of its stored name and returns the path.
// Until it finishes, the data is in "<name>.ulnivo-part" with a ".json" record, so rerunning the same
// download after a failure, cancel or restart continues with the chunks not yet finished. Before continuing, the
// chunks the record calls finished are read back and checked; any that no longer match are fetched again, and a
// record or part file that does not fit the file on the server means a fresh start, never an error. An existing
// file is never overwritten: the new one gets a number. FindPartialDownload and DiscardPartialDownload manage
// what an unfinished download leaves behind.
func (e *Engine) DownloadToFolder(ctx context.Context, fileID, dir string, opts FolderDownloadOptions) (string, File, error) {
	plan, err := e.planDownload(ctx, fileID)
	if err != nil {
		return "", File{}, err
	}
	return plan.toFolder(dir, opts, func(dst io.WriterAt, options DownloadOptions) error { return e.runDownload(ctx, plan, dst, options) })
}

// toFolder keeps the part file, the record and the final name of a download into dir; run does the transfer.
func (plan *downloadPlan) toFolder(dir string, opts FolderDownloadOptions, run func(dst io.WriterAt, options DownloadOptions) error) (string, File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", File{}, err
	}
	name := SafeFileName(plan.file.Name, plan.file.ID)
	partPath, recordPath := partPaths(plan.file, dir)
	state := sidecar{Version: sidecarVersion, FileID: plan.file.ID, ManifestHash: manifestHash(plan.manifest), KeyVersion: plan.manifest.KeyVersion, ChunkSize: plan.manifest.ChunkSizeBytes}

	part, resumed, err := openPart(partPath, state, plan.file.Size)
	if err != nil {
		return "", File{}, err
	}
	cp := &checkpoint{part: part, path: recordPath, state: state, done: resumed, written: map[int]string{}}

	runErr := run(cp, DownloadOptions{Progress: opts.Progress, SkipChunk: cp.has, ChunkDone: cp.finished, ChunkProgress: opts.ChunkProgress})
	if flushErr := cp.flush(); runErr == nil {
		runErr = flushErr
	}
	if closeErr := part.Close(); runErr == nil {
		runErr = closeErr
	}
	if runErr != nil {
		return "", plan.file, runErr
	}
	final, err := reserveName(dir, name)
	if err != nil {
		return "", plan.file, err
	}
	if err := os.Rename(partPath, final); err != nil {
		return "", plan.file, err
	}
	_ = os.Remove(recordPath)
	return final, plan.file, nil
}

// openPart opens the part file; it keeps finished chunks only when the record matches this exact download and the
// part file still holds them. The result is never nil: it maps each kept chunk to its plaintext hash.
func openPart(path string, want sidecar, size int64) (*os.File, map[int]string, error) {
	var recorded []doneChunk
	if info, err := os.Stat(path); err == nil && info.Size() == size {
		if old, err := readSidecar(path + sidecarSuffix); err == nil && old.sameDownload(want) {
			recorded = old.Done
		}
	}
	flags := os.O_RDWR | os.O_CREATE
	if len(recorded) == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return f, verifyDone(f, recorded, want.ChunkSize, size), nil
}

// verifyDone reads each recorded chunk back from the part file and keeps those that still have the recorded hash.
func verifyDone(part io.ReaderAt, recorded []doneChunk, chunkSize, size int64) map[int]string {
	kept := map[int]string{}
	for _, c := range recorded {
		if c.Index < 0 || int64(c.Index)*chunkSize >= size {
			continue
		}
		n := chunkLen(c.Index, chunkSize, size)
		h := sha256.New()
		if copied, err := io.Copy(h, io.NewSectionReader(part, int64(c.Index)*chunkSize, n)); err != nil || copied != n {
			continue
		}
		if hex.EncodeToString(h.Sum(nil)) == c.SHA256 {
			kept[c.Index] = c.SHA256
		}
	}
	return kept
}

func readSidecar(path string) (sidecar, error) {
	var s sidecar
	raw, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(raw, &s)
}

func (s sidecar) sameDownload(o sidecar) bool {
	return s.Version == o.Version && s.FileID == o.FileID && s.ManifestHash == o.ManifestHash && s.KeyVersion == o.KeyVersion && s.ChunkSize == o.ChunkSize
}

// manifestHash identifies the stored file: any change of chunk sizes, hashes, nonce prefix or key makes it differ.
func manifestHash(m api.Manifest) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%d|%d|", m.FileID, m.NoncePrefix, m.WrappedDataKey, m.ChunkSizeBytes, m.KeyVersion)
	for _, c := range m.Chunks {
		hash := ""
		if c.SHA256 != nil {
			hash = *c.SHA256
		}
		fmt.Fprintf(h, "%d:%d:%s;", c.Index, c.SealedSizeBytes, hash)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// checkpoint is the destination of a folder download: it writes to the part file, hashes every chunk it writes,
// records finished chunks and saves the sidecar after every few of them.
type checkpoint struct {
	mu      sync.Mutex
	part    *os.File
	path    string
	state   sidecar
	done    map[int]string // finished chunk -> plaintext hash
	written map[int]string // written but not yet reported finished
	pending int
}

// WriteAt writes a whole chunk and remembers its hash.
func (c *checkpoint) WriteAt(p []byte, off int64) (int, error) {
	n, err := c.part.WriteAt(p, off)
	if err == nil {
		sum := sha256.Sum256(p)
		c.mu.Lock()
		c.written[int(off/c.state.ChunkSize)] = hex.EncodeToString(sum[:])
		c.mu.Unlock()
	}
	return n, err
}

func (c *checkpoint) Truncate(size int64) error { return c.part.Truncate(size) }

func (c *checkpoint) has(index int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.done[index]
	return ok
}

func (c *checkpoint) finished(index int) {
	c.mu.Lock()
	c.done[index] = c.written[index]
	delete(c.written, index)
	c.pending++
	due := c.pending >= chunksPerCheckpoint
	c.mu.Unlock()
	if due {
		_ = c.flush()
	}
}

// flush syncs the part file, then replaces the sidecar atomically.
func (c *checkpoint) flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = 0
	c.state.Done = make([]doneChunk, 0, len(c.done))
	for i, sum := range c.done {
		c.state.Done = append(c.state.Done, doneChunk{Index: i, SHA256: sum})
	}
	slices.SortFunc(c.state.Done, func(a, b doneChunk) int { return a.Index - b.Index })
	if err := c.part.Sync(); err != nil {
		return err
	}
	raw, err := json.Marshal(c.state)
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
