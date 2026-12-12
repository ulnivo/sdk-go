package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// Limits calls GET /limits.
func (c *Client) Limits(ctx context.Context) (Limits, error) {
	var out Limits
	err := c.doJSON(ctx, http.MethodGet, "/limits", nil, nil, &out, true)
	return out, err
}

// KeyMaterial calls GET /api-token/key-material.
func (c *Client) KeyMaterial(ctx context.Context) (KeyMaterial, error) {
	var out KeyMaterial
	err := c.doJSON(ctx, http.MethodGet, "/api-token/key-material", nil, nil, &out, true)
	return out, err
}

// ListFiles calls GET /drives/{drive}/files.
func (c *Client) ListFiles(ctx context.Context, drive string, p ListFilesParams) (FileList, error) {
	query := url.Values{}
	if p.FolderID != "" {
		query.Set("folderId", p.FolderID)
	}
	if p.Cursor != "" {
		query.Set("cursor", p.Cursor)
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	var out FileList
	err := c.doJSON(ctx, http.MethodGet, drivePath(drive, "files"), query, nil, &out, true)
	return out, err
}

// Manifest calls GET /drives/{drive}/files/{fileId}/manifest.
func (c *Client) Manifest(ctx context.Context, drive, fileID string) (Manifest, error) {
	var out Manifest
	err := c.doJSON(ctx, http.MethodGet, drivePath(drive, "files", fileID, "manifest"), nil, nil, &out, true)
	return out, err
}
