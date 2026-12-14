package strategies

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

func getTarSSHJobConfig() *config.TarSSHConfig {
	return &config.TarSSHConfig{
		Target:          "/",
		SSHServer:       "user@host",
		OpenSSLType:     "aes-256-cbc",
		OpenSSLPassword: "supersecretpassword",
		FileName:        "test-{timestamp}.tar.zst",
	}
}

func decompressZstd(t *testing.T, compressed []byte) []byte {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("failed creating zstd reader: %v", err)
	}
	defer dec.Close()
	out, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("failed decompressing zstd stream: %v", err)
	}
	return out
}

func TestTarSSHPipeline_DataFlow(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
		_, err := process.Stdout.Write([]byte("original-data"))
		return err
	}

	mockFactory.CustomHandlers["openssl"] = func(process *MockProcess) error {
		if !slices.Contains(process.Args, "-pbkdf2") {
			return fmt.Errorf("missing -pbkdf2 in openssl args: %v", process.Args)
		}
		if !slices.Contains(process.Environment, "CATSTAR_SSL_PASS=supersecretpassword") {
			return fmt.Errorf("missing openssl password in env")
		}

		data, err := io.ReadAll(process.Stdin)
		if err != nil {
			return err
		}
		_, err = process.Stdout.Write(append(data, []byte("-encrypted")...))
		return err
	}

	var sshInputData []byte
	var sshInputMutex sync.Mutex
	mockFactory.CustomHandlers["ssh"] = func(process *MockProcess) error {
		data, err := io.ReadAll(process.Stdin)
		if err != nil {
			return err
		}
		sshInputMutex.Lock()
		sshInputData = data
		sshInputMutex.Unlock()
		return nil
	}

	jobConfig := getTarSSHJobConfig()
	mockClock := clock.NewMockClock(time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC))

	engine := NewTarSSHEngine("tar_job", jobConfig, discardLogger(), mockFactory, mockClock)

	err := engine.Execute(context.Background())
	if err != nil {
		t.Fatalf("pipeline execution failed: %v", err)
	}

	if len(mockFactory.Processes) != 3 {
		t.Fatalf("expected 3 processes (tar, openssl, ssh), got %d", len(mockFactory.Processes))
	}

	var tarProcess *MockProcess
	var opensslProcess *MockProcess
	var sshProcess *MockProcess

	for _, process := range mockFactory.Processes {
		if !process.started {
			t.Errorf("expected process %s to be started", process.Name)
		}
		if !process.waited {
			t.Errorf("expected process %s to be waited", process.Name)
		}

		if process.Name == "tar" {
			tarProcess = process
		}
		if process.Name == "openssl" {
			opensslProcess = process
		}
		if process.Name == "ssh" {
			sshProcess = process
		}
	}

	if tarProcess == nil {
		t.Fatalf("tar process was not created")
	}
	expectedTarArgs := []string{"-c", "--xattrs", "--acls", "--numeric-owner", "--one-file-system", "--", "/"}
	if !slices.Equal(tarProcess.Args, expectedTarArgs) {
		t.Fatalf("unexpected tar args: got %v, want %v", tarProcess.Args, expectedTarArgs)
	}

	if opensslProcess == nil {
		t.Fatalf("openssl process was not created")
	}
	if !slices.Contains(opensslProcess.Environment, "CATSTAR_SSL_PASS=supersecretpassword") {
		t.Fatalf("openssl process did not receive injected password in environment")
	}

	sshInputMutex.Lock()
	finalData := sshInputData
	sshInputMutex.Unlock()

	if !bytes.HasSuffix(finalData, []byte("-encrypted")) {
		t.Fatalf("expected ssh input to carry openssl marker suffix, got %d bytes", len(finalData))
	}
	decompressed := decompressZstd(t, bytes.TrimSuffix(finalData, []byte("-encrypted")))
	if string(decompressed) != "original-data" {
		t.Errorf("expected decompressed streaming data %q, got %q", "original-data", string(decompressed))
	}

	if sshProcess == nil {
		t.Fatalf("ssh process was not created")
	}
	expectedFileName := "test-2026-05-21_120000.tar.zst"
	expectedSSHCommand := fmt.Sprintf("cat > '%s'", expectedFileName)
	if !strings.Contains(sshProcess.FullCommand, expectedSSHCommand) {
		t.Errorf("expected ssh target filename to contain %q, got %q", expectedSSHCommand, sshProcess.FullCommand)
	}
}

