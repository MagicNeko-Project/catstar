//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCancelPeerlessFIFOsInProcess(t *testing.T) {
	// Empty password skips scrypt so openFileWithContext enters openat(2) immediately
	// without racing against scrypt latency.
	env := map[string]string{"RCRYPT_PASSWORD": ""}
	dir := t.TempDir()
	inFIFO := filepath.Join(dir, "in.fifo")
	outFIFO := filepath.Join(dir, "out.fifo")
	if err := syscall.Mkfifo(inFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo in: %v", err)
	}
	if err := syscall.Mkfifo(outFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo out: %v", err)
	}
	// Unblock any abandoned openat goroutines on cleanup so the test exits cleanly.
	t.Cleanup(func() {
		for _, p := range []string{inFIFO, outFIFO} {
			if f, err := os.OpenFile(p, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		}
	})

	srcFile := filepath.Join(dir, "plain.bin")
	if err := os.WriteFile(srcFile, []byte("payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"enc read FIFO", []string{"enc", inFIFO}},
		{"dec read FIFO", []string{"dec", inFIFO}},
		{"inspect read FIFO", []string{"inspect", inFIFO}},
		{"enc write FIFO", []string{"enc", srcFile, "-o", outFIFO}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(env)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan int, 1)
			go func() {
				done <- h.app.Run(ctx, tc.args)
			}()

			// Allow goroutine to enter openat(2) on the peerless FIFO, then cancel.
			time.Sleep(50 * time.Millisecond)
			cancel()

			select {
			case code := <-done:
				if code != exitErr {
					t.Fatalf("%s exit = %d, want %d", tc.name, code, exitErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s wedged in openat(2) after ctx cancel", tc.name)
			}
			if !strings.Contains(h.stderr.String(), "context canceled") {
				t.Fatalf("%s stderr = %q, want context canceled", tc.name, h.stderr.String())
			}
		})
	}
}

// lockedBuffer is a concurrency-safe bytes.Buffer for polling child stderr before cmd.Wait.
type lockedBuffer struct {
	mu  chan struct{}
	buf bytes.Buffer
}

func newLockedBuffer() *lockedBuffer {
	mu := make(chan struct{}, 1)
	mu <- struct{}{}
	return &lockedBuffer{mu: mu}
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	<-b.mu
	n, err := b.buf.Write(p)
	b.mu <- struct{}{}
	return n, err
}

func (b *lockedBuffer) String() string {
	<-b.mu
	s := b.buf.String()
	b.mu <- struct{}{}
	return s
}

func waitForStderrContains(t *testing.T, stderr *lockedBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(stderr.String(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q on child stderr; got %q", substr, stderr.String())
}

func waitForGracefulCancel(t *testing.T, name string, cmd *exec.Cmd, stderr *lockedBuffer, sig syscall.Signal) {
	t.Helper()
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatalf("%s: Signal(%v): %v", name, sig, err)
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%s: Wait err = %v, want *exec.ExitError", name, err)
		}
		if ee.ExitCode() != 1 {
			t.Fatalf("%s: exit code = %d (stderr=%q), want graceful exit 1", name, ee.ExitCode(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "context canceled") {
			t.Fatalf("%s: stderr = %q, want context canceled", name, stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("%s: process wedged and ignored %v", name, sig)
	}
}

func TestSignalTerminationSubprocess(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "rcrypt")

	buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/rcrypt")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/rcrypt failed: %v\n%s", err, out)
	}

	workDir := t.TempDir()
	bigPlain := filepath.Join(workDir, "big.bin")
	// 2 MiB comfortably exceeds the OS pipe buffer so stdout write blocks.
	if err := os.WriteFile(bigPlain, bytes.Repeat([]byte("A"), 2*1024*1024), 0o600); err != nil {
		t.Fatalf("WriteFile big.bin: %v", err)
	}
	inFIFO := filepath.Join(workDir, "in.fifo")
	outFIFO := filepath.Join(workDir, "out.fifo")
	if err := syscall.Mkfifo(inFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo in: %v", err)
	}
	if err := syscall.Mkfifo(outFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo out: %v", err)
	}

	// Empty password causes rcrypt to emit its stderr warning immediately after buildCipher
	// completes and right before entering streamTransform, giving a deterministic readiness
	// barrier without scrypt delay.
	emptyPassEnv := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "RCRYPT_") {
			emptyPassEnv = append(emptyPassEnv, kv)
		}
	}
	emptyPassEnv = append(emptyPassEnv, "RCRYPT_PASSWORD=")

	t.Run("blocked stdin SIGTERM", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe in: %v", err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			t.Fatalf("os.Pipe out: %v", err)
		}
		defer inW.Close()
		defer outR.Close()

		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "enc")
		cmd.Env = emptyPassEnv
		cmd.Stdin = inR
		cmd.Stdout = outW
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		_ = inR.Close()
		_ = outW.Close()

		// Reading the 32-byte header proves signal handler + cipher init finished and enc is at stdin.Read.
		hdr := make([]byte, 32)
		if _, err := io.ReadFull(outR, hdr); err != nil {
			t.Fatalf("reading 32-byte header: %v (stderr=%q)", err, stderr.String())
		}
		waitForGracefulCancel(t, "blocked stdin SIGTERM", cmd, stderr, syscall.SIGTERM)
	})

	t.Run("blocked stdin SIGINT on dec", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer inW.Close()

		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "dec")
		cmd.Env = emptyPassEnv
		cmd.Stdin = inR
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		_ = inR.Close()

		waitForStderrContains(t, stderr, "WARNING: using an empty password")
		time.Sleep(30 * time.Millisecond)
		waitForGracefulCancel(t, "blocked stdin SIGINT", cmd, stderr, syscall.SIGINT)
	})

	t.Run("blocked stdout SIGTERM", func(t *testing.T) {
		outR, outW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer outR.Close()

		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "enc", bigPlain)
		cmd.Env = emptyPassEnv
		cmd.Stdout = outW
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		_ = outW.Close()

		// Read 32 bytes to confirm streaming started; remaining ~2 MiB saturates the OS pipe buffer.
		hdr := make([]byte, 32)
		if _, err := io.ReadFull(outR, hdr); err != nil {
			t.Fatalf("reading 32-byte header: %v (stderr=%q)", err, stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
		waitForGracefulCancel(t, "blocked stdout SIGTERM", cmd, stderr, syscall.SIGTERM)
	})

	t.Run("peerless read FIFO open SIGTERM", func(t *testing.T) {
		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "enc", inFIFO)
		cmd.Env = emptyPassEnv
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		waitForStderrContains(t, stderr, "WARNING: using an empty password")
		time.Sleep(30 * time.Millisecond)
		waitForGracefulCancel(t, "peerless read FIFO open SIGTERM", cmd, stderr, syscall.SIGTERM)
	})

	t.Run("peerless write FIFO open SIGTERM", func(t *testing.T) {
		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "enc", bigPlain, "-o", outFIFO)
		cmd.Env = emptyPassEnv
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		waitForStderrContains(t, stderr, "WARNING: using an empty password")
		time.Sleep(30 * time.Millisecond)
		waitForGracefulCancel(t, "peerless write FIFO open SIGTERM", cmd, stderr, syscall.SIGTERM)
	})

	t.Run("blocked stdin to -o file creates and removes temp file on SIGTERM", func(t *testing.T) {
		outDir := t.TempDir()
		outFile := filepath.Join(outDir, "canceled.enc")
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer inW.Close()

		stderr := newLockedBuffer()
		cmd := exec.Command(binPath, "enc", "-o", outFile)
		cmd.Env = emptyPassEnv
		cmd.Stdin = inR
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			_ = inR.Close()
			t.Fatalf("Start: %v", err)
		}
		_ = inR.Close()

		// Deterministically wait until the .rcrypt-tmp-* file actually exists with the 32-byte header.
		deadline := time.Now().Add(3 * time.Second)
		sawTemp := false
		for time.Now().Before(deadline) {
			matches, _ := filepath.Glob(filepath.Join(outDir, ".rcrypt-tmp-*"))
			if len(matches) == 1 {
				if info, statErr := os.Stat(matches[0]); statErr == nil && info.Size() >= 32 {
					sawTemp = true
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !sawTemp {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("timed out waiting for .rcrypt-tmp-* creation (stderr=%q)", stderr.String())
		}

		waitForGracefulCancel(t, "blocked stdin to -o SIGTERM", cmd, stderr, syscall.SIGTERM)

		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover files after SIGTERM: %v", entries)
		}
	})
}
