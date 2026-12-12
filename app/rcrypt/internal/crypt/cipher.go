package crypt

import (
	"bytes"
	"crypto/aes"
	gocipher "crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/scrypt"
)

const (
	// BlockDataSize is the maximum plaintext size per encrypted chunk (64 KiB).
	BlockDataSize = 64 * 1024
	// BlockOverhead is the Poly1305 authentication tag size per chunk (16 bytes).
	BlockOverhead = secretbox.Overhead
	// BlockSize is the maximum ciphertext size of a single chunk.
	BlockSize = BlockDataSize + BlockOverhead
	// MaxMagicSize bounds customizable file header magic length.
	MaxMagicSize = 1024

	defaultEncryptedSuffix = ".bin"
	scryptN                = 16384
	scryptR                = 8
	scryptP                = 1
)

var (
	// DefaultMagic is the standard 8-byte rclone crypt file header magic.
	DefaultMagic = []byte("RCLONE\x00\x00")

	defaultSalt = []byte{
		0xA8, 0x0D, 0xF4, 0x3A, 0x8F, 0xBD, 0x03, 0x08,
		0xA7, 0xCA, 0xB8, 0x3E, 0x58, 0x1F, 0x86, 0xB1,
	}

	ErrInvalidMagic        = errors.New("magic must be between 1 and 1024 bytes")
	ErrBadMagic            = errors.New("file header magic mismatch")
	ErrFileTooShort        = errors.New("encrypted stream is shorter than header")
	ErrTruncatedBlock      = errors.New("encrypted block header is truncated")
	ErrAuthFailed          = errors.New("block authentication failed (wrong password, salt, or corrupted data)")
	ErrSeekOutOfRange      = errors.New("seek offset exceeds decrypted file size")
	ErrInvalidRange        = errors.New("invalid byte range")
	ErrNotEncryptedName    = errors.New("name is not in expected encrypted format")
	ErrSegmentTooLong      = errors.New("filename segment exceeds maximum length")
	ErrSegmentNotAligned   = errors.New("decoded filename is not a multiple of AES block size")
	ErrInvalidPadding      = errors.New("invalid PKCS#7 padding")
	ErrUnsafeDecryptedName = errors.New("decrypted filename is unsafe")
)

// Options configures a Cipher instance.
type Options struct {
	Password          string
	Salt              string
	Magic             []byte       // nil uses DefaultMagic ("RCLONE\x00\x00")
	NameMode          NameMode     // defaults to NameModeStandard when empty
	NameEncoding      NameEncoding // defaults to NameEncodingBase32 when empty
	DirNameEncryption *bool        // defaults to true when nil
	Suffix            string       // used in NameModeOff; "" defaults to ".bin", "none" sets empty suffix
}

// Cipher performs rclone-compatible streaming encryption/decryption and filename transforms.
type Cipher struct {
	dataKey        [32]byte
	nameKey        [32]byte
	nameTweak      [aes.BlockSize]byte
	nameBlock      gocipher.Block
	magic          []byte
	nameMode       NameMode
	nameEncoding   NameEncoding
	dirNameEncrypt bool
	suffix         string
	emptyPassword  bool
	rng            io.Reader
}

// ValidateMagic checks that magic is a valid custom file magic byte sequence.
func ValidateMagic(magic []byte) error {
	if len(magic) == 0 || len(magic) > MaxMagicSize {
		return fmt.Errorf("%w: got %d bytes", ErrInvalidMagic, len(magic))
	}
	return nil
}

// EffectiveMagic returns a defensive copy of magic, or DefaultMagic if magic is nil.
func EffectiveMagic(magic []byte) ([]byte, error) {
	if magic == nil {
		return bytes.Clone(DefaultMagic), nil
	}
	if err := ValidateMagic(magic); err != nil {
		return nil, err
	}
	return bytes.Clone(magic), nil
}