func TestTarSSHPipeline_ExitStatusPolicy(t *testing.T) {
	testCases := []struct {
		name           string
		failingCommand string
		exitCode       int
		expectFailure  bool
	}{
		{name: "tar files changed while reading is a warning", failingCommand: "tar", exitCode: 1, expectFailure: false},
		{name: "tar fatal error fails the pipeline", failingCommand: "tar", exitCode: 2, expectFailure: true},
		{name: "openssl exit 1 fails the pipeline", failingCommand: "openssl", exitCode: 1, expectFailure: true},
		{name: "ssh exit 1 fails the pipeline", failingCommand: "ssh", exitCode: 1, expectFailure: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			mockFactory := NewMockCommandFactory()
			mockFactory.CustomHandlers[testCase.failingCommand] = func(process *MockProcess) error {
				if process.Stdin != nil {
					_, _ = io.Copy(io.Discard, process.Stdin)
				}
				return processExitError{code: testCase.exitCode}
			}

			mockClock := clock.NewMockClock(time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC))
			engine := NewTarSSHEngine("tar_job", getTarSSHJobConfig(), discardLogger(), mockFactory, mockClock)

			err := engine.Execute(context.Background())
			if testCase.expectFailure && err == nil {
				t.Fatalf("expected %s exit %d to fail the pipeline", testCase.failingCommand, testCase.exitCode)
			}
			if !testCase.expectFailure && err != nil {
				t.Fatalf("expected %s exit %d to succeed, got: %v", testCase.failingCommand, testCase.exitCode, err)
			}
		})
	}
}

func TestTarSSHPipeline_ContextCancellation(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	mockFactory.FailOnCreate = "ssh"

	jobConfig := getTarSSHJobConfig()
	mockClock := clock.NewMockClock(time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC))

	engine := NewTarSSHEngine("tar_job", jobConfig, discardLogger(), mockFactory, mockClock)

	err := engine.Execute(context.Background())
	if err == nil {
		t.Fatalf("expected pipeline to fail when ssh process fails to start")
	}

	if !strings.Contains(err.Error(), "ssh") {
		t.Errorf("expected error to originate from ssh process, got: %v", err)
	}
}

func TestTarSSHPipeline_ShellQuotesFileName(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	jobConfig := getTarSSHJobConfig()
	jobConfig.FileName = "x'; touch /tmp/pwned-B; echo '"

	mockClock := clock.NewMockClock(time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC))
	engine := NewTarSSHEngine("tar_inject", jobConfig, discardLogger(), mockFactory, mockClock)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("pipeline execution failed: %v", err)
	}

	var sshProcess *MockProcess
	for _, p := range mockFactory.Processes {
		if p.Name == "ssh" {
			sshProcess = p
			break
		}
	}
	if sshProcess == nil {
		t.Fatal("ssh process was not created")
	}

	expectedArgs := []string{
		"-T",
		"-o",
		"BatchMode=yes",
		"--",
		"user@host",
		`cat > 'x'\''; touch /tmp/pwned-B; echo '\'''`,
	}
	if !slices.Equal(sshProcess.Args, expectedArgs) {
		t.Fatalf("expected ssh args %v, got %v", expectedArgs, sshProcess.Args)
	}
}

