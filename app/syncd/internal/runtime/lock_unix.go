//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/MagicNeko-Project/syncd/internal/config"
)

const (
	runLockFilename       = "." + config.AppName + ".lock"
	syncthingLockFilename = "syncthing.lock"
)

// RunLock holds an exclusive non-blocking flock on data_dir/.syncd.lock without
// O_CLOEXEC so ownership transfers seamlessly across execve(2) to syncthing.
type RunLock struct {
	fd int
}

// AcquireRunLock verifies no Syncthing or syncd instance is already active for
// dataDir and acquires an inherited exclusive lock before runtime files are mutated.
func AcquireRunLock(dataDir string) (*RunLock, error) {
	cleanData := filepath.Clean(dataDir)
	if err := probeSyncthingLock(filepath.Join(cleanData, syncthingLockFilename), cleanData); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(cleanData, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory %q: %w", cleanData, err)
	}

	lockPath := filepath.Join(cleanData, runLockFilename)
	// Intentionally omit O_CLOEXEC so the lock remains held by the execve'd syncthing
	// process and is released automatically by the kernel on exit (including SIGKILL).
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open run lock %q: %w", lockPath, err)
	}
	if err := flockRetry(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another %s instance is already running for data_dir %q (lock held on %s)", config.AppName, cleanData, lockPath)
		}
		return nil, fmt.Errorf("acquire run lock %q: %w", lockPath, err)
	}

	return &RunLock{fd: fd}, nil
}

// Close unlocks and closes the lock file descriptor on pre-exec error paths.
func (l *RunLock) Close() error {
	if l == nil || l.fd < 0 {
		return nil
	}
	fd := l.fd
	l.fd = -1
	_ = flockRetry(fd, syscall.LOCK_UN)
	return syscall.Close(fd)
}

func probeSyncthingLock(lockPath, dataDir string) error {
	fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		// Fallback to read-only open if permissions restrict write access.
		fd, err = syscall.Open(lockPath, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, syscall.ENOENT) {
				return nil
			}
			return fmt.Errorf("probe syncthing lock %q: %w", lockPath, err)
		}
	}
	defer func() { _ = syscall.Close(fd) }()

	if err := flockRetry(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("another syncthing instance is already running for data_dir %q (lock held on %s)", dataDir, lockPath)
		}
		return fmt.Errorf("probe syncthing lock %q: %w", lockPath, err)
	}
	_ = flockRetry(fd, syscall.LOCK_UN)
	return nil
}

func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
