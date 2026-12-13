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

// OrganizationKeys calls GET /organizations/{id}/key.
func (c *Client) OrganizationKeys(ctx context.Context, organizationID string) (OrganizationKeys, error) {
	var out OrganizationKeys
	err := c.doJSON(ctx, http.MethodGet, "/organizations/"+url.PathEscape(organizationID)+"/key", nil, nil, &out, true)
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

// ListFolders calls GET /drives/{drive}/folders.
func (c *Client) ListFolders(ctx context.Context, drive string, p ListFoldersParams) (FolderList, error) {
	query := url.Values{}
	if p.ParentID != "" {
		query.Set("parentId", p.ParentID)
	}
	if p.NameHash != "" {
		query.Set("nameHash", p.NameHash)
	}
	var out FolderList
	err := c.doJSON(ctx, http.MethodGet, drivePath(drive, "folders"), query, nil, &out, true)
	return out, err
}

// CreateFolder calls POST /drives/{drive}/folders. A busy answer is retried; other failures are not.
func (c *Client) CreateFolder(ctx context.Context, drive string, body CreateFolder) (FolderSummary, error) {
	var out FolderSummary
	err := c.doJSON(ctx, http.MethodPost, drivePath(drive, "folders"), nil, body, &out, false)
	return out, err
}
