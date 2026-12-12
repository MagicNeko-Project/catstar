package obscure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// rclone's fixed AES-256-CTR key for password obscuring in rclone.conf.
// Obscuring is not encryption — it only prevents casual shoulder-surfing.
var obscureKey = [32]byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d,
	0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb,
	0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

const maxObscurePlaintextLen = 1 << 20 // 1 MiB safety cap

var (
	ErrTooShort     = errors.New("obscured value too short")
	ErrTooLarge     = errors.New("plaintext too large to obscure")
	ErrInvalidBits  = errors.New("unsupported entropy bit length")
	obscureAESBlock cipher.Block
)

func init() {
	var err error
	obscureAESBlock, err = aes.NewCipher(obscureKey[:])
	if err != nil {
		panic("failed to initialize AES-256 cipher for obscure: " + err.Error())
	}
}

// Obscure encodes plaintext using rclone's AES-256-CTR + RawURL base64 format.
func Obscure(plaintext string) (string, error) {
	return obscureWithReader(plaintext, rand.Reader)
}

func obscureWithReader(plaintext string, rng io.Reader) (string, error) {
	if len(plaintext) > maxObscurePlaintextLen {
		return "", ErrTooLarge
	}
	out := make([]byte, aes.BlockSize+len(plaintext))
	iv := out[:aes.BlockSize]
	if _, err := io.ReadFull(rng, iv); err != nil {
		return "", fmt.Errorf("failed to generate IV: %w", err)
	}
	stream := cipher.NewCTR(obscureAESBlock, iv)
	stream.XORKeyStream(out[aes.BlockSize:], []byte(plaintext))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// Reveal decodes a string produced by rclone obscure.
func Reveal(obscured string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(obscured)
	if err != nil {
		return "", fmt.Errorf("failed to decode obscured value: %w", err)
	}
	if len(raw) < aes.BlockSize {
		return "", ErrTooShort
	}
	iv := raw[:aes.BlockSize]
	payload := raw[aes.BlockSize:]
	out := make([]byte, len(payload))
	stream := cipher.NewCTR(obscureAESBlock, iv)
	stream.XORKeyStream(out, payload)
	return string(out), nil
}

// GeneratePassword generates a URL-safe random password with the requested
// entropy in bits (supported: 128, 256, 512, 1024), encoded as unpadded base64url.
func GeneratePassword(bits int) (string, error) {
	return generatePasswordWithReader(bits, rand.Reader)
}

func generatePasswordWithReader(bits int, rng io.Reader) (string, error) {
	switch bits {
	case 128, 256, 512, 1024:
	default:
		return "", fmt.Errorf("%w: %d (allowed: 128, 256, 512, 1024)", ErrInvalidBits, bits)
	}
	buf := make([]byte, bits/8)
	if _, err := io.ReadFull(rng, buf); err != nil {
		return "", fmt.Errorf("failed to read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
