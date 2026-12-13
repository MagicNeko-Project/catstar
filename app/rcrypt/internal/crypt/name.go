package crypt

import (
	"crypto/aes"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Max-Sum/base32768"
	"github.com/rfjakob/eme"
)

const (
	maxNameCiphertextBytes = 2048 // rfjakob/eme limit: 128 AES blocks
	maxNamePlaintextBytes  = maxNameCiphertextBytes - 1
	obfuscateQuoteRune     = '!'
)

// NameMode selects how rclone crypt transforms filenames.
type NameMode string

const (
	NameModeStandard  NameMode = "standard"
	NameModeObfuscate NameMode = "obfuscate"
	NameModeOff       NameMode = "off"
)

// ParseNameMode parses and validates a filename encryption mode string.
func ParseNameMode(s string) (NameMode, error) {
	switch NameMode(strings.ToLower(strings.TrimSpace(s))) {
	case NameModeStandard:
		return NameModeStandard, nil
	case NameModeObfuscate:
		return NameModeObfuscate, nil
	case NameModeOff:
		return NameModeOff, nil
	default:
		return "", fmt.Errorf("unknown filename encryption mode %q (allowed: standard, obfuscate, off)", s)
	}
}

// NameEncoding selects the text encoding used by NameModeStandard.
type NameEncoding string

const (
	NameEncodingBase32    NameEncoding = "base32"
	NameEncodingBase64    NameEncoding = "base64"
	NameEncodingBase32768 NameEncoding = "base32768"
)

// ParseNameEncoding parses and validates a standard filename encoding string.
func ParseNameEncoding(s string) (NameEncoding, error) {
	switch NameEncoding(strings.ToLower(strings.TrimSpace(s))) {
	case NameEncodingBase32:
		return NameEncodingBase32, nil
	case NameEncodingBase64:
		return NameEncodingBase64, nil
	case NameEncodingBase32768:
		return NameEncodingBase32768, nil
	default:
		return "", fmt.Errorf("unknown filename encoding %q (allowed: base32, base64, base32768)", s)
	}
}

func encodeNameBytes(enc NameEncoding, raw []byte) string {
	switch enc {
	case NameEncodingBase32:
		s := base32.HexEncoding.EncodeToString(raw)
		return strings.ToLower(strings.TrimRight(s, "="))
	case NameEncodingBase64:
		return base64.RawURLEncoding.EncodeToString(raw)
	case NameEncodingBase32768:
		return base32768.SafeEncoding.EncodeToString(raw)
	default:
		panic("unexpected name encoding: " + string(enc))
	}
}

func decodeNameBytes(enc NameEncoding, s string) ([]byte, error) {
	switch enc {
	case NameEncodingBase32:
		if strings.HasSuffix(s, "=") {
			return nil, fmt.Errorf("%w: unexpected '=' padding", ErrNotEncryptedName)
		}
		padLen := (8 - (len(s) % 8)) % 8
		padded := strings.ToUpper(s) + "========"[:padLen]
		return base32.HexEncoding.DecodeString(padded)
	case NameEncodingBase64:
		return base64.RawURLEncoding.DecodeString(s)
	case NameEncodingBase32768:
		return base32768.SafeEncoding.DecodeString(s)
	default:
		return nil, fmt.Errorf("unexpected name encoding %q", enc)
	}
}

func pkcs7Pad(src []byte, blockSize int) []byte {
	padLen := blockSize - (len(src) % blockSize)
	out := make([]byte, len(src)+padLen)
	copy(out, src)
	for i := len(src); i < len(out); i++ {
		out[i] = byte(padLen)
	}
	return out
}

