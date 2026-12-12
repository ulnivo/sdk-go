package crypto

import (
	"crypto/cipher"
	"encoding/binary"
	"fmt"
)

// SealedOverhead is the number of bytes sealing adds to a chunk.
const SealedOverhead = tagSize

// ChunkCipher seals and opens the chunks of one file. It is safe for concurrent use.
type ChunkCipher struct {
	gcm    cipher.AEAD
	prefix [NoncePrefixSize]byte
	fileID string
}

// NewChunkCipher prepares the chunk cipher of a file.
func NewChunkCipher(fileKey, noncePrefix []byte, fileID string) (*ChunkCipher, error) {
	if len(noncePrefix) != NoncePrefixSize {
		return nil, fmt.Errorf("ulnivo: nonce prefix must be %d bytes", NoncePrefixSize)
	}
	gcm, err := newGCM(fileKey)
	if err != nil {
		return nil, err
	}
	c := &ChunkCipher{gcm: gcm, fileID: fileID}
	copy(c.prefix[:], noncePrefix)
	return c, nil
}

// Seal appends the sealed chunk to dst; dst may be plaintext[:0] to seal in place.
func (c *ChunkCipher) Seal(dst []byte, index uint32, plaintext []byte) []byte {
	return c.gcm.Seal(dst, c.nonce(index), plaintext, c.aad(index, len(plaintext)))
}

// Open appends the plaintext to dst; dst may be sealed[:0] to open in place.
func (c *ChunkCipher) Open(dst []byte, index uint32, sealed []byte) ([]byte, error) {
	if len(sealed) < tagSize {
		return nil, ErrOpen
	}
	plain, err := c.gcm.Open(dst, c.nonce(index), sealed, c.aad(index, len(sealed)-tagSize))
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

func (c *ChunkCipher) nonce(index uint32) []byte {
	nonce := make([]byte, nonceSize)
	copy(nonce, c.prefix[:])
	binary.BigEndian.PutUint32(nonce[NoncePrefixSize:], index)
	return nonce
}

func (c *ChunkCipher) aad(index uint32, plainLen int) []byte {
	aad := appendText(nil, c.fileID)
	aad = appendU32(aad, index)
	return binary.BigEndian.AppendUint64(aad, uint64(plainLen))
}
