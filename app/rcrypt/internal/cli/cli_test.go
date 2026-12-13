package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/obscure"
	"github.com/MagicNeko-Project/rcrypt/internal/rcloneconf"
)

type testHarness struct {
	app     *App
	stdin   *bytes.Buffer
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	env     map[string]string
	prompts []string
}

func newHarness(env map[string]string, passwords ...string) *testHarness {
	h := &testHarness{
		stdin:  &bytes.Buffer{},
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		env:    env,
	}
	idx := 0
	h.app = &App{
		Stdin:   h.stdin,
		Stdout:  h.stdout,
		Stderr:  h.stderr,
		Version: "1.0.0-test",
		LookupEnv: func(k string) (string, bool) {
			if h.env == nil {
				return "", false
			}
			v, ok := h.env[k]
			return v, ok
		},
		ReadPassword: func(ctx context.Context, prompt string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			h.prompts = append(h.prompts, prompt)
			if idx >= len(passwords) {
				return "", nil
			}
			p := passwords[idx]
			idx++
			return p, nil
		},
	}
	return h
}

func TestHelpVersionAndUnknownCommand(t *testing.T) {
	h := newHarness(nil)
	if code := h.app.Run(context.Background(), []string{"--version"}); code != exitOK {
		t.Fatalf("--version exit = %d, want 0", code)
	}
	if !strings.Contains(h.stdout.String(), "rcrypt 1.0.0-test") {
		t.Fatalf("unexpected version output: %q", h.stdout.String())
	}

	for _, args := range [][]string{
		{"--help"},
		{"enc", "--help"},
		{"dec", "--help"},
		{"name", "--help"},
		{"inspect", "--help"},
		{"keygen", "--help"},
	} {
		hh := newHarness(nil)
		if code := hh.app.Run(context.Background(), args); code != exitOK {
			t.Fatalf("%v exit = %d, want 0 (stderr=%s)", args, code, hh.stderr.String())
		}
		if hh.stdout.Len() == 0 {
			t.Fatalf("%v produced empty help output", args)
		}
		if hh.stderr.Len() != 0 {
			t.Fatalf("%v leaked help output to stderr: %q", args, hh.stderr.String())
		}
	}

	hBad := newHarness(nil)
	if code := hBad.app.Run(context.Background(), []string{"bogus"}); code != exitUsage {
		t.Fatalf("unknown command exit = %d, want %d", code, exitUsage)
	}
}

func TestPipeEncryptDecryptCustomMagicAndPrecedence(t *testing.T) {
	plain := bytes.Repeat([]byte("hello rclone crypt stream!\n"), 4000)

	// Encrypt via stdin -> stdout with custom magic via --magic.
	hEnc := newHarness(map[string]string{
		"RCRYPT_PASSWORD": "pipe-password",
		"RCRYPT_SALT":     "pipe-salt",
	})
	hEnc.stdin.Write(plain)
	if code := hEnc.app.Run(context.Background(), []string{"enc", "--magic", "MYMAG1C!"}); code != exitOK {
		t.Fatalf("enc exit=%d stderr=%s", code, hEnc.stderr.String())
	}
	ct := bytes.Clone(hEnc.stdout.Bytes())
	if !bytes.HasPrefix(ct, []byte("MYMAG1C!")) {
		t.Fatalf("ciphertext missing custom magic prefix")
	}

	// Decrypt with default magic fails.
	hWrongMagic := newHarness(map[string]string{
		"RCRYPT_PASSWORD": "pipe-password",
		"RCRYPT_SALT":     "pipe-salt",
	})
	hWrongMagic.stdin.Write(ct)
	if code := hWrongMagic.app.Run(context.Background(), []string{"dec"}); code == exitOK {
		t.Fatal("expected decrypt to fail with mismatched magic")
	}

	// Decrypt with RCRYPT_MAGIC_HEX succeeds.
	hDec := newHarness(map[string]string{
		"RCRYPT_PASSWORD":  "pipe-password",
		"RCRYPT_SALT":      "pipe-salt",
		"RCRYPT_MAGIC_HEX": "4d594d4147314321", // "MYMAG1C!"
	})
	hDec.stdin.Write(ct)
	if code := hDec.app.Run(context.Background(), []string{"dec"}); code != exitOK {
		t.Fatalf("dec exit=%d stderr=%s", code, hDec.stderr.String())
	}
	if !bytes.Equal(hDec.stdout.Bytes(), plain) {
		t.Fatal("decrypted bytes mismatch")
	}

	// CLI --magic overrides env RCRYPT_MAGIC_HEX.
	hOverride := newHarness(map[string]string{
		"RCRYPT_PASSWORD":  "pipe-password",
		"RCRYPT_SALT":      "pipe-salt",
		"RCRYPT_MAGIC_HEX": "deadbeef",
	})
	hOverride.stdin.Write(ct)
	if code := hOverride.app.Run(context.Background(), []string{"dec", "--magic", "MYMAG1C!"}); code != exitOK {
		t.Fatalf("CLI magic override failed: exit=%d stderr=%s", code, hOverride.stderr.String())
	}

	// Mutual exclusion: --magic and --magic-hex.
	hMutex := newHarness(map[string]string{"RCRYPT_PASSWORD": "p"})
	if code := hMutex.app.Run(context.Background(), []string{"enc", "--magic", "abc", "--magic-hex", "616263"}); code == exitOK {
		t.Fatal("expected error when both --magic and --magic-hex are given")
	}
}

