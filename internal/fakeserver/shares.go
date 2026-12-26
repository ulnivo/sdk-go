package fakeserver

import (
	"bytes"
	"net/http"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

// AddShare makes a share link for a stored file and returns its token and the text of its key.
func (s *Server) AddShare(fileID string) (token, key string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[fileID]
	if f == nil {
		s.t.Fatalf("fakeserver: no file %q", fileID)
	}
	wrapped, err := crypto.DecodeBase64URL(f.meta.WrappedDataKey)
	must(s.t, err)
	fileKey, err := crypto.UnwrapKey(s.DriveKey(f.meta.KeyVersion), wrapped, crypto.PurposeFileKey, fileID)
	must(s.t, err)
	token = crypto.EncodeBase64URL(mustRandom(s.t, crypto.KeySize))
	s.shares[token] = fileID
	return token, crypto.EncodeBase64URL(fileKey)
}

// RemoveShares makes every share link stop working.
func (s *Server) RemoveShares() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.shares)
}

func (s *Server) sharedFile(w http.ResponseWriter, r *http.Request) *storedFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.files[s.shares[r.PathValue("token")]]; f != nil {
		return f
	}
	writeError(w, http.StatusNotFound, "not_found", "no such share", 0)
	return nil
}

func (s *Server) handlePublicShare(w http.ResponseWriter, r *http.Request) {
	f := s.sharedFile(w, r)
	if f == nil {
		return
	}
	described := api.PublicShare{
		FileID: f.id, EncryptedMetadata: f.meta.EncryptedMetadata, NoncePrefix: f.meta.NoncePrefix,
		CipherSizeBytes: cipherSize(f), ChunkSizeBytes: int64(s.ChunkSize), ExpiresAt: s.ShareExpiresAt,
	}
	if s.ChangeShare != nil {
		s.ChangeShare(&described)
	}
	writeJSON(w, http.StatusOK, described)
}

func (s *Server) handleShareContent(w http.ResponseWriter, r *http.Request) {
	f := s.sharedFile(w, r)
	if f == nil {
		return
	}
	w.Header().Set("ETag", `"`+f.id+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(bytes.Join(f.chunks, nil)))
}
