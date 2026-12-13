package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ErrChunkSize is returned when the server's chunk does not have the size the manifest promised.
var ErrChunkSize = errors.New("ulnivo: server sent a chunk of another size than the manifest")

// GetChunk downloads the sealed chunk into dst[:size]. After a broken connection it asks only for the bytes
// still missing (Range) and starts over if the server answers the whole chunk.
func (c *Client) GetChunk(ctx context.Context, drive, fileID string, index int, dst []byte, size int) error {
	return c.GetChunkProgress(ctx, drive, fileID, index, dst, size, nil)
}

// GetChunkProgress is GetChunk that also calls onGot with the bytes of the chunk received so far (across
// attempts, since a broken connection continues with a Range request). onGot may be nil.
func (c *Client) GetChunkProgress(ctx context.Context, drive, fileID string, index int, dst []byte, size int, onGot func(got int64)) error {
	if size < 0 || len(dst) < size {
		return fmt.Errorf("ulnivo: buffer of %d bytes cannot hold a chunk of %d", len(dst), size)
	}
	path := drivePath(drive, "files", fileID, "chunks", strconv.Itoa(index))
	got, etag := 0, ""
	return c.retry.Do(ctx, RetryAdvice, func(int) error {
		req, err := c.newRequest(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return err
		}
		if got > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", got, size-1))
			if etag != "" {
				req.Header.Set("If-Range", etag)
			}
		}
		resp, err := c.send(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := acceptChunkStart(resp, &got, size); err != nil {
			return err
		}
		if got == 0 {
			etag = resp.Header.Get("ETag")
		}
		n, err := readFullProgress(resp.Body, dst[got:size], func(read int) {
			if onGot != nil {
				onGot(int64(got + read))
			}
		})
		got += n
		if err != nil {
			return &transportError{err}
		}
		return nil
	})
}

// acceptChunkStart checks a 200 or 206 answer against the bytes already received.
func acceptChunkStart(resp *http.Response, got *int, size int) error {
	switch resp.StatusCode {
	case http.StatusOK:
		*got = 0
	case http.StatusPartialContent:
		start, err := contentRangeStart(resp.Header.Get("Content-Range"))
		if err != nil || start != *got {
			return fmt.Errorf("ulnivo: unexpected Content-Range %q for a resume at %d", resp.Header.Get("Content-Range"), *got)
		}
	default:
		return fmt.Errorf("ulnivo: unexpected status %d for a chunk", resp.StatusCode)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != int64(size-*got) {
		return ErrChunkSize
	}
	return nil
}

func contentRangeStart(header string) (int, error) {
	rest, ok := strings.CutPrefix(header, "bytes ")
	if !ok {
		return 0, errors.New("not a byte range")
	}
	first, _, _ := strings.Cut(rest, "-")
	return strconv.Atoi(first)
}

// readStep is how many bytes are read at a time, so progress can be told while a chunk arrives.
const readStep = 32 << 10

// readFullProgress is io.ReadFull that calls after(readSoFar) after each read.
func readFullProgress(r io.Reader, dst []byte, after func(read int)) (int, error) {
	read := 0
	for read < len(dst) {
		end := min(read+readStep, len(dst))
		n, err := io.ReadFull(r, dst[read:end])
		read += n
		if n > 0 {
			after(read)
		}
		if err != nil {
			return read, err
		}
	}
	return read, nil
}