func TestEmptyPasswordSupportedWithVisibleWarning(t *testing.T) {
	// Case 1: explicit RCRYPT_PASSWORD="" -> no prompt, succeeds with visible warning.
	hEnc := newHarness(map[string]string{"RCRYPT_PASSWORD": ""})
	hEnc.stdin.WriteString("empty-password-payload")
	if code := hEnc.app.Run(context.Background(), []string{"enc"}); code != exitOK {
		t.Fatalf("empty env password enc failed: exit=%d stderr=%s", code, hEnc.stderr.String())
	}
	if len(hEnc.prompts) != 0 {
		t.Fatalf("expected no TTY prompt when RCRYPT_PASSWORD='' is set, got %v", hEnc.prompts)
	}
	if !strings.Contains(hEnc.stderr.String(), "WARNING: using an empty password") {
		t.Fatalf("missing visible empty-password warning on stderr: %q", hEnc.stderr.String())
	}

	// Case 2: interactive Enter (empty password) on encrypt -> does not ask for confirmation twice, warns visibly.
	hPromptEnc := newHarness(nil, "")
	hPromptEnc.stdin.WriteString("hello")
	if code := hPromptEnc.app.Run(context.Background(), []string{"enc", "--no-salt"}); code != exitOK {
		t.Fatalf("empty interactive password enc failed: exit=%d stderr=%s", code, hPromptEnc.stderr.String())
	}
	if len(hPromptEnc.prompts) != 1 {
		t.Fatalf("expected single prompt (no double confirm for empty password), got %v", hPromptEnc.prompts)
	}
	if !strings.Contains(hPromptEnc.stderr.String(), "WARNING: using an empty password") {
		t.Fatalf("missing visible empty-password warning: %q", hPromptEnc.stderr.String())
	}

	// Decrypt matches.
	hDec := newHarness(map[string]string{"RCRYPT_PASSWORD": ""})
	hDec.stdin.Write(hEnc.stdout.Bytes())
	if code := hDec.app.Run(context.Background(), []string{"dec"}); code != exitOK {
		t.Fatalf("empty password dec failed: exit=%d stderr=%s", code, hDec.stderr.String())
	}
	if hDec.stdout.String() != "empty-password-payload" {
		t.Fatalf("got %q, want %q", hDec.stdout.String(), "empty-password-payload")
	}
}

func TestInteractivePromptConfirmAndObscured(t *testing.T) {
	// Mismatched confirmation fails cleanly.
	hMismatch := newHarness(nil, "pw1", "pw2")
	hMismatch.stdin.WriteString("data")
	if code := hMismatch.app.Run(context.Background(), []string{"enc", "--no-salt"}); code == exitOK {
		t.Fatal("expected password confirmation mismatch error")
	}

	// Obscured env credentials round-trip.
	obsPass, _ := obscure.Obscure("secret-pw")
	obsSalt, _ := obscure.Obscure("secret-salt")
	hEnc := newHarness(map[string]string{
		"RCRYPT_PASSWORD": obsPass,
		"RCRYPT_SALT":     obsSalt,
	})
	hEnc.stdin.WriteString("obscured test")
	if code := hEnc.app.Run(context.Background(), []string{"enc", "--obscured"}); code != exitOK {
		t.Fatalf("enc --obscured failed: %s", hEnc.stderr.String())
	}

	hDec := newHarness(map[string]string{
		"RCRYPT_PASSWORD": "secret-pw",
		"RCRYPT_SALT":     "secret-salt",
	})
	hDec.stdin.Write(hEnc.stdout.Bytes())
	if code := hDec.app.Run(context.Background(), []string{"dec"}); code != exitOK {
		t.Fatalf("dec plaintext cred failed: %s", hDec.stderr.String())
	}
	if hDec.stdout.String() != "obscured test" {
		t.Fatalf("got %q", hDec.stdout.String())
	}
}

