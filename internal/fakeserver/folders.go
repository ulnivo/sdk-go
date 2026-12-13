package fakeserver

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

type storedFolder struct {
	api.FolderSummary
	nameHash string
}

// Folders is how many folders the server holds.
func (s *Server) Folders() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.folders)
}

// requireScope answers 403 insufficient_scope and returns false when the token lacks scope.
func (s *Server) requireScope(w http.ResponseWriter, scope string) bool {
	if slices.Contains(s.Scopes, scope) {
		return true
	}
	writeError(w, http.StatusForbidden, "insufficient_scope", "this token does not have the "+scope+" scope", 0)
	return false
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	if !s.checkDrive(w, r) || !s.requireScope(w, "read") {
		return
	}
	query := r.URL.Query()
	if query.Has("nameHash") {
		if raw, err := crypto.DecodeBase64URL(query.Get("nameHash")); err != nil || len(raw) != crypto.FolderNameHashSize {
			writeError(w, http.StatusBadRequest, "invalid_input", "nameHash must be 32 bytes, base64url", 0)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := api.FolderList{Items: []api.FolderSummary{}}
	for _, f := range s.folders {
		if query.Has("parentId") && !parentMatches(f.ParentID, query.Get("parentId")) {
			continue
		}
		if query.Has("nameHash") && f.nameHash != query.Get("nameHash") {
			continue
		}
		list.Items = append(list.Items, f.FolderSummary)
	}
	writeJSON(w, http.StatusOK, list)
}

func parentMatches(parent *string, want string) bool {
	if want == "root" {
		return parent == nil
	}
	return parent != nil && *parent == want
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	if !s.checkDrive(w, r) || !s.requireScope(w, "folder") {
		return
	}
	var body api.CreateFolder
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" || body.WrappedKey == "" || body.EncryptedMetadata == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "incomplete folder", 0)
		return
	}
	if raw, err := crypto.DecodeBase64URL(body.NameHash); err != nil || len(raw) != crypto.FolderNameHashSize {
		writeError(w, http.StatusBadRequest, "invalid_input", "nameHash must be 32 bytes, base64url", 0)
		return
	}
	if s.BeforeCreateFolder != nil {
		s.BeforeCreateFolder()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	depth := 0
	if body.ParentID != nil {
		parent := s.folder(*body.ParentID)
		if parent == nil {
			writeError(w, http.StatusNotFound, "not_found", "no such parent folder", 0)
			return
		}
		depth = parent.Depth + 1
	}
	for _, f := range s.folders {
		if f.nameHash == body.NameHash && sameParent(f.ParentID, body.ParentID) {
			writeError(w, http.StatusConflict, "folder_exists", "a folder with this name already exists", 0)
			return
		}
	}
	if body.KeyVersion != s.KeyVersion {
		writeError(w, http.StatusBadRequest, "invalid_input", "the key version is not the one in use", 0)
		return
	}
	created := &storedFolder{nameHash: body.NameHash, FolderSummary: api.FolderSummary{
		ID: body.ID, ParentID: body.ParentID, Depth: depth, WrappedKey: body.WrappedKey,
		EncryptedMetadata: body.EncryptedMetadata, KeyVersion: body.KeyVersion, CreatedBy: s.UserID, CreatedAt: time.Now().UTC(),
	}}
	s.folders = append(s.folders, created)
	writeJSON(w, http.StatusCreated, created.FolderSummary)
}

func (s *Server) folder(id string) *storedFolder {
	for _, f := range s.folders {
		if f.ID == id {
			return f
		}
	}
	return nil
}

func sameParent(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
