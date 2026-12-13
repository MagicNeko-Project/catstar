package crypt

import (
	"crypto/aes"
	gocipher "crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/scrypt"
)

const (
	// DefaultMagic is the standard 8-byte rclone crypt file header magic.
	DefaultMagic = "RCLONE\x00\x00"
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
	defaultSalt = []byte{
		0xA8, 0x0D, 0xF4, 0x3A, 0x8F, 0xBD, 0x03, 0x08,
		0xA7, 0xCA, 0xB8, 0x3E, 0x58, 0x1F, 0x86, 0xB1,
	}

	ErrInvalidMagic        = errors.New("magic must be between 0 and 1024 bytes")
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
	ErrUnsafeDecryptedName = errors.New("unsafe output filename")
)

// Magic configures the file header magic prefix (0..MaxMagicSize bytes).
// Its zero value selects DefaultMagic ("RCLONE\x00\x00").
type Magic struct {
	raw    string
	custom bool
}

// CustomMagic validates and returns an explicit header magic prefix of 0..MaxMagicSize bytes.
// Unlike the zero value of Magic, CustomMagic(nil) and CustomMagic([]byte{}) explicitly
// configure a 0-byte (nonce-only) header rather than DefaultMagic.
func CustomMagic(b []byte) (Magic, error) {
	if len(b) > MaxMagicSize {
		return Magic{}, fmt.Errorf("%w: got %d bytes", ErrInvalidMagic, len(b))
	}
	return Magic{
		raw:    string(b),
		custom: true,
	}, nil
}

// NoMagic returns a Magic configured for 0 bytes (24-byte nonce-only header).
func NoMagic() Magic {
	return Magic{custom: true}
}

// ParseMagicHex decodes a strict hex string (no 0x prefix) into an explicit Magic.
// An empty string returns NoMagic() (0-byte header magic).
func ParseMagicHex(s string) (Magic, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return Magic{}, fmt.Errorf("invalid magic hex %q: omit 0x prefix", s)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return Magic{}, fmt.Errorf("invalid magic hex: %w", err)
	}
	return CustomMagic(b)
}

// IsCustom reports whether this Magic was explicitly configured (including 0-byte NoMagic
// or an explicit copy of DefaultMagic) rather than left at the zero value.
func (m Magic) IsCustom() bool {
	return m.custom
}

// Len returns the byte length of the effective header magic prefix.
func (m Magic) Len() int {
	if !m.custom {
		return len(DefaultMagic)
	}
	return len(m.raw)
}

// Bytes returns a defensive copy of the effective magic bytes.
// For 0-byte magic it returns a non-nil empty slice ([]byte{}).
func (m Magic) Bytes() []byte {
	if !m.custom {
		return []byte(DefaultMagic)
	}
	if len(m.raw) == 0 {
		return []byte{}
	}
	return []byte(m.raw)
}

// Hex returns the lowercase hex encoding of the effective magic bytes.
func (m Magic) Hex() string {
	if !m.custom {
		return hex.EncodeToString([]byte(DefaultMagic))
	}
	return hex.EncodeToString([]byte(m.raw))
}

// Options configures a Cipher instance.
type Options struct {
	Password          string
	Salt              string
	Magic             Magic        // zero value uses DefaultMagic ("RCLONE\x00\x00")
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
	magic          Magic
	nameMode       NameMode
	nameEncoding   NameEncoding
	dirNameEncrypt bool
	suffix         string
	emptyPassword  bool
}

// NewCipher derives keys via scrypt and initializes a Cipher.
// Matching rclone crypt, an empty password derives all-zero keys (callers
// should check HasEmptyPassword and warn visibly).
func NewCipher(opts Options) (*Cipher, error) {
	nameMode := opts.NameMode
	if nameMode == "" {
		nameMode = NameModeStandard
	}
	nameMode, err := ParseNameMode(string(nameMode))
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
		magic:          opts.Magic,
		nameMode:       nameMode,
		nameEncoding:   nameEnc,
		dirNameEncrypt: dirNameEncrypt,
		suffix:         suffix,
		emptyPassword:  opts.Password == "",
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

func hasDisallowedNameByte(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b == '/' || b == '\\' || b == 0 || b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func normalizeSuffix(s string) (string, error) {
	if s == "" {
		return defaultEncryptedSuffix, nil
	}
	if strings.EqualFold(s, "none") {
		return "", nil
	}
	if hasDisallowedNameByte(s) {
		return "", fmt.Errorf("invalid suffix %q: contains disallowed character", s)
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

// Magic returns the configured header magic.
func (c *Cipher) Magic() Magic {
	return c.magic
}

// HeaderSize returns Magic().Len() + NonceSize.
func (c *Cipher) HeaderSize() int {
	return c.magic.Len() + NonceSize
}

// EncryptedSize returns the exact ciphertext byte length for a plaintext of size bytes.
func (c *Cipher) EncryptedSize(plainSize int64) (int64, error) {
	return EncryptedSizeForMagic(plainSize, c.magic.Len())
}

// DecryptedSize returns the exact plaintext byte length for a ciphertext of size bytes.
func (c *Cipher) DecryptedSize(encSize int64) (int64, error) {
	return DecryptedSizeForMagic(encSize, c.magic.Len())
}

// EncryptedSizeForMagic computes ciphertext size given plaintext size and magic length.
func EncryptedSizeForMagic(plainSize int64, magicLen int) (int64, error) {
	if magicLen < 0 || magicLen > MaxMagicSize {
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
	if magicLen < 0 || magicLen > MaxMagicSize {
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
