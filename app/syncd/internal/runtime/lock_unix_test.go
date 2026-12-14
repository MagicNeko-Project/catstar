//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package runtime

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestAcquireRunLockBlocksConcurrentAndExternalSyncthing(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")

	// First AcquireRunLock succeeds; second fails while held.
	lock1, err := AcquireRunLock(dataDir)
	if err != nil {
		t.Fatalf("first AcquireRunLock failed: %v", err)
	}
	t.Cleanup(func() { _ = lock1.Close() })
	if _, err := AcquireRunLock(dataDir); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second AcquireRunLock expected already-running error, got %v", err)
	}
	if err := lock1.Close(); err != nil {
		t.Fatalf("lock1.Close: %v", err)
	}

	// Simulate an externally launched Syncthing holding syncthing.lock.
	stLockPath := filepath.Join(dataDir, "syncthing.lock")
	fd, err := syscall.Open(stLockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatalf("open simulated syncthing.lock: %v", err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		t.Fatalf("flock simulated syncthing.lock: %v", err)
	}
	t.Cleanup(func() {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
	})

	if _, err := AcquireRunLock(dataDir); err == nil || !strings.Contains(err.Error(), "syncthing instance is already running") {
		t.Fatalf("expected syncthing.lock contention error, got %v", err)
	}

	_ = syscall.Close(fd)
	fd = -1
	lock2, err := AcquireRunLock(dataDir)
	if err != nil {
		t.Fatalf("AcquireRunLock after external lock release failed: %v", err)
	}
	_ = lock2.Close()
}
