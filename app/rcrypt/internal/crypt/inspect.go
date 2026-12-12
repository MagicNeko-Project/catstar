package crypt

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// InspectResult holds zero-key structural metadata parsed from an encrypted file header.
type InspectResult struct {
	Valid            bool   `json:"valid"`
	MagicMatch       bool   `json:"magic_match"`
	ExpectedMagicHex string `json:"expected_magic_hex"`
	ActualMagicHex   string `json:"actual_magic_hex"`
	ActualMagicASCII string `json:"actual_magic_ascii"`
	MagicLength      int    `json:"magic_length"`
	HeaderSize       int    `json:"header_size"`
	NonceHex         string `json:"nonce_hex,omitempty"`
	SizeKnown        bool   `json:"size_known"`
	EncryptedSize    *int64 `json:"encrypted_size,omitempty"`
	DecryptedSize    *int64 `json:"decrypted_size,omitempty"`
	BlockCount       *int64 `json:"block_count,omitempty"`
	Issue            string `json:"issue,omitempty"`
}

// Inspect reads the header from r without needing any keys, validates the
// expected magic (defaulting to DefaultMagic if nil), and computes exact
// plaintext size and block count when totalSize >= 0.
func Inspect(r io.Reader, totalSize int64, expectedMagic []byte) (*InspectResult, error) {
	magic, err := EffectiveMagic(expectedMagic)
	if err != nil {
		return nil, err
	}
	headerSize := len(magic) + NonceSize

	res := &InspectResult{
		ExpectedMagicHex: hex.EncodeToString(magic),
		MagicLength:      len(magic),
		HeaderSize:       headerSize,
		SizeKnown:        totalSize >= 0,
	}
	if totalSize >= 0 {
		encSize := totalSize
		res.EncryptedSize = &encSize
	}

	header := make([]byte, headerSize)
	n, err := io.ReadFull(r, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("failed to read header: %w", err)
	}

	actualMagicLen := min(n, len(magic))
	actualMagic := header[:actualMagicLen]
	res.ActualMagicHex = hex.EncodeToString(actualMagic)
	res.ActualMagicASCII = formatPrintableASCII(actualMagic)

	if n < headerSize {
		res.MagicMatch = actualMagicLen == len(magic) && bytes.Equal(actualMagic, magic)
		res.Issue = fmt.Sprintf("file too short: read %d bytes, need at least %d-byte header", n, headerSize)
		return res, nil
	}

	res.MagicMatch = bytes.Equal(actualMagic, magic)
	res.NonceHex = hex.EncodeToString(header[len(magic):headerSize])

	if !res.MagicMatch {
		res.Issue = fmt.Sprintf("magic mismatch: got 0x%s, expected 0x%s", res.ActualMagicHex, res.ExpectedMagicHex)
		return res, nil
	}

	if !res.SizeKnown {
		res.Valid = true
		return res, nil
	}

	plainSize, sizeErr := DecryptedSizeForMagic(totalSize, len(magic))
	if sizeErr != nil {
		res.Issue = sizeErr.Error()
		return res, nil
	}
	res.DecryptedSize = &plainSize
	var blocks int64
	if plainSize > 0 {
		blocks = (plainSize + BlockDataSize - 1) / BlockDataSize
	}
	res.BlockCount = &blocks
	res.Valid = true
	return res, nil
}

func formatPrintableASCII(b []byte) string {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 0x20 && c <= 0x7e {
			out[i] = c
		} else {
			out[i] = '.'
		}
	}
	return string(out)
}
