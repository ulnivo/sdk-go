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
	path := drivePath(drive, "uploads", fileID, "chunks", strconv.Itoa(index))
	return c.retry.Do(ctx, RetryAdvice, func(int) error {
		req, err := c.newRequest(ctx, http.MethodPut, path, nil, bytes.NewReader(sealed))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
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