func TestFileOperationsAtomicOverwriteRangeAndTransformName(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "report.pdf")
	plain := make([]byte, crypt.BlockDataSize+500)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	if err := os.WriteFile(srcPath, plain, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := map[string]string{"RCRYPT_PASSWORD": "file-pw", "RCRYPT_SALT": "file-salt"}

	// Encrypt with -N writes encrypted filename beside input.
	hEnc := newHarness(env)
	if code := hEnc.app.Run(context.Background(), []string{"enc", "-N", srcPath}); code != exitOK {
		t.Fatalf("enc -N failed: exit=%d stderr=%s", code, hEnc.stderr.String())
	}
	c, _ := crypt.NewCipher(crypt.Options{Password: "file-pw", Salt: "file-salt"})
	encBase, _ := c.EncryptFileName("report.pdf")
	encPath := filepath.Join(dir, encBase)
	if _, err := os.Stat(encPath); err != nil {
		t.Fatalf("encrypted output missing at %q: %v", encPath, err)
	}

	// Without --force, decrypt -N refuses to overwrite existing report.pdf.
	hDecNoForce := newHarness(env)
	if code := hDecNoForce.app.Run(context.Background(), []string{"dec", "-N", encPath}); code == exitOK {
		t.Fatal("expected dec -N without --force to fail when output exists")
	}

	// Remove report.pdf, then dec -N restores it.
	_ = os.Remove(srcPath)
	hDec := newHarness(env)
	if code := hDec.app.Run(context.Background(), []string{"dec", "-N", encPath}); code != exitOK {
		t.Fatalf("dec -N failed: exit=%d stderr=%s", code, hDec.stderr.String())
	}
	restored, err := os.ReadFile(srcPath)
	if err != nil || !bytes.Equal(restored, plain) {
		t.Fatalf("restored file mismatch: err=%v len=%d", err, len(restored))
	}

	// Range decryption crossing 64 KiB boundary.
	hRange := newHarness(env)
	if code := hRange.app.Run(context.Background(), []string{"dec", "--range", "65530-65545", encPath}); code != exitOK {
		t.Fatalf("dec --range failed: exit=%d stderr=%s", code, hRange.stderr.String())
	}
	if !bytes.Equal(hRange.stdout.Bytes(), plain[65530:65546]) {
		t.Fatalf("range output mismatch: got %d bytes", hRange.stdout.Len())
	}

	// Open-ended range to EOF.
	hTail := newHarness(env)
	if code := hTail.app.Run(context.Background(), []string{"dec", "--range", "65900-", encPath}); code != exitOK {
		t.Fatalf("dec --range open-ended failed: exit=%d stderr=%s", code, hTail.stderr.String())
	}
	if !bytes.Equal(hTail.stdout.Bytes(), plain[65900:]) {
		t.Fatalf("open-ended range mismatch")
	}

	// --range on stdin rejected.
	hRangeStdin := newHarness(env)
	if code := hRangeStdin.app.Run(context.Background(), []string{"dec", "--range", "0-10"}); code != exitUsage {
		t.Fatalf("--range on stdin exit = %d, want %d", code, exitUsage)
	}

	// Path traversal in decrypted filename rejected by dec -N.
	evilBase, _ := c.EncryptFileName("..")
	evilPath := filepath.Join(dir, evilBase)
	ctBytes, _ := os.ReadFile(encPath)
	if err := os.WriteFile(evilPath, ctBytes, 0o600); err != nil {
		t.Fatalf("WriteFile evil: %v", err)
	}
	hEvil := newHarness(env)
	if code := hEvil.app.Run(context.Background(), []string{"dec", "-N", evilPath}); code == exitOK {
		t.Fatal("expected dec -N to reject '..' decrypted filename")
	}

	// Failed overwrite with --force preserves existing destination and leaves no temp file.
	sentinel := []byte("do-not-clobber")
	outPath := filepath.Join(dir, "keep.dat")
	if err := os.WriteFile(outPath, sentinel, 0o600); err != nil {
		t.Fatalf("WriteFile sentinel: %v", err)
	}
	hBadPass := newHarness(map[string]string{"RCRYPT_PASSWORD": "wrong-pw"})
	if code := hBadPass.app.Run(context.Background(), []string{"dec", "-f", "-o", outPath, encPath}); code == exitOK {
		t.Fatal("expected wrong password decrypt to fail")
	}
	kept, _ := os.ReadFile(outPath)
	if !bytes.Equal(kept, sentinel) {
		t.Fatalf("failed decrypt clobbered existing destination: got %q", kept)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".rcrypt-tmp-") {
			t.Fatalf("leaked temp file: %s", e.Name())
		}
	}

	// Non-regular destination (/dev/null) streams directly without rename error.
	hNull := newHarness(env)
	if code := hNull.app.Run(context.Background(), []string{"dec", "-o", "/dev/null", encPath}); code != exitOK {
		t.Fatalf("dec -o /dev/null failed: exit=%d stderr=%s", code, hNull.stderr.String())
	}

	// In-place overwrite with --force succeeds cleanly.
	inPlace := filepath.Join(dir, "inplace.bin")
	if err := os.WriteFile(inPlace, ctBytes, 0o600); err != nil {
		t.Fatalf("WriteFile inplace: %v", err)
	}
	hInPlace := newHarness(env)
	if code := hInPlace.app.Run(context.Background(), []string{"dec", "-f", "-o", inPlace, inPlace}); code != exitOK {
		t.Fatalf("in-place decrypt failed: exit=%d stderr=%s", code, hInPlace.stderr.String())
	}
	inPlaceOut, _ := os.ReadFile(inPlace)
	if !bytes.Equal(inPlaceOut, plain) {
		t.Fatal("in-place decrypted content mismatch")
	}
}