func TestTarSSHPipeline_CustomTimestampFormatAndNewlineRejection(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	jobConfig := getTarSSHJobConfig()
	jobConfig.FileName = "/mnt/disk01/backup-{timestamp}.tar.zst"
	jobConfig.TimestampFormat = "20060102T150405Z"

	mockClock := clock.NewMockClock(time.Date(2026, 5, 21, 12, 34, 56, 0, time.UTC))
	engine := NewTarSSHEngine("tar_ts", jobConfig, discardLogger(), mockFactory, mockClock)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("pipeline execution failed: %v", err)
	}

	var sshProcess *MockProcess
	for _, p := range mockFactory.Processes {
		if p.Name == "ssh" {
			sshProcess = p
			break
		}
	}
	wantCmd := "cat > '/mnt/disk01/backup-20260521T123456Z.tar.zst'"
	if sshProcess == nil || sshProcess.Args[len(sshProcess.Args)-1] != wantCmd {
		t.Fatalf("expected ssh remote cmd %q, got %v", wantCmd, sshProcess.Args)
	}

	// Reject newline in filename.
	badCfg := getTarSSHJobConfig()
	badCfg.FileName = "/data/bad\nname.tar.zst"
	badEngine := NewTarSSHEngine("tar_nl", badCfg, discardLogger(), NewMockCommandFactory(), mockClock)
	if err := badEngine.Execute(context.Background()); err == nil {
		t.Fatal("expected error for newline in filename")
	}
}

func TestMain(m *testing.M) {
	switch os.Getenv("TAR_SSH_HELPER_MODE") {
	case "sink":
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "write_file":
		outPath := os.Getenv("TAR_SSH_HELPER_OUT")
		f, err := os.Create(outPath)
		if err != nil {
			os.Exit(1)
		}
		_, copyErr := io.Copy(f, os.Stdin)
		closeErr := f.Close()
		if copyErr != nil || closeErr != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "prefix_exit":
		_, _ = io.CopyN(io.Discard, os.Stdin, 1024)
		code, _ := strconv.Atoi(os.Getenv("TAR_SSH_HELPER_EXIT"))
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func writeHelperStub(t *testing.T, dir, name, mode string, extraEnv ...string) {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("failed resolving test binary path: %v", err)
	}
	envParts := []string{"TAR_SSH_HELPER_MODE=" + shellQuote(mode)}
	for _, kv := range extraEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("invalid env entry %q", kv)
		}
		envParts = append(envParts, k+"="+shellQuote(v))
	}
	body := fmt.Sprintf("exec env %s %s", strings.Join(envParts, " "), shellQuote(testBin))
	scriptPath := filepath.Join(dir, name)
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("failed writing helper stub %s: %v", name, err)
	}
}

func makeRandomSourceDir(t *testing.T, sizeBytes int) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	buf := make([]byte, sizeBytes)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("failed generating random payload: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "payload.bin"), buf, 0o600); err != nil {
		t.Fatalf("failed writing payload: %v", err)
	}
	return dir, buf
}

func TestTarSSHPipeline_DownstreamCleanEarlyExit_RealProcesses(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not available")
	}

	sizes := []struct {
		name  string
		bytes int
	}{
		{name: "200KiB", bytes: 200 * 1024},
		{name: "2MiB", bytes: 2 * 1024 * 1024},
	}

	stages := []string{"openssl", "ssh"}

	for _, sz := range sizes {
		srcDir, _ := makeRandomSourceDir(t, sz.bytes)
		for _, earlyStage := range stages {
			t.Run(fmt.Sprintf("%s_%s_early_exit", sz.name, earlyStage), func(t *testing.T) {
				fakeBin := t.TempDir()
				writeHelperStub(t, fakeBin, "ssh", "sink")
				writeHelperStub(t, fakeBin, earlyStage, "prefix_exit", "TAR_SSH_HELPER_EXIT=0")

				t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()

				cfg := getTarSSHJobConfig()
				cfg.Target = srcDir
				engine := NewTarSSHEngine("tar_early", cfg, discardLogger(), NewDefaultCommandFactory(discardLogger()), clock.NewMockClock(time.Unix(0, 0)))

				err := engine.Execute(ctx)
				if err == nil {
					t.Fatalf("expected failure when %s exited 0 early on %s stream, got nil", earlyStage, sz.name)
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatalf("pipeline wedged until timeout when %s exited 0 early on %s stream: %v", earlyStage, sz.name, err)
				}
			})
		}
	}
}

