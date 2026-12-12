package strategies

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDefaultCommandFactory_KillsProcessGroupOnCancel(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	factory := NewDefaultCommandFactory(logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spawn a child that forks a long-lived grandchild inheriting stdout/stderr,
	// reproducing the F-B7/F-B4 orphaned-grandchild pipe-holding scenario.
	process := factory.Create(ctx, "sh", "-c", "sleep 60 & echo $!; wait")
	stdoutPipe, err := factory.CreatePipe()
	if err != nil {
		t.Fatalf("CreatePipe failed: %v", err)
	}
	defer stdoutPipe.Reader.Close()
	process.SetStdout(stdoutPipe.Writer)
	process.SetStderr(newSlogWriter(logger, slog.LevelError, "sh"))

	if err := process.Start(); err != nil {
		_ = stdoutPipe.Writer.Close()
		t.Fatalf("Start failed: %v", err)
	}
	_ = stdoutPipe.Writer.Close()

	line, err := bufio.NewReader(stdoutPipe.Reader).ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading grandchild PID: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("invalid grandchild PID %q: %v", line, err)
	}

	startCancel := time.Now()
	cancel()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- process.Wait()
	}()

	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("expected non-nil error after context cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Wait() wedged for >2s after cancel; orphaned grandchild %d likely still holds stdio pipes", grandchildPID)
	}

	if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
		t.Errorf("cancel took too long: %v", elapsed)
	}

	// Confirm the grandchild process itself was terminated with the process group.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		err := syscall.Kill(grandchildPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild process %d survived process-group cancel", grandchildPID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDefaultCommandFactory_WaitDelayBoundsEscapedGrandchild(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	factory := &DefaultCommandFactory{
		logger:    logger,
		waitDelay: 200 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Grandchild calls setsid to escape the process group while keeping stderr open.
	// WaitDelay must still bound Wait() instead of wedging until sleep finishes.
	process := factory.Create(ctx, "sh", "-c", "setsid sleep 5 >/dev/null & echo ready; sleep 5")
	stdoutPipe, err := factory.CreatePipe()
	if err != nil {
		t.Fatalf("CreatePipe failed: %v", err)
	}
	defer stdoutPipe.Reader.Close()
	process.SetStdout(stdoutPipe.Writer)
	process.SetStderr(newSlogWriter(logger, slog.LevelError, "sh"))

	if err := process.Start(); err != nil {
		_ = stdoutPipe.Writer.Close()
		t.Fatalf("Start failed: %v", err)
	}
	_ = stdoutPipe.Writer.Close()

	if _, err := bufio.NewReader(stdoutPipe.Reader).ReadString('\n'); err != nil {
		t.Fatalf("failed reading ready marker: %v", err)
	}

	startCancel := time.Now()
	cancel()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- process.Wait()
	}()

	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("expected non-nil error after context cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait() did not respect WaitDelay when escaped grandchild held stderr open")
	}

	if elapsed := time.Since(startCancel); elapsed >= 2*time.Second {
		t.Errorf("Wait() exceeded WaitDelay bound: %v", elapsed)
	}
}

func TestSlogWriter_BoundsLongLinesAndCRLFBoundary(t *testing.T) {
	var out strings.Builder
	logger := slog.New(slog.NewTextHandler(&out, nil))
	w := newBoundedSlogWriter(logger, slog.LevelWarn, "noisy", 64)

	// Exact 64-byte line with CRLF should NOT be marked truncated.
	exactLine := strings.Repeat("A", 64) + "\r\n"
	if _, err := w.Write([]byte(exactLine)); err != nil {
		t.Fatalf("Write exact CRLF line failed: %v", err)
	}
	if strings.Contains(out.String(), slogLineTruncatedSuffix) {
		t.Fatalf("exact maxLine CRLF line was falsely truncated: %s", out.String())
	}

	out.Reset()
	chunk := []byte(strings.Repeat("X", 64*1024))
	// Simulate 50 MiB of newline-less output followed by a normal line.
	for i := 0; i < 800; i++ {
		n, err := w.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("Write failed: n=%d err=%v", n, err)
		}
	}
	_, _ = w.Write([]byte("\nafter-flood-ok\n"))
	w.Flush()

	logged := out.String()
	if !strings.Contains(logged, slogLineTruncatedSuffix) {
		t.Fatalf("expected visible truncation marker in output, got: %s", logged)
	}
	if !strings.Contains(logged, "after-flood-ok") {
		t.Fatalf("expected normal line after oversized line to be logged, got: %s", logged)
	}
	if len(logged) > 1024 {
		t.Fatalf("expected bounded logged output, got %d bytes", len(logged))
	}
}
