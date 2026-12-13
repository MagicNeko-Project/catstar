package rcloneconf

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/obscure"
)

func TestParsePlaintextRcloneConf(t *testing.T) {
	obsPass, err := obscure.Obscure("my=secret=pass")
	if err != nil {
		t.Fatalf("Obscure pass: %v", err)
	}
	obsSalt, err := obscure.Obscure("my-salt")
	if err != nil {
		t.Fatalf("Obscure salt: %v", err)
	}

	ini := `
# Sample config
[other]
type = s3

[mycrypt]
type = crypt
remote = other:bucket
password = ` + obsPass + `
password2 = ` + obsSalt + `
filename_encryption = obfuscate
filename_encoding = base64
directory_name_encryption = false
suffix = .enc
`

	cfg, err := ParseRemote([]byte(ini), "mycrypt:", nil)
	if err != nil {
		t.Fatalf("ParseRemote: %v", err)
	}
	if cfg.Password != "my=secret=pass" || cfg.Salt != "my-salt" {
		t.Fatalf("credentials mismatch: %+v", cfg)
	}
	if cfg.NameMode != crypt.NameModeObfuscate || cfg.NameEncoding != crypt.NameEncodingBase64 || cfg.DirNameEncryption || cfg.Suffix != ".enc" {
		t.Fatalf("options mismatch: %+v", cfg)
	}
}

func TestParsePlaintextRcloneConfDefaultsAndEmptyPassword(t *testing.T) {
	obsEmpty, err := obscure.Obscure("")
	if err != nil {
		t.Fatalf("Obscure empty: %v", err)
	}
	ini := `
[minimal]
type = crypt
remote = local:/tmp
password = ` + obsEmpty + `
`
	cfg, err := ParseRemote([]byte(ini), "minimal", nil)
	if err != nil {
		t.Fatalf("ParseRemote minimal with obscured empty password: %v", err)
	}
	if cfg.Password != "" || cfg.Salt != "" {
		t.Fatalf("expected empty password/salt, got %+v", cfg)
	}
	if cfg.NameMode != crypt.NameModeStandard || cfg.NameEncoding != crypt.NameEncodingBase32 || !cfg.DirNameEncryption || cfg.Suffix != "" {
		t.Fatalf("defaults mismatch: %+v", cfg)
	}
}

func TestParseRcloneConfErrors(t *testing.T) {
	obsPass, _ := obscure.Obscure("pw")
	ini := `
[s3remote]
type = s3

[nopass]
type = crypt
remote = local:/tmp

[blankpass]
type = crypt
password =

[upperpass]
type = crypt
Password = ` + obsPass + `

[nodata]
type = crypt
password = ` + obsPass + `
no_data_encryption = true

[badblocks]
type = crypt
password = ` + obsPass + `
pass_bad_blocks = true
`
	if _, err := ParseRemote([]byte(ini), "missing", nil); !errors.Is(err, ErrRemoteNotFound) {
		t.Fatalf("missing remote err = %v, want ErrRemoteNotFound", err)
	}
	if _, err := ParseRemote([]byte(ini), "s3remote", nil); !errors.Is(err, ErrNotCryptRemote) {
		t.Fatalf("non-crypt remote err = %v, want ErrNotCryptRemote", err)
	}
	for _, remote := range []string{"nopass", "blankpass", "upperpass"} {
		if _, err := ParseRemote([]byte(ini), remote, nil); !errors.Is(err, ErrMissingPassword) {
			t.Fatalf("remote %q err = %v, want ErrMissingPassword", remote, err)
		}
	}
	if _, err := ParseRemote([]byte(ini), "nodata", nil); !errors.Is(err, ErrUnsupportedOption) {
		t.Fatalf("no_data_encryption err = %v, want ErrUnsupportedOption", err)
	}
	if _, err := ParseRemote([]byte(ini), "badblocks", nil); !errors.Is(err, ErrUnsupportedOption) {
		t.Fatalf("pass_bad_blocks err = %v, want ErrUnsupportedOption", err)
	}
	if _, err := ParseRemote([]byte("RCLONE_ENCRYPT_V1:\nabcd\n"), "x", nil); !errors.Is(err, ErrUnsupportedEncrypt) {
		t.Fatalf("unsupported V1 err = %v, want ErrUnsupportedEncrypt", err)
	}
}

