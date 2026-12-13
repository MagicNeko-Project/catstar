package rcloneconf

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/text/unicode/norm"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/obscure"
)

const (
	encryptV0Header = "RCLONE_ENCRYPT_V0:"
	encryptVPrefix  = "RCLONE_ENCRYPT_V"
)

var (
	ErrRemoteNotFound       = errors.New("remote not found in rclone config")
	ErrNotCryptRemote       = errors.New("remote is not of type crypt")
	ErrMissingPassword      = errors.New("password not set in rclone config")
	ErrUnsupportedOption    = errors.New("unsupported rclone crypt remote option")
	ErrUnsupportedEncrypt   = errors.New("unsupported rclone config encryption version")
	ErrConfigDecryptFailed  = errors.New("failed to decrypt rclone config (wrong password or corrupted file)")
	ErrEmptyConfigPassword  = errors.New("rclone config password must not be empty")
	ErrConfigPasswordNeeded = errors.New("rclone config is encrypted and requires a password")
)

// RemoteConfig holds the resolved credentials and filename settings from a
// crypt section in rclone.conf.
type RemoteConfig struct {
	Password          string
	Salt              string
	NameMode          crypt.NameMode
	NameEncoding      crypt.NameEncoding
	DirNameEncryption bool
	Suffix            string
}

// DefaultConfigPath resolves the rclone.conf path following rclone's precedence:
// $RCLONE_CONFIG, $XDG_CONFIG_HOME/rclone/rclone.conf, ~/.config/rclone/rclone.conf.
func DefaultConfigPath(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if p := strings.TrimSpace(getenv("RCLONE_CONFIG")); p != "" {
		return p, nil
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "rclone", "rclone.conf"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory for default rclone.conf: %w", err)
	}
	return filepath.Join(home, ".config", "rclone", "rclone.conf"), nil
}

const maxConfigSize = 16 << 20 // 16 MiB

// LoadRemote reads rclone.conf from path (decrypting if RCLONE_ENCRYPT_V0)
// and resolves the named crypt remote section.
func LoadRemote(path, remoteName string, getConfigPass func() (string, error)) (*RemoteConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read rclone config %q: %w", path, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read rclone config %q: %w", path, err)
	}
	if len(data) > maxConfigSize {
		return nil, fmt.Errorf("rclone config %q exceeds maximum supported size (%d bytes)", path, maxConfigSize)
	}
	return ParseRemote(data, remoteName, getConfigPass)
}

// ParseRemote parses rclone.conf bytes (plaintext or RCLONE_ENCRYPT_V0 encrypted)
// and resolves the named crypt remote section.
func ParseRemote(data []byte, remoteName string, getConfigPass func() (string, error)) (*RemoteConfig, error) {
	remoteName = strings.TrimSuffix(strings.TrimSpace(remoteName), ":")
	if remoteName == "" {
		return nil, fmt.Errorf("%w: empty remote name", ErrRemoteNotFound)
	}

	plainINI, decrypted, err := decryptConfigIfNeeded(data, getConfigPass)
	if err != nil {
		return nil, err
	}
	if decrypted {
		defer clear(plainINI)
	}

	sections, err := parseINI(plainINI)
	if err != nil {
		return nil, err
	}
	sec, ok := sections[remoteName]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrRemoteNotFound, remoteName)
	}
	if sec["type"] != "crypt" {
		return nil, fmt.Errorf("%w: remote %q has type %q", ErrNotCryptRemote, remoteName, sec["type"])
	}

	if err := rejectUnsupportedBool(sec, "no_data_encryption"); err != nil {
		return nil, err
	}
	if err := rejectUnsupportedBool(sec, "pass_bad_blocks"); err != nil {
		return nil, err
	}

	cfg := &RemoteConfig{
		NameMode:          crypt.NameModeStandard,
		NameEncoding:      crypt.NameEncodingBase32,
		DirNameEncryption: true,
		Suffix:            sec["suffix"],
	}

	rawPass := sec["password"]
	if rawPass == "" {
		return nil, fmt.Errorf("%w: remote %q", ErrMissingPassword, remoteName)
	}
	revealedPass, err := obscure.Reveal(rawPass)
	if err != nil {
		return nil, fmt.Errorf("remote %q: failed to decode password: %w", remoteName, err)
	}
	cfg.Password = revealedPass

	if rawSalt := sec["password2"]; rawSalt != "" {
		revealed, err := obscure.Reveal(rawSalt)
		if err != nil {
			return nil, fmt.Errorf("remote %q: failed to decode password2: %w", remoteName, err)
		}
		cfg.Salt = revealed
	}

	if v := sec["filename_encryption"]; v != "" {
		mode, err := crypt.ParseNameMode(v)
		if err != nil {
			return nil, fmt.Errorf("remote %q: %w", remoteName, err)
		}
		cfg.NameMode = mode
	}
	if v := sec["filename_encoding"]; v != "" {
		enc, err := crypt.ParseNameEncoding(v)
		if err != nil {
			return nil, fmt.Errorf("remote %q: %w", remoteName, err)
		}
		cfg.NameEncoding = enc
	}
	if v := sec["directory_name_encryption"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("remote %q: invalid directory_name_encryption %q: %w", remoteName, v, err)
		}
		cfg.DirNameEncryption = b
	}

	return cfg, nil
}

