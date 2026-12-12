package crypto

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"unicode/utf8"
)

const (
	metadataVersion = 3

	PurposeFileMetadata   = "file-metadata"
	PurposeFolderMetadata = "folder-metadata"
	PurposeTagMetadata    = "tag-metadata"

	maxSafeInteger = 1<<53 - 1
)

var errBadMetadata = errors.New("ulnivo: metadata is not valid")

// FileMetadata is the sealed description of a file.
type FileMetadata struct {
	Name          string `json:"name"`
	ContentType   string `json:"contentType"`
	PlaintextSize int64  `json:"plaintextSize"`
	ChunkCount    int64  `json:"chunkCount"`
}

// SealFileMetadata seals file metadata with the file key.
func SealFileMetadata(fileKey []byte, fileID string, m FileMetadata) ([]byte, error) {
	text, err := marshalMetadata(m)
	if err != nil {
		return nil, err
	}
	nonce, err := RandomBytes(nonceSize)
	if err != nil {
		return nil, err
	}
	return sealVersioned(metadataVersion, fileKey, nonce, text, PurposeFileMetadata, fileID)
}

// OpenFileMetadata opens and validates file metadata.
func OpenFileMetadata(fileKey, sealed []byte, fileID string) (FileMetadata, error) {
	fields, err := openMetadataFields(fileKey, sealed, PurposeFileMetadata, fileID)
	if err != nil {
		return FileMetadata{}, err
	}
	var m FileMetadata
	if m.Name, err = textField(fields, "name"); err != nil {
		return FileMetadata{}, err
	}
	if m.ContentType, err = textField(fields, "contentType"); err != nil {
		return FileMetadata{}, err
	}
	if m.PlaintextSize, err = wholeNumberField(fields, "plaintextSize"); err != nil {
		return FileMetadata{}, err
	}
	if m.ChunkCount, err = wholeNumberField(fields, "chunkCount"); err != nil {
		return FileMetadata{}, err
	}
	return m, nil
}

// OpenFolderName opens the sealed metadata of a folder and returns its name.
func OpenFolderName(folderKey, sealed []byte, folderID string) (string, error) {
	fields, err := openMetadataFields(folderKey, sealed, PurposeFolderMetadata, folderID)
	if err != nil {
		return "", err
	}
	return textField(fields, "name")
}

// OpenTag opens the sealed metadata of a tag and returns its name and color.
func OpenTag(tagKey, sealed []byte, tagID string) (name, color string, err error) {
	fields, err := openMetadataFields(tagKey, sealed, PurposeTagMetadata, tagID)
	if err != nil {
		return "", "", err
	}
	if name, err = textField(fields, "name"); err != nil {
		return "", "", err
	}
	if color, err = textField(fields, "color"); err != nil {
		return "", "", err
	}
	return name, color, nil
}

// marshalMetadata writes fields in struct order with no spaces and no HTML escaping.
func marshalMetadata(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func openMetadataFields(key, sealed []byte, purpose, identifier string) (map[string]json.RawMessage, error) {
	text, err := openVersioned(metadataVersion, key, sealed, purpose, identifier)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(text) {
		return nil, errBadMetadata
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil || fields == nil {
		return nil, errBadMetadata
	}
	return fields, nil
}

func textField(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok || len(raw) == 0 || raw[0] != '"' {
		return "", errBadMetadata
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", errBadMetadata
	}
	return s, nil
}

func wholeNumberField(fields map[string]json.RawMessage, name string) (int64, error) {
	raw, ok := fields[name]
	if !ok || len(raw) == 0 || raw[0] == '"' {
		return 0, errBadMetadata
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, errBadMetadata
	}
	if f != math.Trunc(f) || f < 0 || f > maxSafeInteger {
		return 0, errBadMetadata
	}
	return int64(f), nil
}
