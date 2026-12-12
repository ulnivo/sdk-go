package ulnivo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	chunksPerCheckpoint = 8
)

// FolderDownloadOptions are all optional.
type FolderDownloadOptions struct {
	// Progress is called after each chunk; a resumed download starts with the finished chunks counted.
	Progress func(Progress)
}

// sidecar is the resume record next to the part file. It holds no key.
type sidecar struct {
	Version      int    `json:"version"`
	FileID       string `json:"fileId"`
	ManifestHash string `json:"manifestHash"`
	KeyVersion   int    `json:"keyVersion"`
	ChunkSize    int64  `json:"chunkSize"`
	Done         []int  `json:"done"`
}

// DownloadToFolder downloads a file into dir under a safe version of its stored name and returns the path.
// Until it finishes, the data is in "<name>.ulnivo-part" with a ".json" record, so rerunning the same
// download after a failure or restart continues with the chunks not yet finished. An existing file is never
// overwritten: the new one gets a number.
func (e *Engine) DownloadToFolder(ctx context.Context, fileID, dir string, opts FolderDownloadOptions) (string, File, error) {
	plan, err := e.planDownload(ctx, fileID)
	if err != nil {
		return "", File{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", File{}, err
	}
	name := SafeFileName(plan.file.Name, plan.file.ID)
	partPath := filepath.Join(dir, name+partSuffix)
	state := sidecar{Version: 1, FileID: fileID, ManifestHash: manifestHash(plan.manifest), KeyVersion: plan.manifest.KeyVersion, ChunkSize: plan.manifest.ChunkSizeBytes}

	part, resumed, err := openPart(partPath, state, plan.file.Size)
	if err != nil {
		return "", File{}, err
	}
	state.Done = resumed
	cp := &checkpoint{part: part, path: partPath + sidecarSuffix, state: state, done: map[int]bool{}}
	for _, i := range resumed {
		cp.done[i] = true
	}

	runErr := e.runDownload(ctx, plan, part, DownloadOptions{Progress: opts.Progress, SkipChunk: cp.has, ChunkDone: cp.finished})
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
	_ = os.Remove(partPath + sidecarSuffix)
	return final, plan.file, nil
}

// openPart opens the part file; it keeps finished chunks only when the sidecar matches this exact download.
func openPart(path string, want sidecar, size int64) (*os.File, []int, error) {
	var done []int
	if info, err := os.Stat(path); err == nil && info.Size() == size {
		if old, err := readSidecar(path + sidecarSuffix); err == nil && old.sameDownload(want) {
			done = old.Done
		}
	}
	flags := os.O_RDWR | os.O_CREATE
	if done == nil {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644)
	return f, done, err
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

// checkpoint records finished chunks and saves the sidecar after every few chunks.
type checkpoint struct {
	mu      sync.Mutex
	part    *os.File
	path    string
	state   sidecar
	done    map[int]bool
	pending int
}

func (c *checkpoint) has(index int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done[index]
}

func (c *checkpoint) finished(index int) {
	c.mu.Lock()
	c.done[index] = true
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
	c.state.Done = c.state.Done[:0]
	for i := range c.done {
		c.state.Done = append(c.state.Done, i)
	}
	slices.Sort(c.state.Done)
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