func TestEncryptedRcloneConfRoundTripAndNFKC(t *testing.T) {
	obsPass, _ := obscure.Obscure("secret-data-key")
	plainINI := "[vault]\ntype = crypt\npassword = " + obsPass + "\n"

	// Encrypt with NFKC-equivalent password ("ﬁ" U+FB01 == "fi") + surrounding whitespace.
	// Matching rclone, leading/trailing whitespace is preserved in key derivation (not trimmed).
	enc, err := EncryptConfig([]byte(plainINI), "  \ufb01le-pass  ")
	if err != nil {
		t.Fatalf("EncryptConfig: %v", err)
	}

	// Missing password callback fails cleanly.
	if _, err := ParseRemote(enc, "vault", nil); !errors.Is(err, ErrConfigPasswordNeeded) {
		t.Fatalf("nil password callback err = %v, want ErrConfigPasswordNeeded", err)
	}

	// Wrong password and trimmed password both fail with ErrConfigDecryptFailed.
	for _, bad := range []string{"wrong", "file-pass", " \ufb01le-pass "} {
		if _, err := ParseRemote(enc, "vault", func() (string, error) { return bad, nil }); !errors.Is(err, ErrConfigDecryptFailed) {
			t.Fatalf("password %q err = %v, want ErrConfigDecryptFailed", bad, err)
		}
	}

	// Empty/whitespace-only password fails with ErrEmptyConfigPassword.
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := ParseRemote(enc, "vault", func() (string, error) { return blank, nil }); !errors.Is(err, ErrEmptyConfigPassword) {
			t.Fatalf("blank password %q err = %v, want ErrEmptyConfigPassword", blank, err)
		}
	}

	// NFKC-normalized ASCII equivalent with matching surrounding whitespace decrypts cleanly.
	cfg, err := ParseRemote(enc, "vault", func() (string, error) { return "  file-pass  ", nil })
	if err != nil {
		t.Fatalf("ParseRemote encrypted: %v", err)
	}
	if cfg.Password != "secret-data-key" {
		t.Fatalf("got password %q, want %q", cfg.Password, "secret-data-key")
	}

	// Also verify LoadRemote from disk.
	tmpFile := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(tmpFile, enc, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg2, err := LoadRemote(tmpFile, "vault:", func() (string, error) { return "  file-pass  ", nil })
	if err != nil || cfg2.Password != "secret-data-key" {
		t.Fatalf("LoadRemote = (%+v, %v)", cfg2, err)
	}
}

func TestDefaultConfigPathPrecedence(t *testing.T) {
	got, err := DefaultConfigPath(func(k string) string {
		if k == "RCLONE_CONFIG" {
			return "/custom/rclone.conf"
		}
		if k == "XDG_CONFIG_HOME" {
			return "/xdg"
		}
		return ""
	})
	if err != nil || got != "/custom/rclone.conf" {
		t.Fatalf("RCLONE_CONFIG precedence: got (%q, %v)", got, err)
	}

	got, err = DefaultConfigPath(func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return "/xdg"
		}
		return ""
	})
	if err != nil || got != "/xdg/rclone/rclone.conf" {
		t.Fatalf("XDG_CONFIG_HOME precedence: got (%q, %v)", got, err)
	}
}

func TestKeyfileSaveLoadAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "backup.key")

	in := &Keyfile{
		Password:          "top-secret",
		Salt:              "extra-salt",
		MagicHex:          new("deadbeef"),
		NameMode:          "standard",
		NameEncoding:      "base64",
		DirNameEncryption: new(false),
		Suffix:            "none",
	}

	if err := SaveKeyfile(path, in, false); err != nil {
		t.Fatalf("SaveKeyfile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("keyfile mode = %04o, want 0600", info.Mode().Perm())
	}

	// Second save without force must fail.
	if err := SaveKeyfile(path, in, false); err == nil {
		t.Fatal("expected error overwriting keyfile without force")
	}

	// Save with force succeeds atomically and preserves 0600.
	in.Salt = "updated-salt"
	if err := SaveKeyfile(path, in, true); err != nil {
		t.Fatalf("SaveKeyfile force: %v", err)
	}

	loaded, insecure, err := LoadKeyfile(path)
	if err != nil {
		t.Fatalf("LoadKeyfile: %v", err)
	}
	if insecure {
		t.Fatal("expected insecurePerms=false for 0600 file")
	}
	if loaded.Password != in.Password || loaded.Salt != "updated-salt" || loaded.MagicHex == nil || *loaded.MagicHex != "deadbeef" || loaded.DirNameEncryption == nil || *loaded.DirNameEncryption {
		t.Fatalf("loaded keyfile mismatch: %+v", loaded)
	}
	magic, err := loaded.Magic()
	if err != nil || !magic.IsCustom() || string(magic.Bytes()) != "\xde\xad\xbe\xef" {
		t.Fatalf("Magic = (%+v, %v)", magic, err)
	}

	// 0-byte magic ("magic_hex": "") round-trips explicitly and is NOT omitted on save.
	zeroPath := filepath.Join(dir, "zero-magic.key")
	if err := SaveKeyfile(zeroPath, &Keyfile{Password: "pw", MagicHex: new("")}, false); err != nil {
		t.Fatalf("SaveKeyfile zero magic: %v", err)
	}

	// Nil Keyfile guards do not panic.
	var nilKF *Keyfile
	if err := nilKF.Validate(); err == nil {
		t.Fatal("expected error from (*Keyfile)(nil).Validate()")
	}
	if m, err := nilKF.Magic(); err != nil || m.IsCustom() {
		t.Fatalf("(*Keyfile)(nil).Magic() = (%+v, %v), want zero default Magic", m, err)
	}
	if err := SaveKeyfile(filepath.Join(dir, "nil.key"), nil, false); err == nil {
		t.Fatal("expected SaveKeyfile(nil) to fail")
	}
	rawZero, err := os.ReadFile(zeroPath)
	if err != nil {
		t.Fatalf("ReadFile zero magic: %v", err)
	}
	if !strings.Contains(string(rawZero), `"magic_hex": ""`) {
		t.Fatalf("zero-magic keyfile omitted empty magic_hex: %s", rawZero)
	}
	loadedZero, _, err := LoadKeyfile(zeroPath)
	if err != nil {
		t.Fatalf("LoadKeyfile zero magic: %v", err)
	}
	if loadedZero.MagicHex == nil || *loadedZero.MagicHex != "" {
		t.Fatalf("loaded zero magic_hex = %v, want pointer to empty string", loadedZero.MagicHex)
	}
	zm, err := loadedZero.Magic()
	if err != nil || zm != crypt.NoMagic() {
		t.Fatalf("loadedZero.Magic() = (%+v, %v), want NoMagic()", zm, err)
	}

	// Omitted magic_hex and JSON null magic_hex both resolve to default magic (IsCustom() == false).
	defaultPath := filepath.Join(dir, "default-magic.key")
	if err := SaveKeyfile(defaultPath, &Keyfile{Password: "pw"}, false); err != nil {
		t.Fatalf("SaveKeyfile default magic: %v", err)
	}
	rawDef, _ := os.ReadFile(defaultPath)
	if strings.Contains(string(rawDef), "magic_hex") {
		t.Fatalf("default keyfile unexpectedly serialized magic_hex: %s", rawDef)
	}
	loadedDef, _, err := LoadKeyfile(defaultPath)
	if err != nil {
		t.Fatalf("LoadKeyfile default magic: %v", err)
	}
	if dm, err := loadedDef.Magic(); err != nil || dm.IsCustom() {
		t.Fatalf("omitted magic_hex resolved to (%+v, %v), want default", dm, err)
	}

	nullMagicPath := filepath.Join(dir, "null-magic.key")
	if err := os.WriteFile(nullMagicPath, []byte(`{"password":"pw","magic_hex":null}`), 0o600); err != nil {
		t.Fatalf("WriteFile null-magic: %v", err)
	}
	loadedNullMagic, _, err := LoadKeyfile(nullMagicPath)
	if err != nil {
		t.Fatalf("LoadKeyfile null-magic: %v", err)
	}
	if nm, err := loadedNullMagic.Magic(); err != nil || nm.IsCustom() {
		t.Fatalf("null magic_hex resolved to (%+v, %v), want default", nm, err)
	}

	// Broad permissions trigger insecurePerms=true.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	_, insecure, err = LoadKeyfile(path)
	if err != nil || !insecure {
		t.Fatalf("expected insecurePerms=true for 0644 file, got (%v, %v)", insecure, err)
	}

	// Unknown JSON field rejected.
	badPath := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(badPath, []byte(`{"password":"x","typo":1}`), 0o600); err != nil {
		t.Fatalf("WriteFile bad: %v", err)
	}
	if _, _, err := LoadKeyfile(badPath); err == nil {
		t.Fatal("expected error for unknown JSON field")
	}

	// 0x prefix in magic_hex rejected.
	badMagic := filepath.Join(dir, "badmagic.key")
	if err := os.WriteFile(badMagic, []byte(`{"password":"x","magic_hex":"0xdeadbeef"}`), 0o600); err != nil {
		t.Fatalf("WriteFile badmagic: %v", err)
	}
	if _, _, err := LoadKeyfile(badMagic); err == nil {
		t.Fatal("expected error for 0x-prefixed magic_hex")
	}

	// Trailing garbage rejected.
	trailing := filepath.Join(dir, "trailing.key")
	if err := os.WriteFile(trailing, []byte(`{"password":"x"}{"extra":1}`), 0o600); err != nil {
		t.Fatalf("WriteFile trailing: %v", err)
	}
	if _, _, err := LoadKeyfile(trailing); err == nil {
		t.Fatal("expected error for trailing JSON data")
	}

	// JSON null rejected.
	nullKey := filepath.Join(dir, "null.key")
	if err := os.WriteFile(nullKey, []byte("null\n"), 0o600); err != nil {
		t.Fatalf("WriteFile null: %v", err)
	}
	if _, _, err := LoadKeyfile(nullKey); err == nil {
		t.Fatal("expected error for JSON null keyfile")
	}

	// Traversal suffix rejected.
	badSuffix := filepath.Join(dir, "badsuffix.key")
	if err := os.WriteFile(badSuffix, []byte(`{"password":"x","suffix":"./../../evil"}`), 0o600); err != nil {
		t.Fatalf("WriteFile badsuffix: %v", err)
	}
	if _, _, err := LoadKeyfile(badSuffix); err == nil {
		t.Fatal("expected error for path-traversal suffix in keyfile")
	}

	// SaveKeyfile with force=true refuses to replace a directory or symlink to directory.
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := SaveKeyfile(subDir, in, true); err == nil {
		t.Fatal("expected SaveKeyfile(force=true) to reject directory target")
	}
	dirLink := filepath.Join(dir, "dirlink")
	if err := os.Symlink(subDir, dirLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := SaveKeyfile(dirLink, in, true); err == nil {
		t.Fatal("expected SaveKeyfile(force=true) to reject symlink pointing to directory")
	}

	// Oversized keyfile (>1 MiB) fails explicitly instead of truncating.
	bigKey := filepath.Join(dir, "big.key")
	bigPayload := append([]byte(`{"password":"x"}`), make([]byte, maxKeyfileSize)...)
	for i := len(`{"password":"x"}`); i < len(bigPayload); i++ {
		bigPayload[i] = ' '
	}
	bigPayload = append(bigPayload, []byte(`{"trailing":1}`)...)
	if err := os.WriteFile(bigKey, bigPayload, 0o600); err != nil {
		t.Fatalf("WriteFile big: %v", err)
	}
	if _, _, err := LoadKeyfile(bigKey); err == nil {
		t.Fatal("expected LoadKeyfile to reject >1 MiB file")
	}
}

func TestParseINIEmptySectionDoesNotMutatePrevious(t *testing.T) {
	obsPass, _ := obscure.Obscure("good-pass")
	obsEvil, _ := obscure.Obscure("evil-pass")
	ini := "[vault]\ntype = crypt\npassword = " + obsPass + "\n[]\npassword = " + obsEvil + "\n"
	cfg, err := ParseRemote([]byte(ini), "vault", nil)
	if err != nil {
		t.Fatalf("ParseRemote: %v", err)
	}
	if cfg.Password != "good-pass" {
		t.Fatalf("empty [] section leaked into previous section: got %q", cfg.Password)
	}
}

func TestRcloneV0PaddedPasswordInterop(t *testing.T) {
	rcloneBin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not installed; skipping live V0 interop test")
	}

	const (
		paddedPassNFKC = "  \ufb01-padded  "
		paddedPass     = "  fi-padded  "
	)
	runRclone := func(confPath, configPass string, extraArgs ...string) ([]byte, error) {
		args := append([]string{"--config", confPath, "--ask-password=false"}, extraArgs...)
		cmd := exec.Command(rcloneBin, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "RCLONE_") {
				env = append(env, kv)
			}
		}
		env = append(env, "RCLONE_CONFIG_PASS="+configPass)
		cmd.Env = env
		return cmd.CombinedOutput()
	}

	obsPass, err := obscure.Obscure("data-secret-1")
	if err != nil {
		t.Fatalf("Obscure: %v", err)
	}

	// 1. rcrypt -> rclone: EncryptConfig with NFKC + padded password must decrypt in real rclone.
	confPath := filepath.Join(t.TempDir(), "rclone.conf")
	plainINI := "[vault1]\ntype = crypt\nremote = /tmp\npassword = " + obsPass + "\n"
	enc, err := EncryptConfig([]byte(plainINI), paddedPassNFKC)
	if err != nil {
		t.Fatalf("EncryptConfig: %v", err)
	}
	if err := os.WriteFile(confPath, enc, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	out, err := runRclone(confPath, paddedPass, "config", "show", "vault1")
	if err != nil {
		t.Fatalf("rclone config show with padded password failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "[vault1]") {
		t.Fatalf("unexpected rclone config show output:\n%s", out)
	}

	// Trimmed password must fail in real rclone.
	if badOut, err := runRclone(confPath, strings.TrimSpace(paddedPass), "config", "show", "vault1"); err == nil {
		t.Fatalf("rclone unexpectedly accepted trimmed password:\n%s", badOut)
	}

	// 2. rclone -> rcrypt: have rclone rewrite and re-encrypt the config file with a second remote,
	// then verify rcrypt decrypts the rclone-written V0 file under the exact padded password.
	if createOut, err := runRclone(confPath, paddedPass, "config", "create", "vault2", "crypt", "remote=/tmp", "password=data-secret-2"); err != nil {
		t.Fatalf("rclone config create failed: %v\n%s", err, createOut)
	}

	cfg, err := LoadRemote(confPath, "vault2", func() (string, error) { return paddedPassNFKC, nil })
	if err != nil {
		t.Fatalf("LoadRemote on rclone-encrypted config failed: %v", err)
	}
	if cfg.Password != "data-secret-2" {
		t.Fatalf("LoadRemote vault2 password = %q, want %q", cfg.Password, "data-secret-2")
	}
	if _, err := LoadRemote(confPath, "vault2", func() (string, error) { return strings.TrimSpace(paddedPass), nil }); !errors.Is(err, ErrConfigDecryptFailed) {
		t.Fatalf("LoadRemote trimmed password err = %v, want ErrConfigDecryptFailed", err)
	}
}
