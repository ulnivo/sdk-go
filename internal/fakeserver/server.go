// Package fakeserver is an in-memory Ulnivo server for tests: the sdk endpoints of spec/openapi.yaml,
// the limits a real server states, and faults that can be injected on demand.
package fakeserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

const apiPrefix = "/api/v1"

// Server is a running fake. Its fields set before the first request may be changed freely by tests.
type Server struct {
	URL        string
	TokenText  string
	TokenID    string
	UserID     string
	AccountKey []byte

	ChunkSize int
	Limits    api.Limits
	// ChangeManifest, when set, edits every manifest before it is sent.
	ChangeManifest func(*api.Manifest)
	// HoldReads, when positive, makes chunk reads wait until that many were in flight at once (at most 3 seconds),
	// so a test can see parallelism without depending on timing.
	HoldReads int
	// Scopes are the scopes of the token; the default is read, upload and folder.
	Scopes []string
	// BeforeCreateFolder, when set, runs before a folder is created, so a test can make a competing folder.
	BeforeCreateFolder func()

	t       testing.TB
	http    *httptest.Server
	bearer  string
	mu      sync.Mutex
	files   map[string]*storedFile
	uploads map[string]*pendingUpload
	folders []*storedFolder
	rules   []*rule
	log     []string

	nextID         atomic.Int64
	chunkReadsNow  atomic.Int32
	MaxReadsSeen   atomic.Int32
	chunkWritesNow atomic.Int32
	// DriveID is the only drive the server serves; it defaults to the user's own. UseOrganization changes it.
	DriveID string
	// OrgKeys are the organization keys by version when the drive is an organization drive; nil in the personal drive.
	OrgKeys map[int][]byte
	// OrgName is the name the server gives the organization drive.
	OrgName string
	// KeyVersion is the key version new files and folders must carry (1 in the personal drive).
	KeyVersion int
	// KeyFetches counts GET /organizations/{id}/key requests.
	KeyFetches atomic.Int32

	privateScalar []byte
	publicKey     []byte
	// TokenDriveIDs is what key-material says about the drives the token is limited to; empty means every drive.
	TokenDriveIDs []string
	// MaxWritesSeen is the most chunk uploads that were in flight together.
	MaxWritesSeen atomic.Int32
	// ChunkWriteLimit is the upload gate: more chunk uploads at once get a 429. It defaults to 2, like the real server.
	ChunkWriteLimit int32
	// HoldWrites, when positive, makes chunk uploads wait until that many were in flight at once (at most 3 seconds).
	HoldWrites int
}

type storedFile struct {
	id          string
	folderID    *string
	meta        api.CompleteUpload
	chunks      [][]byte
	chunkSHA256 []string
}

type pendingUpload struct {
	folderID *string
	chunks   map[int][]byte
}

// New starts a server for one account with a fresh API token and registers its cleanup.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{t: t, files: map[string]*storedFile{}, uploads: map[string]*pendingUpload{}, ChunkSize: 16 << 10, UserID: "user-1", ChunkWriteLimit: 2, Scopes: []string{"read", "upload", "folder"}}
	s.TokenID = "018f3b7e-0000-4000-8000-000000000001"
	s.AccountKey = mustRandom(t, crypto.KeySize)
	s.DriveID, s.KeyVersion, s.OrgName = s.UserID, 1, "Acme"
	var keyPairError error
	if s.privateScalar, s.publicKey, keyPairError = crypto.NewKeyPair(); keyPairError != nil {
		t.Fatal(keyPairError)
	}
	auth, unlock := mustRandom(t, crypto.KeySize), mustRandom(t, crypto.KeySize)
	s.bearer = "ulnivo_pat_" + crypto.EncodeBase64URL(auth)
	s.TokenText = s.bearer + "." + crypto.EncodeBase64URL(unlock)
	s.Limits = api.Limits{APIState: "ok", MaxChunksInFlight: 4, MaxChunksInFlightPerFile: 4, MaxChunkUploadsInFlight: 2, MaxChunkUploadsInFlightPerFile: 2, MaxFileSizeBytes: 2 << 30}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+apiPrefix+"/limits", s.handleLimits)
	mux.HandleFunc("GET "+apiPrefix+"/api-token/key-material", s.handleKeyMaterial(unlock))
	mux.HandleFunc("GET "+apiPrefix+"/organizations/{drive}/key", s.handleOrganizationKeys)
	mux.HandleFunc("GET "+apiPrefix+"/drives/{drive}/files", s.handleListFiles)
	mux.HandleFunc("GET "+apiPrefix+"/drives/{drive}/folders", s.handleListFolders)
	mux.HandleFunc("POST "+apiPrefix+"/drives/{drive}/folders", s.handleCreateFolder)
	mux.HandleFunc("GET "+apiPrefix+"/drives/{drive}/files/{file}/manifest", s.handleManifest)
	mux.HandleFunc("GET "+apiPrefix+"/drives/{drive}/files/{file}/chunks/{index}", s.handleGetChunk)
	mux.HandleFunc("POST "+apiPrefix+"/drives/{drive}/uploads", s.handleStartUpload)
	mux.HandleFunc("GET "+apiPrefix+"/drives/{drive}/uploads/{file}", s.handleUploadStatus)
	mux.HandleFunc("PUT "+apiPrefix+"/drives/{drive}/uploads/{file}/chunks/{index}", s.handlePutChunk)
	mux.HandleFunc("POST "+apiPrefix+"/drives/{drive}/uploads/{file}/complete", s.handleComplete)
	s.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serve(mux, w, r)
	}))
	s.URL = s.http.URL
	t.Cleanup(s.http.Close)
	return s
}

