//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package identity

import (
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
)

const identityLockFilename = ".identity.lock"

func lockIdentityDir(dir string) (func(), error) {
	lockPath := filepath.Join(filepath.Clean(dir), identityLockFilename)
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open identity lock %q: %w", lockPath, err)
	}
	if err := flockRetry(fd, syscall.LOCK_EX); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("acquire identity lock %q: %w", lockPath, err)
	}
	return func() {
		_ = flockRetry(fd, syscall.LOCK_UN)
		_ = syscall.Close(fd)
	}, nil
}

func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