// NewCipher derives keys via scrypt and initializes a Cipher.
// Matching rclone crypt, an empty password derives all-zero keys (callers
// should check HasEmptyPassword and warn visibly).
func NewCipher(opts Options) (*Cipher, error) {
	magic, err := EffectiveMagic(opts.Magic)
	if err != nil {
		return nil, err
	}

	nameMode := opts.NameMode
	if nameMode == "" {
		nameMode = NameModeStandard
	}
	nameMode, err = ParseNameMode(string(nameMode))
	if err != nil {
		return nil, err
	}

	nameEnc := opts.NameEncoding
	if nameEnc == "" {
		nameEnc = NameEncodingBase32
	}
	nameEnc, err = ParseNameEncoding(string(nameEnc))
	if err != nil {
		return nil, err
	}

	dirNameEncrypt := true
	if opts.DirNameEncryption != nil {
		dirNameEncrypt = *opts.DirNameEncryption
	}

	suffix, err := normalizeSuffix(opts.Suffix)
	if err != nil {
		return nil, err
	}

	const derivedKeyLen = 32 + 32 + aes.BlockSize
	var derived []byte
	if opts.Password == "" {
		derived = make([]byte, derivedKeyLen)
	} else {
		saltBytes := defaultSalt
		if opts.Salt != "" {
			saltBytes = []byte(opts.Salt)
		}
		derived, err = scrypt.Key([]byte(opts.Password), saltBytes, scryptN, scryptR, scryptP, derivedKeyLen)
		if err != nil {
			return nil, fmt.Errorf("scrypt key derivation failed: %w", err)
		}
	}

	c := &Cipher{
		magic:          magic,
		nameMode:       nameMode,
		nameEncoding:   nameEnc,
		dirNameEncrypt: dirNameEncrypt,
		suffix:         suffix,
		emptyPassword:  opts.Password == "",
		rng:            rand.Reader,
	}
	copy(c.dataKey[:], derived[:32])
	copy(c.nameKey[:], derived[32:64])
	copy(c.nameTweak[:], derived[64:80])
	clear(derived)

	c.nameBlock, err = aes.NewCipher(c.nameKey[:])
	if err != nil {
		c.Zero()
		return nil, fmt.Errorf("failed to initialize AES name cipher: %w", err)
	}
	return c, nil
}

// HasEmptyPassword reports whether this cipher was initialized with an empty
// password (all-zero key material).
func (c *Cipher) HasEmptyPassword() bool {
	return c.emptyPassword
}

// ValidateSuffix checks that a NameModeOff suffix contains no path separators or control chars.
func ValidateSuffix(s string) error {
	_, err := normalizeSuffix(s)
	return err
}

func normalizeSuffix(s string) (string, error) {
	if s == "" {
		return defaultEncryptedSuffix, nil
	}
	if strings.EqualFold(s, "none") {
		return "", nil
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '/' || b == '\\' || b == 0 || b < 0x20 || b == 0x7f {
			return "", fmt.Errorf("invalid suffix %q: contains disallowed character", s)
		}
	}
	if !strings.HasPrefix(s, ".") {
		return "." + s, nil
	}
	return s, nil
}

// Zero clears in-memory key material. A Cipher must not be used during or after Zero.
func (c *Cipher) Zero() {
	clear(c.dataKey[:])
	clear(c.nameKey[:])
	clear(c.nameTweak[:])
	c.nameBlock = nil
}

// Magic returns a defensive copy of the configured header magic bytes.
func (c *Cipher) Magic() []byte {
	return bytes.Clone(c.magic)
}

// HeaderSize returns len(Magic) + NonceSize.
func (c *Cipher) HeaderSize() int {
	return len(c.magic) + NonceSize
}

// EncryptedSize returns the exact ciphertext byte length for a plaintext of size bytes.
func (c *Cipher) EncryptedSize(plainSize int64) (int64, error) {
	return EncryptedSizeForMagic(plainSize, len(c.magic))
}

// DecryptedSize returns the exact plaintext byte length for a ciphertext of size bytes.
func (c *Cipher) DecryptedSize(encSize int64) (int64, error) {
	return DecryptedSizeForMagic(encSize, len(c.magic))
}

// EncryptedSizeForMagic computes ciphertext size given plaintext size and magic length.
func EncryptedSizeForMagic(plainSize int64, magicLen int) (int64, error) {
	if magicLen <= 0 || magicLen > MaxMagicSize {
		return 0, fmt.Errorf("%w: got %d bytes", ErrInvalidMagic, magicLen)
	}
	if plainSize < 0 {
		return 0, fmt.Errorf("negative plaintext size: %d", plainSize)
	}
	headerSize := int64(magicLen + NonceSize)
	blocks := plainSize / BlockDataSize
	rem := plainSize % BlockDataSize
	if blocks > (math.MaxInt64-headerSize)/BlockSize {
		return 0, fmt.Errorf("plaintext size %d overflows int64 ciphertext size", plainSize)
	}
	total := headerSize + blocks*BlockSize
	if rem > 0 {
		extra := BlockOverhead + rem
		if total > math.MaxInt64-extra {
			return 0, fmt.Errorf("plaintext size %d overflows int64 ciphertext size", plainSize)
		}
		total += extra
	}
	return total, nil
}

// DecryptedSizeForMagic computes exact plaintext size given ciphertext size and magic length.
func DecryptedSizeForMagic(encSize int64, magicLen int) (int64, error) {
	if magicLen <= 0 || magicLen > MaxMagicSize {
		return 0, fmt.Errorf("%w: got %d bytes", ErrInvalidMagic, magicLen)
	}
	headerSize := int64(magicLen + NonceSize)
	if encSize < headerSize {
		return 0, ErrFileTooShort
	}
	body := encSize - headerSize
	blocks := body / BlockSize
	rem := body % BlockSize
	plain := blocks * BlockDataSize
	if rem > 0 {
		if rem <= BlockOverhead {
			return 0, ErrTruncatedBlock
		}
		plain += rem - BlockOverhead
	}
	return plain, nil
}