// UseOrganization makes the server an organization drive with the given id: organization keys for versions 1 to
// versions are made, new files use the newest, and the token names the organization (the real server gives an
// organization key to such a token only).
func (s *Server) UseOrganization(id string, versions int) {
	s.DriveID, s.KeyVersion = id, versions
	s.OrgKeys = map[int][]byte{}
	for version := 1; version <= versions; version++ {
		s.OrgKeys[version] = mustRandom(s.t, crypto.KeySize)
	}
	s.TokenDriveIDs = []string{id}
}

// driveKey is the key that wraps item keys of a key version.
func (s *Server) driveKey(version int) []byte {
	if s.OrgKeys == nil {
		return s.AccountKey
	}
	key, ok := s.OrgKeys[version]
	if !ok {
		s.t.Fatalf("fakeserver: no organization key for version %d", version)
	}
	return key
}

func (s *Server) handleOrganizationKeys(w http.ResponseWriter, r *http.Request) {
	s.KeyFetches.Add(1)
	id := r.PathValue("drive")
	if !slices.Contains(s.TokenDriveIDs, id) {
		writeError(w, http.StatusForbidden, "drive_not_allowed", "this token may not use this drive", 0)
		return
	}
	if s.OrgKeys == nil || id != s.DriveID {
		writeError(w, http.StatusNotFound, "not_found", "not found", 0)
		return
	}
	out := api.OrganizationKeys{CurrentKeyVersion: s.KeyVersion}
	for version := 1; version <= s.KeyVersion; version++ {
		sealed, err := crypto.SealOrganizationKey(s.publicKey, s.OrgKeys[version], version)
		must(s.t, err)
		out.Keys = append(out.Keys, struct {
			KeyVersion            int    `json:"keyVersion"`
			SealedOrganizationKey string `json:"sealedOrganizationKey"`
		}{version, crypto.EncodeBase64URL(sealed)})
	}
	writeJSON(w, http.StatusOK, out)
}

// Client returns an HTTP client for the server.
func (s *Server) Client() *http.Client { return s.http.Client() }

// serve checks the token, applies injected faults, logs and dispatches.
func (s *Server) serve(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.log = append(s.log, r.Method+" "+strings.TrimPrefix(r.URL.Path, apiPrefix))
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+s.bearer {
		writeError(w, http.StatusUnauthorized, "invalid_api_token", "no valid token", 0)
		return
	}
	if f := s.matchRule(r); f != nil {
		if f.Status != 0 && f.AfterHandling {
			mux.ServeHTTP(httptest.NewRecorder(), r)
		}
		if f.Status != 0 {
			writeError(w, f.Status, f.Code, "injected fault", f.RetryAfter)
			return
		}
		w = &cutWriter{ResponseWriter: w, left: f.CutAfter}
	}
	mux.ServeHTTP(w, r)
}

// Requests counts logged requests whose "METHOD path" contains text.
func (s *Server) Requests(text string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, line := range s.log {
		if strings.Contains(line, text) {
			n++
		}
	}
	return n
}

