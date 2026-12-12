package rcloneconf

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
)

// Keyfile is the standalone JSON credential and cipher configuration format.
type Keyfile struct {
	Password          string `json:"password"`
	Salt              string `json:"salt,omitempty"`
	MagicHex          string `json:"magic_hex,omitempty"`
	NameMode          string `json:"name_encryption,omitempty"`
	NameEncoding      string `json:"name_encoding,omitempty"`
	DirNameEncryption *bool  `json:"dir_name_encryption,omitempty"`
	Suffix            string `json:"suffix,omitempty"`
}

// DecodeMagicHex decodes a strict hex string (no 0x prefix) and validates its length.
func DecodeMagicHex(s string) ([]byte, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return nil, fmt.Errorf("invalid magic hex %q: omit 0x prefix", s)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid magic hex: %w", err)
	}
	if err := crypt.ValidateMagic(b); err != nil {
		return nil, err
	}
	return b, nil
}

// Validate checks that all optional fields in Keyfile are well-formed.
func (k *Keyfile) Validate() error {
	if k.MagicHex != "" {
		if _, err := DecodeMagicHex(k.MagicHex); err != nil {
			return err
		}
	}
	if k.NameMode != "" {
		if _, err := crypt.ParseNameMode(k.NameMode); err != nil {
			return err
		}
	}
	if k.NameEncoding != "" {
		if _, err := crypt.ParseNameEncoding(k.NameEncoding); err != nil {
			return err
		}
	}
	if k.Suffix != "" {
		if err := crypt.ValidateSuffix(k.Suffix); err != nil {
			return err
		}
	}
	return nil
}

// MagicBytes returns the decoded magic bytes, or nil if MagicHex is empty.
func (k *Keyfile) MagicBytes() ([]byte, error) {
	if k.MagicHex == "" {
		return nil, nil
	}
	return DecodeMagicHex(k.MagicHex)
}

const maxKeyfileSize = 1 << 20 // 1 MiB

// LoadKeyfile reads and strictly parses a JSON keyfile.
// insecurePerms is true when path refers to a regular file with group or world
// permission bits set (mode & 0077 != 0); non-regular files such as FIFOs are
// not flagged.
func LoadKeyfile(path string) (kf *Keyfile, insecurePerms bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, fmt.Errorf("failed to open keyfile %q: %w", path, err)
	}
	defer f.Close()

	if info, statErr := f.Stat(); statErr == nil && info.Mode().IsRegular() {
		if info.Mode().Perm()&0o077 != 0 {
			insecurePerms = true
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxKeyfileSize+1))
	if err != nil {
		return nil, insecurePerms, fmt.Errorf("failed to read keyfile %q: %w", path, err)
	}
	if len(raw) > maxKeyfileSize {
		return nil, insecurePerms, fmt.Errorf("keyfile %q exceeds maximum supported size (%d bytes)", path, maxKeyfileSize)
	}

	var parsed *Keyfile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return nil, insecurePerms, fmt.Errorf("failed to parse keyfile %q: %w", path, err)
	}
	if parsed == nil {
		return nil, insecurePerms, fmt.Errorf("failed to parse keyfile %q: expected JSON object, got null", path)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, insecurePerms, fmt.Errorf("keyfile %q contains trailing data after JSON object", path)
	}
	if err := parsed.Validate(); err != nil {
		return nil, insecurePerms, fmt.Errorf("invalid keyfile %q: %w", path, err)
	}
	return parsed, insecurePerms, nil
}

// SaveKeyfile writes kf as indented JSON with strict 0600 permissions.
// When force is false, creation is atomic via O_EXCL and fails if path exists.
// When force is true, writes to a 0600 temp file in the target directory and renames,
// refusing to replace existing non-regular special files or symlinks to non-regular targets.
func SaveKeyfile(path string, kf *Keyfile, force bool) error {
	if err := kf.Validate(); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(kf, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal keyfile: %w", err)
	}
	encoded = append(encoded, '\n')

	if !force {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("failed to create keyfile %q: %w", path, err)
		}
		if _, err := f.Write(encoded); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return fmt.Errorf("failed to write keyfile %q: %w", path, err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return fmt.Errorf("failed to sync keyfile %q: %w", path, err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("failed to close keyfile %q: %w", path, err)
		}
		return nil
	}

	if info, lstatErr := os.Lstat(path); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if targetInfo, statErr := os.Stat(path); statErr == nil && !targetInfo.Mode().IsRegular() {
				return fmt.Errorf("refusing to overwrite symlink %q pointing to non-regular target", path)
			} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("failed to inspect keyfile symlink target %q: %w", path, statErr)
			}
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file %q", path)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return fmt.Errorf("failed to inspect keyfile path %q: %w", path, lstatErr)
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".rcrypt-key-*")
	if err != nil {
		return fmt.Errorf("failed to create temp keyfile in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set temp keyfile permissions: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write temp keyfile: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync temp keyfile: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp keyfile: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to replace keyfile %q: %w", path, err)
	}
	cleanup = false
	return nil
}