func pkcs7Unpad(src []byte, blockSize int) ([]byte, error) {
	if len(src) == 0 || len(src)%blockSize != 0 {
		return nil, ErrInvalidPadding
	}
	padLen := int(src[len(src)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(src) {
		return nil, ErrInvalidPadding
	}
	for i := len(src) - padLen; i < len(src); i++ {
		if src[i] != byte(padLen) {
			return nil, ErrInvalidPadding
		}
	}
	return src[:len(src)-padLen], nil
}

// EncryptFileName encrypts a slash-separated file path according to the cipher's name settings.
func (c *Cipher) EncryptFileName(in string) (string, error) {
	if c.nameMode == NameModeOff {
		if in == "" || strings.HasSuffix(in, "/") {
			return in, nil
		}
		return in + c.suffix, nil
	}
	return c.transformPath(in, true)
}

// DecryptFileName decrypts a slash-separated file path according to the cipher's name settings.
func (c *Cipher) DecryptFileName(in string) (string, error) {
	if c.nameMode == NameModeOff {
		if in == "" || strings.HasSuffix(in, "/") || c.suffix == "" {
			return in, nil
		}
		base := in
		if idx := strings.LastIndexByte(in, '/'); idx >= 0 {
			base = in[idx+1:]
		}
		if len(base) <= len(c.suffix) || !strings.HasSuffix(base, c.suffix) {
			return "", fmt.Errorf("%w: missing suffix %q", ErrNotEncryptedName, c.suffix)
		}
		return strings.TrimSuffix(in, c.suffix), nil
	}
	return c.transformPath(in, false)
}

// EncryptDirName encrypts a slash-separated directory path.
func (c *Cipher) EncryptDirName(in string) (string, error) {
	if c.nameMode == NameModeOff || !c.dirNameEncrypt {
		return in, nil
	}
	return c.transformPath(in, true)
}

// DecryptDirName decrypts a slash-separated directory path.
func (c *Cipher) DecryptDirName(in string) (string, error) {
	if c.nameMode == NameModeOff || !c.dirNameEncrypt {
		return in, nil
	}
	return c.transformPath(in, false)
}

func (c *Cipher) transformPath(in string, encrypt bool) (string, error) {
	segments := strings.Split(in, "/")
	for i, seg := range segments {
		if !c.dirNameEncrypt && i != len(segments)-1 {
			continue
		}
		if seg == "" {
			continue
		}
		var (
			out string
			err error
		)
		switch c.nameMode {
		case NameModeStandard:
			if encrypt {
				out, err = c.encryptSegment(seg)
			} else {
				out, err = c.decryptSegment(seg)
			}
		case NameModeObfuscate:
			if encrypt {
				out = c.obfuscateSegment(seg)
			} else {
				out, err = c.deobfuscateSegment(seg)
			}
		default:
			return "", fmt.Errorf("unexpected filename encryption mode %q", c.nameMode)
		}
		if err != nil {
			return "", fmt.Errorf("segment %q: %w", seg, err)
		}
		segments[i] = out
	}
	return strings.Join(segments, "/"), nil
}

func (c *Cipher) encryptSegment(plain string) (string, error) {
	if len(plain) > maxNamePlaintextBytes {
		return "", fmt.Errorf("%w: %d bytes (max %d)", ErrSegmentTooLong, len(plain), maxNamePlaintextBytes)
	}
	padded := pkcs7Pad([]byte(plain), aes.BlockSize)
	ct := eme.Transform(c.nameBlock, c.nameTweak[:], padded, eme.DirectionEncrypt)
	return encodeNameBytes(c.nameEncoding, ct), nil
}

func (c *Cipher) decryptSegment(encoded string) (string, error) {
	raw, err := decodeNameBytes(c.nameEncoding, encoded)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotEncryptedName, err)
	}
	if len(raw) == 0 {
		return "", ErrNotEncryptedName
	}
	if len(raw) > maxNameCiphertextBytes {
		return "", ErrSegmentTooLong
	}
	if len(raw)%aes.BlockSize != 0 {
		return "", ErrSegmentNotAligned
	}
	padded := eme.Transform(c.nameBlock, c.nameTweak[:], raw, eme.DirectionDecrypt)
	plain, err := pkcs7Unpad(padded, aes.BlockSize)
	if err != nil {
		return "", err
	}
	if len(plain) == 0 {
		return "", ErrNotEncryptedName
	}
	return string(plain), nil
}