// AddFile stores a sealed file and returns its id.
func (s *Server) AddFile(name, contentType string, data []byte) string {
	s.t.Helper()
	id := s.newID("file")
	fileKey, prefix := mustRandom(s.t, crypto.KeySize), mustRandom(s.t, crypto.NoncePrefixSize)
	cc, err := crypto.NewChunkCipher(fileKey, prefix, id)
	must(s.t, err)
	f := &storedFile{id: id}
	for index := 0; index*s.ChunkSize < len(data); index++ {
		end := min((index+1)*s.ChunkSize, len(data))
		sealed := cc.Seal(nil, uint32(index), data[index*s.ChunkSize:end])
		f.chunks = append(f.chunks, sealed)
		sum := sha256.Sum256(sealed)
		f.chunkSHA256 = append(f.chunkSHA256, hex.EncodeToString(sum[:]))
	}
	meta, err := crypto.SealFileMetadata(fileKey, id, crypto.FileMetadata{Name: name, ContentType: contentType, PlaintextSize: int64(len(data)), ChunkCount: int64(len(f.chunks))})
	must(s.t, err)
	wrapped, err := crypto.WrapKey(s.driveKey(s.KeyVersion), fileKey, crypto.PurposeFileKey, id)
	must(s.t, err)
	f.meta = api.CompleteUpload{ChunkCount: len(f.chunks), EncryptedMetadata: crypto.EncodeBase64URL(meta), WrappedDataKey: crypto.EncodeBase64URL(wrapped), NoncePrefix: crypto.EncodeBase64URL(prefix), KeyVersion: s.KeyVersion}
	s.mu.Lock()
	s.files[id] = f
	s.mu.Unlock()
	return id
}

// OpenFile decrypts a stored file the way an independent reader would.
func (s *Server) OpenFile(id string) (name, contentType string, data []byte) {
	s.t.Helper()
	s.mu.Lock()
	f := s.files[id]
	s.mu.Unlock()
	if f == nil {
		s.t.Fatalf("fakeserver: no file %q", id)
	}
	wrapped, err := crypto.DecodeBase64URL(f.meta.WrappedDataKey)
	must(s.t, err)
	fileKey, err := crypto.UnwrapKey(s.driveKey(f.meta.KeyVersion), wrapped, crypto.PurposeFileKey, id)
	must(s.t, err)
	sealedMeta, err := crypto.DecodeBase64URL(f.meta.EncryptedMetadata)
	must(s.t, err)
	meta, err := crypto.OpenFileMetadata(fileKey, sealedMeta, id)
	must(s.t, err)
	prefix, err := crypto.DecodeBase64URL(f.meta.NoncePrefix)
	must(s.t, err)
	cc, err := crypto.NewChunkCipher(fileKey, prefix, id)
	must(s.t, err)
	for index, sealed := range f.chunks {
		plain, err := cc.Open(nil, uint32(index), sealed)
		must(s.t, err)
		data = append(data, plain...)
	}
	if int64(len(data)) != meta.PlaintextSize || int64(len(f.chunks)) != meta.ChunkCount {
		s.t.Fatalf("fakeserver: stored file %s does not match its metadata", id)
	}
	return meta.Name, meta.ContentType, data
}

// Files returns the number of completed files.
func (s *Server) Files() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.files)
}

func (s *Server) newID(kind string) string { return fmt.Sprintf("%s-%d", kind, s.nextID.Add(1)) }

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	limits := s.Limits
	limits.ChunkSizeBytes = int64(s.ChunkSize)
	writeJSON(w, http.StatusOK, limits)
}