func TestTarSSHPipeline_DownstreamNonZeroExitPreservesExitCode_RealProcesses(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not available")
	}

	srcDir, _ := makeRandomSourceDir(t, 2*1024*1024)
	fakeBin := t.TempDir()
	writeHelperStub(t, fakeBin, "ssh", "prefix_exit", "TAR_SSH_HELPER_EXIT=255")
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := getTarSSHJobConfig()
	cfg.Target = srcDir
	engine := NewTarSSHEngine("tar_ssh_255", cfg, discardLogger(), NewDefaultCommandFactory(discardLogger()), clock.NewMockClock(time.Unix(0, 0)))

	err := engine.Execute(ctx)
	if err == nil {
		t.Fatal("expected failure when ssh exits 255")
	}

	if code, ok := exitCodeOf(err); !ok || code != 255 {
		t.Fatalf("expected preserved ssh exit code 255, got err=%v", err)
	}
}

func TestTarSSHPipeline_RealHappyPath_RoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not available")
	}

	srcDir, wantPayload := makeRandomSourceDir(t, 256*1024)
	outFile := filepath.Join(t.TempDir(), "backup.tar.zst.enc")

	fakeBin := t.TempDir()
	writeHelperStub(t, fakeBin, "ssh", "write_file", "TAR_SSH_HELPER_OUT="+outFile)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := getTarSSHJobConfig()
	cfg.Target = srcDir
	engine := NewTarSSHEngine("tar_roundtrip", cfg, discardLogger(), NewDefaultCommandFactory(discardLogger()), clock.NewMockClock(time.Unix(0, 0)))

	if err := engine.Execute(ctx); err != nil {
		t.Fatalf("real happy-path pipeline failed: %v", err)
	}

	// Decrypt with openssl -pbkdf2, decompress real Zstd frame, and verify exact payload bytes.
	decCmd := exec.Command("openssl", "enc", "-d", "-"+cfg.OpenSSLType, "-pbkdf2", "-salt", "-pass", "env:CATSTAR_SSL_PASS", "-in", outFile)
	decCmd.Env = append(os.Environ(), "CATSTAR_SSL_PASS="+cfg.OpenSSLPassword)
	zstBytes, err := decCmd.Output()
	if err != nil {
		t.Fatalf("failed to decrypt output archive: %v", err)
	}
	tarBytes := decompressZstd(t, zstBytes)

	tr := tar.NewReader(bytes.NewReader(tarBytes))
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("failed reading decrypted/decompressed tar stream: %v", err)
		}
		if filepath.Base(hdr.Name) == "payload.bin" {
			gotPayload, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("failed reading payload.bin from tar: %v", err)
			}
			if !bytes.Equal(gotPayload, wantPayload) {
				t.Fatalf("restored payload.bin mismatch: got %d bytes, want %d bytes", len(gotPayload), len(wantPayload))
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("decrypted/decompressed tar stream missing payload.bin")
	}
}

