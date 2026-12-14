package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSDNotifierEmptyIsNoOp(t *testing.T) {
	var n sdNotifier
	if err := n.notify("READY=1"); err != nil {
		t.Fatalf("empty notifier returned error: %v", err)
	}
}

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sdn-*")
	if err != nil {
		t.Fatalf("create short socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestSDNotifierFromEnvClearsEnvVar(t *testing.T) {
	sockPath := filepath.Join(shortSocketDir(t), "n.sock")
	t.Setenv("NOTIFY_SOCKET", sockPath)

	n := newSDNotifierFromEnv()
	if n.socketPath != sockPath {
		t.Fatalf("socketPath = %q, want %q", n.socketPath, sockPath)
	}
	if got, ok := os.LookupEnv("NOTIFY_SOCKET"); ok {
		t.Fatalf("NOTIFY_SOCKET still set to %q after capture, want unset", got)
	}
}

func TestSDNotifierRejectsInvalidSocketPaths(t *testing.T) {
	invalid := []string{
		"relative.sock",
		"/",
		"@",
		"vsock:1:2",
		" /tmp/leading-space.sock",
	}
	for _, path := range invalid {
		n := sdNotifier{socketPath: path}
		if err := n.notify("READY=1"); err == nil {
			t.Errorf("notify with invalid path %q succeeded, want error", path)
		}
	}
}

func TestSDNotifierMissingSocketReturnsError(t *testing.T) {
	missing := filepath.Join(shortSocketDir(t), "missing.sock")
	n := sdNotifier{socketPath: missing}
	if err := n.notify("READY=1"); err == nil {
		t.Fatal("expected error for missing socket path, got nil")
	}
}

func TestSDNotifierDeliversDatagramsOverFilesystemSocket(t *testing.T) {
	sockPath := filepath.Join(shortSocketDir(t), "n.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listen unixgram: %v", err)
	}
	defer func() { _ = conn.Close() }()

	n := sdNotifier{socketPath: sockPath}
	for _, want := range []string{"READY=1", "STOPPING=1"} {
		if err := n.notify(want); err != nil {
			t.Fatalf("notify(%q) failed: %v", want, err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		buf := make([]byte, 128)
		readN, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("read datagram for %q failed: %v", want, err)
		}
		if got := string(buf[:readN]); got != want {
			t.Fatalf("received datagram %q, want %q", got, want)
		}
	}
}

func TestSDNotifierDeliversDatagramsOverLinuxAbstractSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("abstract unix sockets are Linux-specific")
	}

	sockName := fmt.Sprintf("@segproxy-sdnotify-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockName, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listen abstract unixgram: %v", err)
	}
	defer func() { _ = conn.Close() }()

	n := sdNotifier{socketPath: sockName}
	if err := n.notify("READY=1"); err != nil {
		t.Fatalf("notify abstract socket failed: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 64)
	readN, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read abstract datagram failed: %v", err)
	}
	if got := string(buf[:readN]); got != "READY=1" {
		t.Fatalf("received datagram %q, want %q", got, "READY=1")
	}
}
