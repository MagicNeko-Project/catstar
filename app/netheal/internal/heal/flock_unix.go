//go:build unix

package heal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// FileLock holds an exclusive non-blocking advisory lock preventing concurrent daemon instances.
type FileLock struct {
	file *os.File
}

// AcquireLock obtains an exclusive non-blocking flock on "<statePath>.lock".
func AcquireLock(statePath string) (*FileLock, error) {
	lockPath := statePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o750); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
	}

	rawConn, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock syscall conn: %w", err)
	}

	var flockErr error
	if err := rawConn.Control(func(fd uintptr) {
		flockErr = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
	}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock control: %w", err)
	}
	if flockErr != nil {
		_ = f.Close()
		if errors.Is(flockErr, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("another netheal instance holds lock %q", lockPath)
		}
		return nil, fmt.Errorf("acquire flock %q: %w", lockPath, flockErr)
	}

	return &FileLock{file: f}, nil
}

// Release unlocks and closes the lock file descriptor.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	if rawConn, err := f.SyscallConn(); err == nil {
		_ = rawConn.Control(func(fd uintptr) {
			_ = unix.Flock(int(fd), unix.LOCK_UN)
		})
	}
	return f.Close()
}
