package ulnivo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ulnivo/sdk-go/internal/api"
	"github.com/ulnivo/sdk-go/internal/crypto"
)

const (
	// AppLinkScheme is the scheme of links that open a share in a desktop app: ulnivo://share/<token>/<key>.
	AppLinkScheme = "ulnivo"
	appLinkHost   = "share"
)

var (
	// ErrInvalidShareLink means the text is not a complete share link. The part after the # is the key; without it
	// the file cannot be opened.
	ErrInvalidShareLink = errors.New("ulnivo: not a complete share link (expected https://…/s?token=…#…)")
	// ErrShareNotFound means the link does not work: it is unknown, was removed, has expired, or the file is gone.
	ErrShareNotFound = errors.New("ulnivo: this share link does not work any more: it was removed, has expired, or the file was deleted")
	// ErrShareKey means the key in the link does not open the file: the link was probably copied incompletely.
	ErrShareKey = errors.New("ulnivo: the key in this share link does not open the file; check that the whole link was copied")
)

var shareTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// ShareLink is a parsed share link. Whoever has it can open the file, so it is never printed.
type ShareLink struct {
	// Site is the address in the link, for example "https://ulnivo.eyegil.com". It is empty for an ulnivo:// link.
	// The SDK never connects to it, only to Config.BaseURL: compare the two before you use a link someone pasted.
	Site string

	token string
	key   []byte
}

func (ShareLink) String() string { return "[share link]" }

// ParseShareLink reads a share link as copied from the website (https://…/s?token=<token>#<key>) or as handed over
// by it to a desktop app (ulnivo://share/<token>/<key>).
func ParseShareLink(text string) (ShareLink, error) {
	parsed, err := url.Parse(strings.TrimSpace(text))
	if err != nil {
		return ShareLink{}, ErrInvalidShareLink // not err: it repeats the link, and with it the key
	}
	link := ShareLink{}
	keyText := parsed.Fragment
	switch parsed.Scheme {
	case "http", "https":
		link.Site = parsed.Scheme + "://" + parsed.Host
		link.token = parsed.Query().Get("token")
	case AppLinkScheme:
		if parsed.Host != appLinkHost {
			return ShareLink{}, ErrInvalidShareLink
		}
		link.token, keyText, _ = strings.Cut(strings.Trim(parsed.Path, "/"), "/")
	}
	if !shareTokenPattern.MatchString(link.token) {
		return ShareLink{}, ErrInvalidShareLink
	}
	if link.key, err = crypto.DecodeBase64URL(keyText); err != nil || len(link.key) != crypto.KeySize {
		return ShareLink{}, ErrInvalidShareLink
	}
	return link, nil
}

// Share is a shared file that has been looked up and opened with the key of its link.
type Share struct {
	client    *api.Client
	token     string
	plan      *downloadPlan
	expiresAt time.Time
}

// OpenShare looks a shared file up. It needs no API token and sends none: Config.Token and Config.DriveID are not
// used, and the server never gets the key. Nothing is downloaded yet.
func OpenShare(ctx context.Context, cfg Config, link ShareLink) (*Share, error) {
	client, err := api.NewPublic(clientConfig(cfg, "", nil))
	if err != nil {
		return nil, err
	}
	described, err := client.PublicShare(ctx, link.token)
	if err != nil {
		if api.HasCode(err, "not_found") {
			return nil, fmt.Errorf("%w: %w", ErrShareNotFound, err)
		}
		return nil, err
	}
	sealed, err := crypto.DecodeBase64URL(described.EncryptedMetadata)
	if err != nil {
		return nil, fmt.Errorf("%w: metadata: %v", ErrDamaged, err)
	}
	meta, err := crypto.OpenFileMetadata(link.key, sealed, described.FileID)
	if err != nil {
		return nil, ErrShareKey
	}
	manifest, err := shareManifest(described, meta)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDamaged, err)
	}
	plan, err := newDownloadPlan(manifest, link.key, meta)
	if err != nil {
		return nil, err
	}
	share := &Share{client: client, token: link.token, plan: plan}
	if described.ExpiresAt != nil {
		share.expiresAt = *described.ExpiresAt
	}
	return share, nil
}

// shareManifest works out the chunks of a shared file from its sizes. The sizes are compared before the chunk list
// is made: the metadata was written by whoever shares the file, who could name any size.
func shareManifest(described api.PublicShare, meta crypto.FileMetadata) (api.Manifest, error) {
	chunkSize := described.ChunkSizeBytes
	if chunkSize <= 0 || chunkSize > maxChunkSizeBytes || meta.PlaintextSize > described.CipherSizeBytes {
		return api.Manifest{}, fmt.Errorf("chunk size %d or file size %d is not usable", chunkSize, meta.PlaintextSize)
	}
	count := (meta.PlaintextSize + chunkSize - 1) / chunkSize
	if want := meta.PlaintextSize + count*crypto.SealedOverhead; described.CipherSizeBytes != want {
		return api.Manifest{}, fmt.Errorf("stored size %d, expected %d", described.CipherSizeBytes, want)
	}
	manifest := api.Manifest{
		FileID: described.FileID, ChunkSizeBytes: chunkSize, SealedChunkSizeBytes: chunkSize + crypto.SealedOverhead,
		CipherSizeBytes: described.CipherSizeBytes, ChunkCount: int(count), NoncePrefix: described.NoncePrefix,
		EncryptedMetadata: described.EncryptedMetadata, Chunks: make([]api.ManifestChunk, count),
	}
	for index := range manifest.Chunks {
		manifest.Chunks[index] = api.ManifestChunk{Index: index, SealedSizeBytes: chunkLen(index, chunkSize, meta.PlaintextSize) + crypto.SealedOverhead}
	}
	return manifest, nil
}

// File describes the shared file with its opened name and size.
func (s *Share) File() File { return s.plan.file }

// ExpiresAt is when the link stops working; the zero time means never.
func (s *Share) ExpiresAt() time.Time { return s.expiresAt }

// Download downloads and decrypts the shared file into dst. The bytes come over one connection, as in a browser.
func (s *Share) Download(ctx context.Context, dst io.WriterAt, opts DownloadOptions) error {
	run, err := startRun(s.plan, dst, opts)
	if err != nil {
		return err
	}
	content := s.client.ShareContent(s.token, s.plan.manifest.CipherSizeBytes)
	defer content.Close()
	sealedChunkSize := s.plan.manifest.SealedChunkSizeBytes
	buf := make([]byte, sealedChunkSize)
	for _, index := range run.pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		sealed := buf[:s.plan.manifest.Chunks[index].SealedSizeBytes]
		onGot := run.live.forChunk(index, int64(len(sealed)), s.plan.plaintextLen(index))
		if err := retryDamaged(func() error {
			if err := content.Read(ctx, int64(index)*sealedChunkSize, sealed, onGot); err != nil {
				return fmt.Errorf("chunk %d: %w", index, err)
			}
			return run.store(index, sealed)
		}); err != nil {
			return err
		}
		run.finished(index)
	}
	return nil
}

// DownloadToFolder is Engine.DownloadToFolder for a shared file: a safe name, never overwriting, and a stopped
// download continues when the same link is downloaded into the same folder again.
func (s *Share) DownloadToFolder(ctx context.Context, dir string, opts FolderDownloadOptions) (string, File, error) {
	return s.plan.toFolder(dir, opts, func(dst io.WriterAt, options DownloadOptions) error { return s.Download(ctx, dst, options) })
}