func rejectUnsupportedBool(sec map[string]string, key string) error {
	v, ok := sec[key]
	if !ok || v == "" {
		return nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fmt.Errorf("invalid boolean value %q for %s: %w", v, key, err)
	}
	if b {
		return fmt.Errorf("%w: %s=true is not supported", ErrUnsupportedOption, key)
	}
	return nil
}

func deriveConfigKey(password string) ([32]byte, error) {
	if strings.TrimSpace(password) == "" {
		return [32]byte{}, ErrEmptyConfigPassword
	}
	normalized := norm.NFKC.String(password)
	return sha256.Sum256([]byte("[" + normalized + "][rclone-config]")), nil
}

// EncryptConfig encrypts plaintext INI config bytes in rclone's RCLONE_ENCRYPT_V0 format.
func EncryptConfig(plaintext []byte, password string) ([]byte, error) {
	key, err := deriveConfigKey(password)
	if err != nil {
		return nil, err
	}
	defer clear(key[:])

	var nonce [24]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return nil, fmt.Errorf("failed to generate config nonce: %w", err)
	}

	box := secretbox.Seal(nil, plaintext, &nonce, &key)
	payload := make([]byte, len(nonce)+len(box))
	copy(payload, nonce[:])
	copy(payload[len(nonce):], box)

	var out bytes.Buffer
	out.WriteString("# Encrypted rclone configuration File\n\n")
	out.WriteString(encryptV0Header + "\n")
	encoded := base64.StdEncoding.EncodeToString(payload)
	for i := 0; i < len(encoded); i += 76 {
		end := min(i+76, len(encoded))
		out.WriteString(encoded[i:end])
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

func decryptConfigIfNeeded(data []byte, getConfigPass func() (string, error)) ([]byte, bool, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	r := bufio.NewReader(bytes.NewReader(data))
	for {
		line, err := r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, fmt.Errorf("failed to scan rclone config: %w", err)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if errors.Is(err, io.EOF) {
				return data, false, nil
			}
			continue
		}
		if trimmed == encryptV0Header {
			break
		}
		if strings.HasPrefix(trimmed, encryptVPrefix) {
			return nil, false, fmt.Errorf("%w: %s", ErrUnsupportedEncrypt, trimmed)
		}
		return data, false, nil
	}

	if getConfigPass == nil {
		return nil, false, ErrConfigPasswordNeeded
	}
	pass, err := getConfigPass()
	if err != nil {
		return nil, false, fmt.Errorf("failed to obtain rclone config password: %w", err)
	}
	key, err := deriveConfigKey(pass)
	if err != nil {
		return nil, false, err
	}
	defer clear(key[:])

	box, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, r))
	if err != nil {
		return nil, false, fmt.Errorf("failed to decode encrypted rclone config base64: %w", err)
	}
	if len(box) < 24+secretbox.Overhead {
		return nil, false, ErrConfigDecryptFailed
	}

	var nonce [24]byte
	copy(nonce[:], box[:24])
	plain, ok := secretbox.Open(nil, box[24:], &nonce, &key)
	if !ok {
		return nil, false, ErrConfigDecryptFailed
	}
	return plain, true, nil
}

func parseINI(data []byte) (map[string]map[string]string, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	sections := make(map[string]map[string]string)
	var current map[string]string

	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow long lines (e.g. large obscured tokens in unrelated sections).
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.TrimSpace(line[1 : len(line)-1])
			if name == "" {
				current = nil
				continue
			}
			sec, exists := sections[name]
			if !exists {
				sec = make(map[string]string)
				sections[name] = sec
			}
			current = sec
			continue
		}
		if current == nil {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		current[key] = strings.TrimSpace(v)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to parse rclone config INI: %w", err)
	}
	return sections, nil
}