func (s *Server) handleKeyMaterial(unlock []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := crypto.UnlockKey(unlock)
		must(s.t, err)
		wrapped, err := crypto.WrapKey(key, s.AccountKey, crypto.PurposeAPITokenKey, s.TokenID)
		must(s.t, err)
		wrappedPrivate, err := crypto.WrapKey(s.AccountKey, s.privateScalar, crypto.PurposePrivateKey, crypto.EncodeBase64URL(s.publicKey))
		must(s.t, err)
		writeJSON(w, http.StatusOK, api.KeyMaterial{
			Drives:    s.drivesOfToken(),
			PublicKey: crypto.EncodeBase64URL(s.publicKey), WrappedPrivateKey: crypto.EncodeBase64URL(wrappedPrivate),
			TokenID: s.TokenID, UserID: s.UserID, Kind: "api", Scopes: s.Scopes, DriveIDs: s.TokenDriveIDs,
			ExpiresAt: time.Now().Add(time.Hour), WrappedAccountKey: crypto.EncodeBase64URL(wrapped),
		})
	}
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	if !s.checkDrive(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := api.FileList{Items: []api.FileSummary{}}
	for _, f := range s.files {
		list.Items = append(list.Items, api.FileSummary{
			ID: f.id, OwnerID: s.UserID, FolderID: f.folderID, EncryptedMetadata: f.meta.EncryptedMetadata,
			WrappedDataKey: f.meta.WrappedDataKey, NoncePrefix: f.meta.NoncePrefix, KeyVersion: f.meta.KeyVersion,
			CipherSizeBytes: cipherSize(f), ChunkSizeBytes: int64(s.ChunkSize),
		})
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	f := s.fileOrNotFound(w, r)
	if f == nil {
		return
	}
	m := api.Manifest{
		FileID: f.id, ChunkSizeBytes: int64(s.ChunkSize), SealedChunkSizeBytes: int64(s.ChunkSize + crypto.SealedOverhead),
		CipherSizeBytes: cipherSize(f), ChunkCount: len(f.chunks), KeyVersion: f.meta.KeyVersion, NoncePrefix: f.meta.NoncePrefix,
		WrappedDataKey: f.meta.WrappedDataKey, EncryptedMetadata: f.meta.EncryptedMetadata, Chunks: []api.ManifestChunk{},
	}
	for index, sealed := range f.chunks {
		sum := f.chunkSHA256[index]
		m.Chunks = append(m.Chunks, api.ManifestChunk{Index: index, SealedSizeBytes: int64(len(sealed)), SHA256: &sum})
	}
	if s.ChangeManifest != nil {
		s.ChangeManifest(&m)
	}
	writeJSON(w, http.StatusOK, m)
}

// CorruptChunk flips one bit of a stored sealed chunk.
func (s *Server) CorruptChunk(fileID string, index int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[fileID].chunks[index][3] ^= 1
}

func (s *Server) handleGetChunk(w http.ResponseWriter, r *http.Request) {
	f := s.fileOrNotFound(w, r)
	if f == nil {
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 || index >= len(f.chunks) {
		writeError(w, http.StatusNotFound, "not_found", "no such chunk", 0)
		return
	}
	now := s.chunkReadsNow.Add(1)
	defer s.chunkReadsNow.Add(-1)
	for seen := s.MaxReadsSeen.Load(); now > seen && !s.MaxReadsSeen.CompareAndSwap(seen, now); seen = s.MaxReadsSeen.Load() {
	}
	s.holdReads(r)
	if int(now) > s.Limits.MaxChunksInFlight {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many chunks at once", 1)
		return
	}
	w.Header().Set("ETag", `"`+f.chunkSHA256[index]+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.chunks[index]))
}

func (s *Server) handleStartUpload(w http.ResponseWriter, r *http.Request) {
	if !s.checkDrive(w, r) {
		return
	}
	var body struct{ FolderID *string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "bad JSON", 0)
		return
	}
	id := s.newID("file")
	s.mu.Lock()
	s.uploads[id] = &pendingUpload{folderID: body.FolderID, chunks: map[int][]byte{}}
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, api.StartedUpload{FileID: id, ChunkSizeBytes: int64(s.ChunkSize), MaxFileSizeBytes: s.Limits.MaxFileSizeBytes})
}