func TestNameInspectKeygenAndRcloneConfEndToEnd(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "custom.key")

	// 1. Keygen -o creates 0600 keyfile with custom magic and keeps stdout empty.
	hKg := newHarness(nil)
	if code := hKg.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--magic-hex", "cafebabe", "-o", keyPath}); code != exitOK {
		t.Fatalf("keygen -o failed: exit=%d stderr=%s", code, hKg.stderr.String())
	}
	if hKg.stdout.Len() != 0 {
		t.Fatalf("keygen -o leaked output to stdout: %q", hKg.stdout.String())
	}
	info, err := os.Stat(keyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("keyfile perms = %v (err=%v), want 0600", info.Mode().Perm(), err)
	}

	// 2. Encrypt & decrypt using -k keyfile (inherits custom magic).
	dataPath := filepath.Join(dir, "sample.txt")
	encPath := filepath.Join(dir, "sample.enc")
	if err := os.WriteFile(dataPath, []byte("keyfile-protected-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	hEnc := newHarness(nil)
	if code := hEnc.app.Run(context.Background(), []string{"enc", "-k", keyPath, "-o", encPath, dataPath}); code != exitOK {
		t.Fatalf("enc -k failed: %s", hEnc.stderr.String())
	}

	// 3. Inspect with -k keyfile (JSON and text) succeeds; inspect with default magic returns exit 1.
	hInspJSON := newHarness(nil)
	if code := hInspJSON.app.Run(context.Background(), []string{"inspect", "--json", "-k", keyPath, encPath}); code != exitOK {
		t.Fatalf("inspect --json -k failed: exit=%d stderr=%s", code, hInspJSON.stderr.String())
	}
	var res crypt.InspectResult
	if err := json.Unmarshal(hInspJSON.stdout.Bytes(), &res); err != nil {
		t.Fatalf("json.Unmarshal inspect: %v", err)
	}
	if !res.Valid || !res.MagicMatch || res.ExpectedMagicHex != "cafebabe" || res.DecryptedSize == nil || *res.DecryptedSize != 25 {
		t.Fatalf("unexpected inspect JSON: %+v", res)
	}

	hInspBad := newHarness(nil)
	if code := hInspBad.app.Run(context.Background(), []string{"inspect", encPath}); code != exitErr {
		t.Fatalf("inspect mismatch exit = %d, want %d", code, exitErr)
	}

	// 4. Name enc/dec with -k keyfile.
	hNameEnc := newHarness(nil)
	if code := hNameEnc.app.Run(context.Background(), []string{"name", "enc", "-k", keyPath, "docs/secret.txt"}); code != exitOK {
		t.Fatalf("name enc failed: %s", hNameEnc.stderr.String())
	}
	encName := strings.TrimSpace(hNameEnc.stdout.String())

	hNameDec := newHarness(nil)
	if code := hNameDec.app.Run(context.Background(), []string{"name", "dec", "-k", keyPath, encName}); code != exitOK {
		t.Fatalf("name dec failed: %s", hNameDec.stderr.String())
	}
	if strings.TrimSpace(hNameDec.stdout.String()) != "docs/secret.txt" {
		t.Fatalf("name dec got %q, want docs/secret.txt", hNameDec.stdout.String())
	}

	// 5. Keygen --format rclone produces valid INI; encrypt it as RCLONE_ENCRYPT_V0 and use via --remote.
	hKgINI := newHarness(nil)
	if code := hKgINI.app.Run(context.Background(), []string{"keygen", "--format", "rclone", "--name", "gdrive-crypt"}); code != exitOK {
		t.Fatalf("keygen --format rclone failed: %s", hKgINI.stderr.String())
	}
	encConf, err := rcloneconf.EncryptConfig(hKgINI.stdout.Bytes(), "  master-conf-pass  ")
	if err != nil {
		t.Fatalf("EncryptConfig: %v", err)
	}
	confPath := filepath.Join(dir, "rclone.conf")
	if err := os.WriteFile(confPath, encConf, 0o600); err != nil {
		t.Fatalf("WriteFile rclone.conf: %v", err)
	}

	// Trimmed config password must fail; exact whitespace-padded RCLONE_CONFIG_PASS succeeds.
	hRemoteTrim := newHarness(map[string]string{"RCLONE_CONFIG_PASS": "master-conf-pass"})
	if code := hRemoteTrim.app.Run(context.Background(), []string{"enc", "-r", "gdrive-crypt:", "-c", confPath}); code == exitOK {
		t.Fatal("expected trimmed RCLONE_CONFIG_PASS to fail decryption")
	}

	hRemoteEnc := newHarness(map[string]string{"RCLONE_CONFIG_PASS": "  master-conf-pass  "})
	hRemoteEnc.stdin.WriteString("from encrypted rclone.conf")
	if code := hRemoteEnc.app.Run(context.Background(), []string{"enc", "-r", "gdrive-crypt:", "-c", confPath}); code != exitOK {
		t.Fatalf("enc --remote failed: exit=%d stderr=%s", code, hRemoteEnc.stderr.String())
	}

	// Decrypt prompting for config password (RCLONE_CONFIG_PASS unset).
	hRemoteDec := newHarness(nil, "  master-conf-pass  ")
	hRemoteDec.stdin.Write(hRemoteEnc.stdout.Bytes())
	if code := hRemoteDec.app.Run(context.Background(), []string{"dec", "-r", "gdrive-crypt", "-c", confPath}); code != exitOK {
		t.Fatalf("dec --remote failed: exit=%d stderr=%s", code, hRemoteDec.stderr.String())
	}
	if hRemoteDec.stdout.String() != "from encrypted rclone.conf" {
		t.Fatalf("remote decrypt got %q", hRemoteDec.stdout.String())
	}

	// Crypt remote missing password in rclone.conf must fail closed without writing output.
	noPassConf := filepath.Join(dir, "nopass.conf")
	if err := os.WriteFile(noPassConf, []byte("[nopass]\ntype = crypt\nremote = /tmp\n"), 0o600); err != nil {
		t.Fatalf("WriteFile nopass.conf: %v", err)
	}
	hNoPass := newHarness(nil)
	hNoPass.stdin.WriteString("secret")
	if code := hNoPass.app.Run(context.Background(), []string{"enc", "-r", "nopass", "-c", noPassConf}); code == exitOK {
		t.Fatal("expected enc --remote with omitted password to fail")
	}
	if hNoPass.stdout.Len() != 0 {
		t.Fatalf("omitted-password remote unexpectedly wrote %d bytes to stdout", hNoPass.stdout.Len())
	}

	// 6. Keygen text / env / json formats.
	for _, fmtName := range []string{"text", "env", "json"} {
		hf := newHarness(nil)
		if code := hf.app.Run(context.Background(), []string{"keygen", "--format", fmtName, "--magic", "ABC!"}); code != exitOK {
			t.Fatalf("keygen --format %s failed: %s", fmtName, hf.stderr.String())
		}
		if hf.stdout.Len() == 0 {
			t.Fatalf("keygen --format %s produced empty output", fmtName)
		}
	}
}

func TestCLIHardeningRegressions(t *testing.T) {
	dir := t.TempDir()
	srcFile := filepath.Join(dir, "in.txt")
	if err := os.WriteFile(srcFile, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	env := map[string]string{"RCRYPT_PASSWORD": "pw"}

	// Interactive empty password skips both confirm and unused salt prompts.
	hEmpty := newHarness(nil, "")
	hEmpty.stdin.WriteString("data")
	if code := hEmpty.app.Run(context.Background(), []string{"enc"}); code != exitOK {
		t.Fatalf("interactive empty password enc failed: %s", hEmpty.stderr.String())
	}
	if len(hEmpty.prompts) != 1 {
		t.Fatalf("expected 1 prompt for empty password without --no-salt, got %v", hEmpty.prompts)
	}

	// Explicit empty --range "" and -o "" fail with exitUsage (2).
	if code := newHarness(env).app.Run(context.Background(), []string{"dec", "--range", "", srcFile}); code != exitUsage {
		t.Fatalf("empty --range exit = %d, want %d", code, exitUsage)
	}
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-o", "", srcFile}); code != exitUsage {
		t.Fatalf("empty -o exit = %d, want %d", code, exitUsage)
	}

	// Keygen --format rclone + --magic-hex rejected with exitUsage; --format JSON -o works.
	if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--format", "rclone", "--magic-hex", "cafebabe"}); code != exitUsage {
		t.Fatalf("keygen rclone+magic exit = %d, want %d", code, exitUsage)
	}
	upperJSONKey := filepath.Join(dir, "upper.key")
	if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--format", "JSON", "-o", upperJSONKey}); code != exitOK {
		t.Fatalf("keygen --format JSON -o exit = %d, want 0", code)
	}

	// Dangling symlink output rejected without --force.
	dangling := filepath.Join(dir, "dangling.enc")
	if err := os.Symlink(filepath.Join(dir, "nonexistent-target"), dangling); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-o", dangling, srcFile}); code == exitOK {
		t.Fatal("expected enc without --force to refuse clobbering dangling symlink")
	}

	// Directory input and output rejected before writing anything.
	hDirIn := newHarness(env)
	if code := hDirIn.app.Run(context.Background(), []string{"enc", dir}); code == exitOK || hDirIn.stdout.Len() != 0 {
		t.Fatalf("dir input: code=%d stdoutLen=%d", code, hDirIn.stdout.Len())
	}
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-o", dir, srcFile}); code == exitOK {
		t.Fatal("expected dir output to fail")
	}

	// Crafted suffix with path separator rejected on enc -N.
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-N", "--name-enc", "off", "--suffix", "./../../evil", srcFile}); code != exitUsage {
		t.Fatalf("bad suffix exit = %d, want %d", code, exitUsage)
	}

	// name subcommand does not break on invalid RCRYPT_MAGIC_HEX env var.
	hName := newHarness(map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_MAGIC_HEX": "zzzz"})
	if code := hName.app.Run(context.Background(), []string{"name", "enc", "hello.txt"}); code != exitOK {
		t.Fatalf("name enc with invalid RCRYPT_MAGIC_HEX failed: %s", hName.stderr.String())
	}

	// Canceled context aborts cleanly before prompting.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hCanceled := newHarness(nil, "pw")
	if code := hCanceled.app.Run(ctx, []string{"enc"}); code == exitOK {
		t.Fatal("expected canceled context to fail")
	}
	if len(hCanceled.prompts) != 0 {
		t.Fatalf("canceled context should not prompt, got %v", hCanceled.prompts)
	}

	// Explicit empty positional arg and empty -r/-k/-c flags fail with exitUsage (2).
	for _, args := range [][]string{
		{"enc", ""},
		{"dec", ""},
		{"inspect", ""},
		{"enc", "-r", "", srcFile},
		{"enc", "-k", "", srcFile},
		{"enc", "-r", "myremote", "-c", "", srcFile},
		{"inspect", "-k", "", srcFile},
	} {
		if code := newHarness(env).app.Run(context.Background(), args); code != exitUsage {
			t.Fatalf("%v exit = %d, want %d", args, code, exitUsage)
		}
	}

	// Keygen --format rclone rejects INI-injection characters in --name.
	for _, badName := range []string{"", ":", "a]\n[evil", "foo]bar", "a=b", "a::"} {
		if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--format", "rclone", "--name", badName}); code != exitUsage {
			t.Fatalf("keygen --name %q exit = %d, want %d", badName, code, exitUsage)
		}
	}

	// enc -N with --name-enc=off --suffix=none refuses same-name output.
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-N", "--name-enc", "off", "--suffix", "none", srcFile}); code == exitOK {
		t.Fatal("expected enc -N with identical output name to fail")
	}

	// dec -N where decrypted basename is "-" in CWD writes file "./-", NOT stdout.
	subDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(subDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	if err := os.WriteFile(filepath.Join(subDir, "-"), []byte("dash-file-body"), 0o600); err != nil {
		t.Fatalf("WriteFile '-': %v", err)
	}
	if code := newHarness(env).app.Run(context.Background(), []string{"enc", "-N", "./-"}); code != exitOK {
		t.Fatal("enc -N ./- failed")
	}
	c, _ := crypt.NewCipher(crypt.Options{Password: "pw"})
	encDashBase, _ := c.EncryptFileName("-")
	_ = os.Remove(filepath.Join(subDir, "-"))

	hDecDash := newHarness(env)
	if code := hDecDash.app.Run(context.Background(), []string{"dec", "-N", encDashBase}); code != exitOK {
		t.Fatalf("dec -N %q failed: %s", encDashBase, hDecDash.stderr.String())
	}
	if hDecDash.stdout.Len() != 0 {
		t.Fatalf("dec -N into basename '-' leaked to stdout: %q", hDecDash.stdout.String())
	}
	gotDash, err := os.ReadFile(filepath.Join(subDir, "-"))
	if err != nil || string(gotDash) != "dash-file-body" {
		t.Fatalf("restored '-' file = (%q, %v), want dash-file-body", gotDash, err)
	}
}