func TestTarSSHPipeline_MockDownstreamEarlyExitFails(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	mockFactory.CustomHandlers["ssh"] = func(process *MockProcess) error {
		// Exit 0 without reading stdin; MockProcess closes Stdin on exit so
		// openssl's write fails with io.ErrClosedPipe.
		return nil
	}
	mockFactory.CustomHandlers["openssl"] = func(process *MockProcess) error {
		if process.Stdin != nil {
			_, _ = io.Copy(io.Discard, process.Stdin)
		}
		_, err := process.Stdout.Write([]byte("encrypted-chunk"))
		return err
	}

	engine := NewTarSSHEngine("tar_mock_early", getTarSSHJobConfig(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
	if err := engine.Execute(context.Background()); err == nil {
		t.Fatal("expected pipeline failure when downstream mock exits 0 before reading stdin")
	}
}

func TestTarSSHPipeline_MockOpenSSLFailsWithoutDrainingBackpressure(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	payload := make([]byte, 256*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("failed generating random payload: %v", err)
	}

	mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
		_, err := process.Stdout.Write(payload)
		return err
	}
	mockFactory.CustomHandlers["openssl"] = func(process *MockProcess) error {
		// Exit non-zero immediately without reading stdin to exercise backpressure
		// and cancellation unblocking through in-process zstd.
		return processExitError{code: 1}
	}

	engine := NewTarSSHEngine("tar_mock_bp", getTarSSHJobConfig(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
	err := engine.Execute(context.Background())
	if err == nil {
		t.Fatal("expected failure when openssl exits 1 without draining stdin")
	}
	if code, ok := exitCodeOf(err); !ok || code != 1 {
		t.Fatalf("expected openssl exit code 1 to be preserved, got: %v", err)
	}
}

func TestTarSSHPipeline_TarExit1DoesNotMaskZstdWriteError(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
		_, _ = process.Stdout.Write([]byte("live-file-changed-payload"))
		return processExitError{code: tarExitCodeFilesChanged}
	}
	mockFactory.CustomHandlers["openssl"] = func(process *MockProcess) error {
		// Exit 0 early without reading stdin so zstdEncoder.Close() fails writing to sslIn.
		return nil
	}

	engine := NewTarSSHEngine("tar_warn_epipe", getTarSSHJobConfig(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
	if err := engine.Execute(context.Background()); err == nil {
		t.Fatal("expected zstd write failure when openssl exited 0 early even though tar exited 1")
	}
}

func decryptAge(t *testing.T, ciphertext []byte, identities ...age.Identity) []byte {
	t.Helper()
	r, err := age.Decrypt(bytes.NewReader(ciphertext), identities...)
	if err != nil {
		t.Fatalf("age.Decrypt failed: %v", err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("failed reading decrypted age stream: %v", err)
	}
	return plain
}

func TestTarSSHPipeline_AgeRecipientsRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar binary not available")
	}

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("GenerateX25519Identity: %v", err)
	}

	srcDir, wantPayload := makeRandomSourceDir(t, 256*1024)
	outFile := filepath.Join(t.TempDir(), "archive.tar.zst.age")

	fakeBin := t.TempDir()
	writeHelperStub(t, fakeBin, "ssh", "write_file", "TAR_SSH_HELPER_OUT="+outFile)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := &config.TarSSHConfig{
		Target:        srcDir,
		SSHServer:     "user@example.invalid",
		AgeRecipients: []string{identity.Recipient().String()},
		FileName:      outFile,
	}

	engine := NewTarSSHEngine("tar_age_pub", cfg, discardLogger(), NewDefaultCommandFactory(discardLogger()), clock.NewMockClock(time.Unix(0, 0)))
	if err := engine.Execute(ctx); err != nil {
		t.Fatalf("age_recipients pipeline failed: %v", err)
	}

	ciphertext, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", outFile, err)
	}
	zstBytes := decryptAge(t, ciphertext, identity)
	tarBytes := decompressZstd(t, zstBytes)

	tr := tar.NewReader(bytes.NewReader(tarBytes))
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("failed reading decrypted tar stream: %v", err)
		}
		if filepath.Base(hdr.Name) == "payload.bin" {
			got, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("failed reading payload.bin: %v", err)
			}
			if !bytes.Equal(got, wantPayload) {
				t.Fatalf("restored payload.bin mismatch: got %d bytes, want %d bytes", len(got), len(wantPayload))
			}
			found = true
		}
	}
	if !found {
		t.Fatal("decrypted tar stream missing payload.bin")
	}
}

