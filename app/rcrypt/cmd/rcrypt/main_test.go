//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestSignalContextRestoresDefaultBeforeCancel(t *testing.T) {
	if os.Getenv("RCRYPT_TEST_SIGNAL_HELPER") == "1" {
		ctx, stop := signalContext(context.Background(), syscall.SIGTERM)
		defer stop()
		_, _ = fmt.Fprintln(os.Stdout, "READY")
		<-ctx.Done()
		_, _ = fmt.Fprintln(os.Stdout, "CANCELED")
		// Stay alive after ctx cancel so only true SIG_DFL restoration lets the second SIGTERM kill us.
		select {}
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSignalContextRestoresDefaultBeforeCancel$")
	cmd.Env = append(os.Environ(), "RCRYPT_TEST_SIGNAL_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	reader := bufio.NewReader(stdout)
	readLine := func(want string) {
		t.Helper()
		lineCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			line, rErr := reader.ReadString('\n')
			if rErr != nil {
				errCh <- rErr
				return
			}
			lineCh <- line
		}()
		select {
		case line := <-lineCh:
			if line != want+"\n" {
				t.Fatalf("helper stdout = %q, want %q", line, want+"\n")
			}
		case rErr := <-errCh:
			t.Fatalf("reading %q from helper: %v", want, rErr)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %q from helper", want)
		}
	}

	readLine("READY")

	// First SIGTERM must cancel ctx and synchronously restore SIG_DFL.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("first SIGTERM: %v", err)
	}
	readLine("CANCELED")

	// Second SIGTERM must terminate the process via OS default signal disposition.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("second SIGTERM: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	select {
	case err := <-waitCh:
		ee, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatalf("Wait err = %v, want *exec.ExitError", err)
		}
		ws, ok := ee.Sys().(syscall.WaitStatus)
		if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
			t.Fatalf("process status = %v, want killed by SIGTERM (SIG_DFL)", ws)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second SIGTERM did not terminate process (SIG_DFL was not restored)")
	}
}