func (c *Cipher) nameKeySum() int {
	sum := 0
	for _, b := range c.nameKey {
		sum += int(b)
	}
	return sum
}

func (c *Cipher) obfuscateSegment(plain string) string {
	if !utf8.ValidString(plain) {
		return "!." + plain
	}

	dir := 0
	for _, r := range plain {
		dir += int(r)
	}
	dir %= 256

	var out strings.Builder
	out.WriteString(strconv.Itoa(dir))
	out.WriteByte('.')

	dir += c.nameKeySum()

	for _, r := range plain {
		switch {
		case r == obfuscateQuoteRune:
			out.WriteRune(obfuscateQuoteRune)
			out.WriteRune(obfuscateQuoteRune)
		case r >= '0' && r <= '9':
			shift := (dir % 9) + 1
			out.WriteRune(rune('0' + (int(r)-'0'+shift)%10))
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
			shift := (dir % 25) + 1
			pos := int(r - 'A')
			if pos >= 26 {
				pos -= 6
			}
			pos = (pos + shift) % 52
			if pos >= 26 {
				pos += 6
			}
			out.WriteRune(rune('A' + pos))
		case r >= 0xA0 && r <= 0xFF:
			shift := (dir % 95) + 1
			out.WriteRune(rune(0xA0 + (int(r)-0xA0+shift)%96))
		case r >= 0x100:
			shift := (dir % 127) + 1
			base := int(r - r%256)
			rotated := rune(base + (int(r)-base+shift)%256)
			if !utf8.ValidRune(rotated) {
				out.WriteRune(obfuscateQuoteRune)
				out.WriteRune(r)
			} else {
				out.WriteRune(rotated)
			}
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

func (c *Cipher) deobfuscateSegment(encoded string) (string, error) {
	prefix, body, ok := strings.Cut(encoded, ".")
	if !ok || body == "" {
		return "", ErrNotEncryptedName
	}
	if prefix == "!" {
		return body, nil
	}
	dir, err := strconv.Atoi(prefix)
	if err != nil || dir < 0 || dir > 255 {
		return "", ErrNotEncryptedName
	}
	dir += c.nameKeySum()

	var out strings.Builder
	quoted := false
	for _, r := range body {
		switch {
		case quoted:
			out.WriteRune(r)
			quoted = false
		case r == obfuscateQuoteRune:
			quoted = true
		case r >= '0' && r <= '9':
			shift := (dir % 9) + 1
			v := '0' + int(r) - '0' - shift
			if v < '0' {
				v += 10
			}
			out.WriteRune(rune(v))
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
			shift := (dir % 25) + 1
			pos := int(r - 'A')
			if pos >= 26 {
				pos -= 6
			}
			pos -= shift
			if pos < 0 {
				pos += 52
			}
			if pos >= 26 {
				pos += 6
			}
			out.WriteRune(rune('A' + pos))
		case r >= 0xA0 && r <= 0xFF:
			shift := (dir % 95) + 1
			v := 0xA0 + int(r) - 0xA0 - shift
			if v < 0xA0 {
				v += 96
			}
			out.WriteRune(rune(v))
		case r >= 0x100:
			shift := (dir % 127) + 1
			base := int(r - r%256)
			v := base + (int(r) - base - shift)
			if v < base {
				v += 256
			}
			out.WriteRune(rune(v))
		default:
			out.WriteRune(r)
		}
	}
	if quoted {
		return "", ErrNotEncryptedName
	}
	return out.String(), nil
}

// ValidateSafeBaseName checks that a decrypted filename is a single safe path
// segment suitable for creating an output file without path traversal.
func ValidateSafeBaseName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: %q", ErrUnsafeDecryptedName, name)
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b == '/' || b == '\\' || b == 0 || b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: contains disallowed character in %q", ErrUnsafeDecryptedName, name)
		}
	}
	return nil
}