func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	u := s.uploads[r.PathValue("file")]
	status := api.UploadStatus{FileID: r.PathValue("file"), ChunkSizeBytes: int64(s.ChunkSize), StoredChunkIndexes: []int{}}
	if u != nil {
		for index := range u.chunks {
			status.StoredChunkIndexes = append(status.StoredChunkIndexes, index)
		}
	}
	s.mu.Unlock()
	if u == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such upload", 0)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handlePutChunk(w http.ResponseWriter, r *http.Request) {
	now := s.chunkWritesNow.Add(1)
	defer s.chunkWritesNow.Add(-1)
	for seen := s.MaxWritesSeen.Load(); now > seen && !s.MaxWritesSeen.CompareAndSwap(seen, now); seen = s.MaxWritesSeen.Load() {
	}
	s.holdWrites(r)
	if now > s.ChunkWriteLimit {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many chunk uploads at once", 1)
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || r.ContentLength < crypto.SealedOverhead || r.ContentLength > int64(s.ChunkSize+crypto.SealedOverhead) {
		writeError(w, http.StatusBadRequest, "invalid_input", "bad index or Content-Length", 0)
		return
	}
	body := make([]byte, r.ContentLength)
	if _, err := readFull(r, body); err != nil {
		writeError(w, http.StatusRequestTimeout, "upload_timed_out", "body stalled", 0)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[r.PathValue("file")]
	switch {
	case u == nil:
		writeError(w, http.StatusNotFound, "not_found", "no such upload", 0)
	case u.chunks[index] != nil:
		writeError(w, http.StatusConflict, "already_exists", "chunk already stored", 0)
	default:
		u.chunks[index] = body
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleComplete(w http.ResponseWriter, r *http.Request) {
	var body api.CompleteUpload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "bad JSON", 0)
		return
	}
	id := r.PathValue("file")
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[id]
	if u == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such upload", 0)
		return
	}
	f := &storedFile{id: id, folderID: u.folderID, meta: body}
	for index := 0; index < body.ChunkCount; index++ {
		chunk, ok := u.chunks[index]
		if !ok || len(u.chunks) != body.ChunkCount {
			writeError(w, http.StatusConflict, "conflict", "chunks are missing", 0)
			return
		}
		sum := sha256.Sum256(chunk)
		f.chunks = append(f.chunks, chunk)
		f.chunkSHA256 = append(f.chunkSHA256, hex.EncodeToString(sum[:]))
	}
	delete(s.uploads, id)
	s.files[id] = f
	writeJSON(w, http.StatusOK, api.UploadedFile{ID: id, OwnerID: s.UserID, FolderID: u.folderID, CreatedBy: s.UserID, CipherSizeBytes: cipherSize(f), ChunkSizeBytes: int64(s.ChunkSize), KeyVersion: body.KeyVersion})
}

func (s *Server) checkDrive(w http.ResponseWriter, r *http.Request) bool {
	if r.PathValue("drive") != s.DriveID {
		writeError(w, http.StatusForbidden, "drive_not_allowed", "this token may not use this drive", 0)
		return false
	}
	return true
}

func (s *Server) fileOrNotFound(w http.ResponseWriter, r *http.Request) *storedFile {
	if !s.checkDrive(w, r) {
		return nil
	}
	s.mu.Lock()
	f := s.files[r.PathValue("file")]
	s.mu.Unlock()
	if f == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such file", 0)
	}
	return f
}

func cipherSize(f *storedFile) int64 {
	var n int64
	for _, c := range f.chunks {
		n += int64(len(c))
	}
	return n
}

// holdWrites waits until HoldWrites chunk uploads were in flight together.
func (s *Server) holdWrites(r *http.Request) {
	deadline := time.Now().Add(3 * time.Second)
	for s.HoldWrites > 0 && int(s.MaxWritesSeen.Load()) < s.HoldWrites && time.Now().Before(deadline) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// holdReads waits until HoldReads chunk reads were in flight together.
func (s *Server) holdReads(r *http.Request) {
	deadline := time.Now().Add(3 * time.Second)
	for s.HoldReads > 0 && int(s.MaxReadsSeen.Load()) < s.HoldReads && time.Now().Before(deadline) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// drivesOfToken is what the real server lists: the personal drive for a token with no drive list or one naming the
// user, and the organization when the token names it.
func (s *Server) drivesOfToken() []api.Drive {
	var drives []api.Drive
	if len(s.TokenDriveIDs) == 0 || slices.ContainsFunc(s.TokenDriveIDs, func(id string) bool { return strings.EqualFold(id, s.UserID) }) {
		drives = append(drives, api.Drive{ID: s.UserID, Name: "Personal drive", Type: "personal"})
	}
	if s.OrgKeys != nil && slices.ContainsFunc(s.TokenDriveIDs, func(id string) bool { return strings.EqualFold(id, s.DriveID) }) {
		drives = append(drives, api.Drive{ID: s.DriveID, Name: s.OrgName, Type: "organization"})
	}
	return drives
}