func TestTarSSHPipeline_AgePassphraseDataFlowAndNoOpenSSL(t *testing.T) {
	const passphrase = "test-age-passphrase"
	mockFactory := NewMockCommandFactory()
	mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
		_, err := process.Stdout.Write([]byte("age-passphrase-payload"))
		return err
	}

	var captured []byte
	var mu sync.Mutex
	mockFactory.CustomHandlers["ssh"] = func(process *MockProcess) error {
		data, err := io.ReadAll(process.Stdin)
		if err != nil {
			return err
		}
		mu.Lock()
		captured = data
		mu.Unlock()
		return nil
	}

	cfg := &config.TarSSHConfig{
		Target:        "/",
		SSHServer:     "user@host",
		AgePassphrase: passphrase,
		FileName:      "backup-{timestamp}.tar.zst.age",
	}

	engine := NewTarSSHEngine("tar_age_pass", cfg, discardLogger(), mockFactory, clock.NewMockClock(time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC)))
	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("age_passphrase pipeline failed: %v", err)
	}

	if len(mockFactory.Processes) != 2 {
		t.Fatalf("expected 2 processes (tar, ssh) with no openssl, got %d", len(mockFactory.Processes))
	}
	for _, proc := range mockFactory.Processes {
		if proc.Name == "openssl" {
			t.Fatal("openssl process must not be created in age mode")
		}
	}

	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		t.Fatalf("NewScryptIdentity: %v", err)
	}
	mu.Lock()
	ciphertext := captured
	mu.Unlock()

	plain := decompressZstd(t, decryptAge(t, ciphertext, identity))
	if string(plain) != "age-passphrase-payload" {
		t.Fatalf("expected %q, got %q", "age-passphrase-payload", string(plain))
	}
}

func TestTarSSHPipeline_AgeErrorAndExitPolicy(t *testing.T) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("GenerateX25519Identity: %v", err)
	}
	newAgeCfg := func() *config.TarSSHConfig {
		return &config.TarSSHConfig{
			Target:        "/",
			SSHServer:     "user@host",
			AgeRecipients: []string{identity.Recipient().String()},
			FileName:      "backup-{timestamp}.tar.zst.age",
		}
	}

	t.Run("TarExit1WarningStillProducesValidArchive", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
			_, _ = process.Stdout.Write([]byte("changed-during-read"))
			return processExitError{code: tarExitCodeFilesChanged}
		}
		var captured []byte
		mockFactory.CustomHandlers["ssh"] = func(process *MockProcess) error {
			var err error
			captured, err = io.ReadAll(process.Stdin)
			return err
		}

		engine := NewTarSSHEngine("tar_age_warn", newAgeCfg(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
		if err := engine.Execute(context.Background()); err != nil {
			t.Fatalf("expected tar exit 1 to succeed as warning, got: %v", err)
		}
		got := decompressZstd(t, decryptAge(t, captured, identity))
		if string(got) != "changed-during-read" {
			t.Fatalf("expected %q, got %q", "changed-during-read", string(got))
		}
	})

	t.Run("TarExit2FailsPipeline", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["tar"] = func(process *MockProcess) error {
			return processExitError{code: 2}
		}

		engine := NewTarSSHEngine("tar_age_fatal", newAgeCfg(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
		err := engine.Execute(context.Background())
		if err == nil {
			t.Fatal("expected tar exit 2 to fail")
		}
		if code, ok := exitCodeOf(err); !ok || code != 2 {
			t.Fatalf("expected exit code 2, got: %v", err)
		}
	})

	t.Run("SSHImmediateExit255PreservesExitCode", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["ssh"] = func(process *MockProcess) error {
			return processExitError{code: 255}
		}

		engine := NewTarSSHEngine("tar_age_ssh_fail", newAgeCfg(), discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
		err := engine.Execute(context.Background())
		if err == nil {
			t.Fatal("expected ssh exit 255 to fail")
		}
		if code, ok := exitCodeOf(err); !ok || code != 255 {
			t.Fatalf("expected ssh exit code 255 to be preserved, got: %v", err)
		}
	})
}

func TestTarSSHEngine_RejectsUnsupportedOpenSSLType(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	jobConfig := getTarSSHJobConfig()
	jobConfig.OpenSSLType = "out"

	engine := NewTarSSHEngine("tar_bad_openssl", jobConfig, discardLogger(), mockFactory, clock.NewMockClock(time.Unix(0, 0)))
	err := engine.Execute(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unsupported tar_ssh.openssl_type") {
		t.Fatalf("expected unsupported tar_ssh.openssl_type error, got: %v", err)
	}
	if len(mockFactory.Processes) != 0 {
		t.Fatalf("expected no processes to be spawned on invalid openssl_type, got %d", len(mockFactory.Processes))
	}
}
