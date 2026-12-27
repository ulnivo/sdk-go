package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
)

// StartUpload calls POST /drives/{drive}/uploads; folderID empty means the top level.
func (c *Client) StartUpload(ctx context.Context, drive, folderID string) (StartedUpload, error) {
	body := struct {
		FolderID *string `json:"folderId"`
	}{}
	if folderID != "" {
		body.FolderID = &folderID
	}
	var out StartedUpload
	err := c.doJSON(ctx, http.MethodPost, drivePath(drive, "uploads"), nil, body, &out, false)
	return out, err
}

// UploadStatus calls GET /drives/{drive}/uploads/{fileId}.
func (c *Client) UploadStatus(ctx context.Context, drive, fileID string) (UploadStatus, error) {
	var out UploadStatus
	err := c.doJSON(ctx, http.MethodGet, drivePath(drive, "uploads", fileID), nil, nil, &out, true)
	return out, err
}

// PutChunk stores one sealed chunk. The same bytes are sent again after a failure.
func (c *Client) PutChunk(ctx context.Context, drive, fileID string, index int, sealed []byte) error {
	return c.PutChunkWatched(ctx, drive, fileID, index, sealed, ChunkWatch{})
}

// ChunkWatch follows a chunk while it is sent. Both functions are optional.
type ChunkWatch struct {
	// Start runs before every attempt and may wait until the chunk may go out; its error ends the attempt. The sent
	// function it returns is called when the last byte is handed to the connection, and again when the attempt ends.
	Start func(ctx context.Context) (sent func(), err error)
	// OnSent gets the bytes handed to the connection so far in the current attempt. It starts again from 0 when the
	// chunk is sent again.
	OnSent func(sent int64)
}

// PutChunkWatched is PutChunk with a watch on every attempt.
func (c *Client) PutChunkWatched(ctx context.Context, drive, fileID string, index int, sealed []byte, watch ChunkWatch) error {
	path := drivePath(drive, "uploads", fileID, "chunks", strconv.Itoa(index))
	return c.retry.Do(ctx, RetryAdvice, func(int) error {
		allSent := func() {}
		if watch.Start != nil {
			sent, err := watch.Start(ctx)
			if err != nil {
				return err
			}
			defer sent()
			allSent = sent
		}
		req, err := c.newRequest(ctx, http.MethodPut, path, nil, bytes.NewReader(sealed))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		// A counting body keeps the exact length, so the request is not sent as chunked.
		req.Body = io.NopCloser(&countingReader{r: bytes.NewReader(sealed), on: func(n int64) {
			if watch.OnSent != nil {
				watch.OnSent(n)
			}
			if n == int64(len(sealed)) {
				allSent()
			}
		}})
		req.ContentLength = int64(len(sealed))
		resp, err := c.send(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	})
}

// CompleteUpload calls POST /drives/{drive}/uploads/{fileId}/complete.
func (c *Client) CompleteUpload(ctx context.Context, drive, fileID string, body CompleteUpload) (UploadedFile, error) {
	var out UploadedFile
	err := c.doJSON(ctx, http.MethodPost, drivePath(drive, "uploads", fileID, "complete"), nil, body, &out, false)
	return out, err
}

// countingReader tells how many bytes were read so far.
type countingReader struct {
	r  io.Reader
	n  int64
	on func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		c.on(c.n)
	}
	return n, err
}
