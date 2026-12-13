package crypt

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"

	"golang.org/x/crypto/nacl/secretbox"
)

// EncryptReader wraps a plaintext io.Reader and emits the encrypted stream
// (magic || 24-byte nonce || 64 KiB secretbox chunks) using constant memory.
type EncryptReader struct {
	cipher   *Cipher
	src      io.Reader
	nonce    Nonce
	inBuf    []byte
	outBuf   []byte
	outPos   int
	outLen   int
	done     bool
	finalErr error
}

// NewEncryptReader constructs a streaming encrypter over src.
func (c *Cipher) NewEncryptReader(src io.Reader) (*EncryptReader, error) {
	nonce, err := readNonce(rand.Reader)
	if err != nil {
		return nil, err
	}
	return c.newEncryptReaderWithNonce(src, nonce), nil
}

func (c *Cipher) newEncryptReaderWithNonce(src io.Reader, initialNonce Nonce) *EncryptReader {
	magic := c.magic.Bytes()
	headerLen := c.HeaderSize()
	outBufSize := max(BlockSize, headerLen)
	outBuf := make([]byte, outBufSize)
	copy(outBuf, magic)
	copy(outBuf[len(magic):], initialNonce[:])

	return &EncryptReader{
		cipher: c,
		src:    src,
		nonce:  initialNonce,
		inBuf:  make([]byte, BlockDataSize),
		outBuf: outBuf,
		outPos: 0,
		outLen: headerLen,
	}
}

// readBlockFull reads until buf is full or r returns an error, preserving any
// error (including io.EOF) returned alongside the final bytes filling buf.
func readBlockFull(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Read implements io.Reader.
func (e *EncryptReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if e.outPos < e.outLen {
		n := copy(p, e.outBuf[e.outPos:e.outLen])
		e.outPos += n
		return n, nil
	}
	if e.done {
		return 0, e.finalErr
	}

	n, err := readBlockFull(e.src, e.inBuf)
	if n == 0 {
		e.done = true
		if err == nil || errors.Is(err, io.EOF) {
			e.finalErr = io.EOF
		} else {
			e.finalErr = err
		}
		return 0, e.finalErr
	}

	var nonceArr [NonceSize]byte = e.nonce
	sealed := secretbox.Seal(e.outBuf[:0], e.inBuf[:n], &nonceArr, &e.cipher.dataKey)
	e.outPos = 0
	e.outLen = len(sealed)
	e.nonce.Increment()

	if err != nil {
		e.done = true
		if errors.Is(err, io.EOF) {
			e.finalErr = io.EOF
		} else {
			e.finalErr = err
		}
	}

	copied := copy(p, e.outBuf[e.outPos:e.outLen])
	e.outPos += copied
	return copied, nil
}

// DecryptReader wraps an encrypted io.Reader and yields authenticated plaintext
// in constant memory.
type DecryptReader struct {
	cipher    *Cipher
	src       io.Reader
	nonce     Nonce
	inBuf     []byte
	outBuf    []byte
	outPos    int
	outLen    int
	remaining int64 // < 0 means unlimited
	done      bool
	finalErr  error
}

// NewDecryptReader validates the stream header (magic + nonce) and returns a
// streaming decrypter.
func (c *Cipher) NewDecryptReader(src io.Reader) (*DecryptReader, error) {
	initialNonce, err := c.readAndVerifyHeader(src)
	if err != nil {
		return nil, err
	}
	return &DecryptReader{
		cipher:    c,
		src:       src,
		nonce:     initialNonce,
		inBuf:     make([]byte, BlockSize),
		outBuf:    make([]byte, BlockDataSize),
		remaining: -1,
	}, nil
}

// NewDecryptRangeReader seeks within a seekable encrypted stream to decrypt
// length plaintext bytes starting at offset (length < 0 decrypts until EOF).
func (c *Cipher) NewDecryptRangeReader(rs io.ReadSeeker, offset, length int64) (*DecryptReader, error) {
	if offset < 0 {
		return nil, fmt.Errorf("%w: negative offset %d", ErrInvalidRange, offset)
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("failed to seek to header: %w", err)
	}
	initialNonce, err := c.readAndVerifyHeader(rs)
	if err != nil {
		return nil, err
	}

	blockIdx := offset / BlockDataSize
	discard := int(offset % BlockDataSize)
	headerSize := int64(c.HeaderSize())
	if blockIdx > (math.MaxInt64-headerSize)/BlockSize {
		return nil, ErrSeekOutOfRange
	}
	encOffset := headerSize + blockIdx*BlockSize

	if _, err := rs.Seek(encOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("failed to seek to encrypted block %d: %w", blockIdx, err)
	}

	blockNonce := initialNonce
	blockNonce.Add(uint64(blockIdx))

	d := &DecryptReader{
		cipher:    c,
		src:       rs,
		nonce:     blockNonce,
		inBuf:     make([]byte, BlockSize),
		outBuf:    make([]byte, BlockDataSize),
		remaining: length,
	}

	if offset > 0 || length > 0 {
		if err := d.fillBlock(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrSeekOutOfRange
			}
			return nil, err
		}
		if discard >= d.outLen {
			return nil, ErrSeekOutOfRange
		}
		d.outPos = discard
	}
	if length == 0 {
		d.done = true
		d.finalErr = io.EOF
	}
	return d, nil
}

func (c *Cipher) readAndVerifyHeader(r io.Reader) (Nonce, error) {
	magic := c.magic.Bytes()
	header := make([]byte, len(magic)+NonceSize)
	_, err := io.ReadFull(r, header)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Nonce{}, ErrFileTooShort
		}
		return Nonce{}, fmt.Errorf("failed to read file header: %w", err)
	}
	if !bytes.Equal(header[:len(magic)], magic) {
		return Nonce{}, ErrBadMagic
	}
	var n Nonce
	copy(n[:], header[len(magic):])
	return n, nil
}

func (d *DecryptReader) fillBlock() error {
	n, err := readBlockFull(d.src, d.inBuf)
	if n == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			return io.EOF
		}
		return err
	}

	if n <= BlockOverhead {
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return ErrTruncatedBlock
	}

	var nonceArr [NonceSize]byte = d.nonce
	opened, ok := secretbox.Open(d.outBuf[:0], d.inBuf[:n], &nonceArr, &d.cipher.dataKey)
	if !ok {
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return ErrAuthFailed
	}

	d.outPos = 0
	d.outLen = len(opened)
	d.nonce.Increment()

	if err != nil {
		d.done = true
		if errors.Is(err, io.EOF) {
			d.finalErr = io.EOF
		} else {
			d.finalErr = err
		}
	}
	return nil
}

// Read implements io.Reader.
func (d *DecryptReader) Read(p []byte) (int, error) {
	if d.remaining == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if d.outPos >= d.outLen {
		if d.done {
			return 0, d.finalErr
		}
		if err := d.fillBlock(); err != nil {
			d.done = true
			d.finalErr = err
			return 0, err
		}
	}

	avail := d.outLen - d.outPos
	if d.remaining > 0 && int64(avail) > d.remaining {
		avail = int(d.remaining)
	}
	n := copy(p, d.outBuf[d.outPos:d.outPos+avail])
	d.outPos += n
	if d.remaining > 0 {
		d.remaining -= int64(n)
		if d.remaining == 0 {
			d.done = true
			d.finalErr = io.EOF
		}
	}
	return n, nil
}