func TestZeroByteMagicCLI(t *testing.T) {
	dir := t.TempDir()
	plain := []byte("zero-magic-payload-0123456789")
	baseEnv := map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_SALT": "salt"}

	// 1. All 5 ways to specify 0-byte magic produce a 24-byte nonce-only header and interoperate.
	encWays := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"flag --no-magic", baseEnv, []string{"enc", "--no-magic"}},
		{"flag --magic empty", baseEnv, []string{"enc", "--magic", ""}},
		{"flag --magic-hex empty", baseEnv, []string{"enc", "--magic-hex", ""}},
		{"env RCRYPT_MAGIC empty", map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_SALT": "salt", "RCRYPT_MAGIC": ""}, []string{"enc"}},
		{"env RCRYPT_MAGIC_HEX empty", map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_SALT": "salt", "RCRYPT_MAGIC_HEX": ""}, []string{"enc"}},
	}

	var firstCT []byte
	wantCTLen := crypt.NonceSize + crypt.BlockOverhead + len(plain)
	for i, w := range encWays {
		hEnc := newHarness(w.env)
		hEnc.stdin.Write(plain)
		if code := hEnc.app.Run(context.Background(), w.args); code != exitOK {
			t.Fatalf("%s: enc failed: exit=%d stderr=%s", w.name, code, hEnc.stderr.String())
		}
		ct := hEnc.stdout.Bytes()
		if len(ct) != wantCTLen {
			t.Fatalf("%s: ct len = %d, want %d", w.name, len(ct), wantCTLen)
		}
		if i == 0 {
			firstCT = append([]byte(nil), ct...)
		}

		// Decrypt via --no-magic succeeds.
		hDec := newHarness(baseEnv)
		hDec.stdin.Write(ct)
		if code := hDec.app.Run(context.Background(), []string{"dec", "--no-magic"}); code != exitOK {
			t.Fatalf("%s: dec --no-magic failed: exit=%d stderr=%s", w.name, code, hDec.stderr.String())
		}
		if !bytes.Equal(hDec.stdout.Bytes(), plain) {
			t.Fatalf("%s: decrypted payload mismatch", w.name)
		}
	}

	// Default magic rejects 0-byte magic ciphertext.
	hDefDec := newHarness(baseEnv)
	hDefDec.stdin.Write(firstCT)
	if code := hDefDec.app.Run(context.Background(), []string{"dec"}); code == exitOK {
		t.Fatal("expected default-magic decrypt to fail on 0-byte magic ciphertext")
	}

	// --no-magic=false acts as a true no-op: falls through to default, env, or --magic, and does not block --format rclone.
	hNoOp := newHarness(baseEnv)
	hNoOp.stdin.Write(plain)
	if code := hNoOp.app.Run(context.Background(), []string{"enc", "--no-magic=false"}); code != exitOK {
		t.Fatalf("enc --no-magic=false failed: %s", hNoOp.stderr.String())
	}
	if !bytes.HasPrefix(hNoOp.stdout.Bytes(), crypt.DefaultMagic) {
		t.Fatal("enc --no-magic=false did not use DefaultMagic")
	}
	hNoOpEnv := newHarness(map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_SALT": "salt", "RCRYPT_MAGIC": "ENV!"})
	hNoOpEnv.stdin.Write(plain)
	if code := hNoOpEnv.app.Run(context.Background(), []string{"enc", "--no-magic=false"}); code != exitOK {
		t.Fatalf("enc --no-magic=false with env magic failed: %s", hNoOpEnv.stderr.String())
	}
	if !bytes.HasPrefix(hNoOpEnv.stdout.Bytes(), []byte("ENV!")) {
		t.Fatal("enc --no-magic=false did not fall through to RCRYPT_MAGIC")
	}
	hNoOpFlag := newHarness(baseEnv)
	hNoOpFlag.stdin.Write(plain)
	if code := hNoOpFlag.app.Run(context.Background(), []string{"enc", "--no-magic=false", "--magic", "FOO!"}); code != exitOK {
		t.Fatalf("enc --no-magic=false --magic FOO! failed: %s", hNoOpFlag.stderr.String())
	}
	if !bytes.HasPrefix(hNoOpFlag.stdout.Bytes(), []byte("FOO!")) {
		t.Fatal("enc --no-magic=false --magic FOO! did not use FOO!")
	}
	if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--format", "rclone", "--no-magic=false"}); code != exitOK {
		t.Fatalf("keygen --format rclone --no-magic=false exit = %d, want %d", code, exitOK)
	}

	// 2. 3-way mutual exclusion among --magic, --magic-hex, and --no-magic, plus env mutual exclusion.
	mutexCases := [][]string{
		{"enc", "--no-magic", "--magic", "abc"},
		{"enc", "--no-magic", "--magic", ""},
		{"enc", "--no-magic", "--magic-hex", "6162"},
		{"enc", "--no-magic", "--magic-hex", ""},
		{"enc", "--magic", "", "--magic-hex", ""},
	}
	for _, args := range mutexCases {
		if code := newHarness(baseEnv).app.Run(context.Background(), args); code != exitUsage {
			t.Fatalf("args %v exit = %d, want %d", args, code, exitUsage)
		}
	}
	hEnvMutex := newHarness(map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_MAGIC": "", "RCRYPT_MAGIC_HEX": ""})
	if code := hEnvMutex.app.Run(context.Background(), []string{"enc"}); code != exitUsage {
		t.Fatalf("empty RCRYPT_MAGIC + RCRYPT_MAGIC_HEX exit = %d, want %d", code, exitUsage)
	}

	// 3. Keygen --no-magic across -o keyfile, json, env, text, and rclone (rejected / env warning).
	zeroKeyPath := filepath.Join(dir, "zero.key")
	hKgFile := newHarness(nil)
	if code := hKgFile.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--no-magic", "-o", zeroKeyPath}); code != exitOK {
		t.Fatalf("keygen --no-magic -o failed: exit=%d stderr=%s", code, hKgFile.stderr.String())
	}
	rawKey, err := os.ReadFile(zeroKeyPath)
	if err != nil {
		t.Fatalf("ReadFile zero.key: %v", err)
	}
	if !strings.Contains(string(rawKey), `"magic_hex": ""`) {
		t.Fatalf("zero.key missing empty magic_hex: %s", rawKey)
	}

	// Keyfile with "magic_hex": "" works with enc, inspect, dec, and name.
	plainFile := filepath.Join(dir, "plain.bin")
	encFile := filepath.Join(dir, "enc.bin")
	decFile := filepath.Join(dir, "dec.bin")
	if err := os.WriteFile(plainFile, plain, 0o600); err != nil {
		t.Fatalf("WriteFile plain: %v", err)
	}
	if code := newHarness(nil).app.Run(context.Background(), []string{"enc", "-k", zeroKeyPath, plainFile, "-o", encFile}); code != exitOK {
		t.Fatal("enc with 0-byte magic keyfile failed")
	}
	ctFileBytes, err := os.ReadFile(encFile)
	if err != nil || len(ctFileBytes) != wantCTLen {
		t.Fatalf("encFile len = %d (err=%v), want %d", len(ctFileBytes), err, wantCTLen)
	}
	if code := newHarness(nil).app.Run(context.Background(), []string{"dec", "-k", zeroKeyPath, encFile, "-o", decFile}); code != exitOK {
		t.Fatal("dec with 0-byte magic keyfile failed")
	}
	gotDec, _ := os.ReadFile(decFile)
	if !bytes.Equal(gotDec, plain) {
		t.Fatalf("dec with 0-byte magic keyfile mismatch")
	}
	if code := newHarness(nil).app.Run(context.Background(), []string{"name", "enc", "-k", zeroKeyPath, "hello.txt"}); code != exitOK {
		t.Fatal("name enc with 0-byte magic keyfile failed")
	}

	// Bidirectional precedence:
	// (a) 0-byte magic keyfile overridden by CLI --magic and env RCRYPT_MAGIC.
	hOverCustom := newHarness(nil)
	hOverCustom.stdin.Write(plain)
	if code := hOverCustom.app.Run(context.Background(), []string{"enc", "-k", zeroKeyPath, "--magic", "OVR!"}); code != exitOK {
		t.Fatalf("CLI override of 0-byte keyfile failed: %s", hOverCustom.stderr.String())
	}
	if !bytes.HasPrefix(hOverCustom.stdout.Bytes(), []byte("OVR!")) {
		t.Fatal("CLI --magic did not override 0-byte magic keyfile")
	}
	hOverEnv := newHarness(map[string]string{"RCRYPT_MAGIC": "ENV!"})
	hOverEnv.stdin.Write(plain)
	if code := hOverEnv.app.Run(context.Background(), []string{"enc", "-k", zeroKeyPath}); code != exitOK {
		t.Fatalf("env override of 0-byte keyfile failed: %s", hOverEnv.stderr.String())
	}
	if !bytes.HasPrefix(hOverEnv.stdout.Bytes(), []byte("ENV!")) {
		t.Fatal("env RCRYPT_MAGIC did not override 0-byte magic keyfile")
	}

	// (b) Custom magic keyfile overridden by --no-magic and RCRYPT_MAGIC_HEX="".
	customKeyPath := filepath.Join(dir, "custom.key")
	if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--bits", "128", "--magic-hex", "deadbeef", "-o", customKeyPath}); code != exitOK {
		t.Fatal("keygen custom.key failed")
	}
	hOverZeroCLI := newHarness(nil)
	hOverZeroCLI.stdin.Write(plain)
	if code := hOverZeroCLI.app.Run(context.Background(), []string{"enc", "-k", customKeyPath, "--no-magic"}); code != exitOK {
		t.Fatalf("--no-magic override of custom keyfile failed: %s", hOverZeroCLI.stderr.String())
	}
	if hOverZeroCLI.stdout.Len() != wantCTLen {
		t.Fatalf("--no-magic override len = %d, want %d", hOverZeroCLI.stdout.Len(), wantCTLen)
	}
	hOverZeroEnv := newHarness(map[string]string{"RCRYPT_MAGIC_HEX": ""})
	hOverZeroEnv.stdin.Write(plain)
	if code := hOverZeroEnv.app.Run(context.Background(), []string{"enc", "-k", customKeyPath}); code != exitOK {
		t.Fatalf("RCRYPT_MAGIC_HEX='' override of custom keyfile failed: %s", hOverZeroEnv.stderr.String())
	}
	if hOverZeroEnv.stdout.Len() != wantCTLen {
		t.Fatalf("RCRYPT_MAGIC_HEX='' override len = %d, want %d", hOverZeroEnv.stdout.Len(), wantCTLen)
	}

	// Keygen formats with --no-magic.
	hKgJSON := newHarness(nil)
	if code := hKgJSON.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--no-magic", "--format", "json"}); code != exitOK {
		t.Fatalf("keygen --no-magic json failed: %s", hKgJSON.stderr.String())
	}
	if !strings.Contains(hKgJSON.stdout.String(), `"magic_hex": ""`) {
		t.Fatalf("keygen --no-magic json missing empty magic_hex: %s", hKgJSON.stdout.String())
	}

	hKgEnv := newHarness(nil)
	if code := hKgEnv.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--no-magic", "--format", "env"}); code != exitOK {
		t.Fatalf("keygen --no-magic env failed: %s", hKgEnv.stderr.String())
	}
	if !strings.Contains(hKgEnv.stdout.String(), `RCRYPT_MAGIC_HEX=""`) {
		t.Fatalf("keygen --no-magic env missing RCRYPT_MAGIC_HEX=\"\": %s", hKgEnv.stdout.String())
	}

	hKgText := newHarness(nil)
	if code := hKgText.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--no-magic", "--format", "text"}); code != exitOK {
		t.Fatalf("keygen --no-magic text failed: %s", hKgText.stderr.String())
	}
	if !strings.Contains(hKgText.stdout.String(), "Magic:              none (0 bytes)") {
		t.Fatalf("keygen --no-magic text unexpected: %s", hKgText.stdout.String())
	}

	if code := newHarness(nil).app.Run(context.Background(), []string{"keygen", "--format", "rclone", "--no-magic"}); code != exitUsage {
		t.Fatalf("keygen --format rclone --no-magic exit = %d, want %d", code, exitUsage)
	}
	hKgRcloneEnv := newHarness(map[string]string{"RCRYPT_MAGIC": ""})
	if code := hKgRcloneEnv.app.Run(context.Background(), []string{"keygen", "--bits", "128", "--format", "rclone"}); code != exitOK {
		t.Fatalf("keygen --format rclone with RCRYPT_MAGIC='' failed: %s", hKgRcloneEnv.stderr.String())
	}
	if !strings.Contains(hKgRcloneEnv.stderr.String(), "warning:") {
		t.Fatalf("expected stderr warning when RCRYPT_MAGIC='' is omitted from rclone format, got: %s", hKgRcloneEnv.stderr.String())
	}

	// 4. Inspect with --no-magic and -k zeroKeyPath (text and JSON), plus <24-byte failure.
	hInspText := newHarness(nil)
	if code := hInspText.app.Run(context.Background(), []string{"inspect", "-k", zeroKeyPath, encFile}); code != exitOK {
		t.Fatalf("inspect text failed: exit=%d stderr=%s", code, hInspText.stderr.String())
	}
	inspOut := hInspText.stdout.String()
	if !strings.Contains(inspOut, "Magic:          none (0 bytes)") || !strings.Contains(inspOut, "Header Size:    24 bytes") {
		t.Fatalf("inspect text unexpected:\n%s", inspOut)
	}
	if strings.Contains(inspOut, "Expected Magic:") || strings.Contains(inspOut, "Actual Magic:") || strings.Contains(inspOut, "Magic Match:") {
		t.Fatalf("inspect text should omit Magic Match/Expected Magic/Actual Magic for 0-byte magic:\n%s", inspOut)
	}

	hInspJSON := newHarness(nil)
	if code := hInspJSON.app.Run(context.Background(), []string{"inspect", "--no-magic", "--json", encFile}); code != exitOK {
		t.Fatalf("inspect json failed: exit=%d stderr=%s", code, hInspJSON.stderr.String())
	}
	var res crypt.InspectResult
	if err := json.Unmarshal(hInspJSON.stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal inspect json: %v", err)
	}
	if !res.Valid || res.MagicLength != 0 || res.HeaderSize != crypt.NonceSize || res.DecryptedSize == nil || *res.DecryptedSize != int64(len(plain)) {
		t.Fatalf("unexpected inspect json: %+v", res)
	}

	// Truncated (<24B) stream fails inspect --no-magic with exitErr and clean text output.
	hInspShort := newHarness(nil)
	hInspShort.stdin.Write(make([]byte, 10))
	if code := hInspShort.app.Run(context.Background(), []string{"inspect", "--no-magic"}); code != exitErr {
		t.Fatalf("inspect --no-magic on 10-byte stdin exit = %d, want %d", code, exitErr)
	}
	shortOut := hInspShort.stdout.String()
	if !strings.Contains(shortOut, "Status:         invalid") || !strings.Contains(shortOut, "Magic:          none (0 bytes)") || strings.Contains(shortOut, "Magic Match:") {
		t.Fatalf("inspect --no-magic short text unexpected:\n%s", shortOut)
	}
}
