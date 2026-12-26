package api

import "time"

// Limits is the answer of GET /limits.
type Limits struct {
	APIState                        string `json:"apiState"`
	MaxChunksInFlight               int    `json:"maxChunksInFlight"`
	MaxChunksInFlightPerFile        int    `json:"maxChunksInFlightPerFile"`
	MaxChunkUploadsInFlight         int    `json:"maxChunkUploadsInFlight"`
	MaxChunkUploadsInFlightPerFile  int    `json:"maxChunkUploadsInFlightPerFile"`
	BytesPerSecond                  *int64 `json:"bytesPerSecond"`
	RemainingDownloadBytesToday     *int64 `json:"remainingDownloadBytesToday"`
	RemainingDownloadBytesThisMonth *int64 `json:"remainingDownloadBytesThisMonth"`
	RemainingUploadBytesToday       *int64 `json:"remainingUploadBytesToday"`
	MaxFileSizeBytes                int64  `json:"maxFileSizeBytes"`
	ChunkSizeBytes                  int64  `json:"chunkSizeBytes"`
	RetryAfterSeconds               *int64 `json:"retryAfterSeconds"`
}

// KeyMaterial is the answer of GET /api-token/key-material.
type KeyMaterial struct {
	TokenID string   `json:"tokenId"`
	UserID  string   `json:"userId"`
	Kind    string   `json:"kind"`
	Scopes  []string `json:"scopes"`
	// Drives is nil when the server does not send it (a server older than the drive names).
	Drives    *[]Drive  `json:"drives"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Drive is a drive the token can work in, as the key material names it.
type Drive struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	// Keys are the versions of the drive's key this token carries; none means a server older than this SDK.
	Keys []DriveKey `json:"keys"`
}

// DriveKey is one version of a drive's key, wrapped by the key that comes from the token's unlock part.
type DriveKey struct {
	KeyVersion int    `json:"keyVersion"`
	WrappedKey string `json:"wrappedKey"`
}

// PublicShare is the answer of GET /public/shares/{token}: a shared file as the server knows it.
type PublicShare struct {
	FileID            string     `json:"fileId"`
	EncryptedMetadata string     `json:"encryptedMetadata"`
	NoncePrefix       string     `json:"noncePrefix"`
	CipherSizeBytes   int64      `json:"cipherSizeBytes"`
	ChunkSizeBytes    int64      `json:"chunkSizeBytes"`
	ExpiresAt         *time.Time `json:"expiresAt"`
}

// FileSummary is one entry of a file list.
type FileSummary struct {
	ID                string    `json:"id"`
	OwnerID           string    `json:"ownerId"`
	FolderID          *string   `json:"folderId"`
	TagIDs            []string  `json:"tagIds"`
	CreatedBy         string    `json:"createdBy"`
	EncryptedMetadata string    `json:"encryptedMetadata"`
	WrappedDataKey    string    `json:"wrappedDataKey"`
	NoncePrefix       string    `json:"noncePrefix"`
	KeyVersion        int       `json:"keyVersion"`
	CipherSizeBytes   int64     `json:"cipherSizeBytes"`
	ChunkSizeBytes    int64     `json:"chunkSizeBytes"`
	CreatedAt         time.Time `json:"createdAt"`
}

// FileList is one page of files.
type FileList struct {
	Items      []FileSummary `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

// ListFilesParams selects files; zero fields are left out.
type ListFilesParams struct {
	FolderID string
	Cursor   string
	Limit    int
}

// ManifestChunk describes one stored chunk; SHA256 is empty when the server does not know it.
type ManifestChunk struct {
	Index           int     `json:"index"`
	SealedSizeBytes int64   `json:"sealedSizeBytes"`
	SHA256          *string `json:"sha256"`
}

// Manifest is the answer of GET .../files/{fileId}/manifest.
type Manifest struct {
	FileID               string          `json:"fileId"`
	ChunkSizeBytes       int64           `json:"chunkSizeBytes"`
	SealedChunkSizeBytes int64           `json:"sealedChunkSizeBytes"`
	CipherSizeBytes      int64           `json:"cipherSizeBytes"`
	ChunkCount           int             `json:"chunkCount"`
	KeyVersion           int             `json:"keyVersion"`
	NoncePrefix          string          `json:"noncePrefix"`
	WrappedDataKey       string          `json:"wrappedDataKey"`
	EncryptedMetadata    string          `json:"encryptedMetadata"`
	Chunks               []ManifestChunk `json:"chunks"`
}

// StartedUpload is the answer of POST .../uploads.
type StartedUpload struct {
	FileID           string `json:"fileId"`
	ChunkSizeBytes   int64  `json:"chunkSizeBytes"`
	MaxFileSizeBytes int64  `json:"maxFileSizeBytes"`
	// KeyVersion is the version of the drive's key the finished file must be wrapped with.
	KeyVersion int `json:"keyVersion"`
}

// UploadStatus is the answer of GET .../uploads/{fileId}.
type UploadStatus struct {
	FileID             string `json:"fileId"`
	ChunkSizeBytes     int64  `json:"chunkSizeBytes"`
	MaxFileSizeBytes   int64  `json:"maxFileSizeBytes"`
	StoredChunkIndexes []int  `json:"storedChunkIndexes"`
}

// CompleteUpload is the body of POST .../uploads/{fileId}/complete.
type CompleteUpload struct {
	ChunkCount        int    `json:"chunkCount"`
	EncryptedMetadata string `json:"encryptedMetadata"`
	WrappedDataKey    string `json:"wrappedDataKey"`
	NoncePrefix       string `json:"noncePrefix"`
	KeyVersion        int    `json:"keyVersion"`
}

// UploadedFile is the answer of POST .../uploads/{fileId}/complete.
type UploadedFile struct {
	ID              string  `json:"id"`
	OwnerID         string  `json:"ownerId"`
	FolderID        *string `json:"folderId"`
	CreatedBy       string  `json:"createdBy"`
	CipherSizeBytes int64   `json:"cipherSizeBytes"`
	ChunkSizeBytes  int64   `json:"chunkSizeBytes"`
	KeyVersion      int     `json:"keyVersion"`
}

// FolderSummary is one folder as the server stores it.
type FolderSummary struct {
	ID                string    `json:"id"`
	ParentID          *string   `json:"parentId"`
	Depth             int       `json:"depth"`
	WrappedKey        string    `json:"wrappedKey"`
	EncryptedMetadata string    `json:"encryptedMetadata"`
	KeyVersion        int       `json:"keyVersion"`
	CreatedBy         string    `json:"createdBy"`
	CreatedAt         time.Time `json:"createdAt"`
}

// FolderList is the answer of GET .../folders.
type FolderList struct {
	Items []FolderSummary `json:"items"`
}

// ListFoldersParams selects folders; zero fields are left out. ParentID may be "root".
type ListFoldersParams struct {
	ParentID string
	NameHash string
}

// CreateFolder is the body of POST .../folders; ParentID nil means the top level.
type CreateFolder struct {
	ID                string  `json:"id"`
	ParentID          *string `json:"parentId"`
	WrappedKey        string  `json:"wrappedKey"`
	EncryptedMetadata string  `json:"encryptedMetadata"`
	NameHash          string  `json:"nameHash"`
	KeyVersion        int     `json:"keyVersion"`
}
