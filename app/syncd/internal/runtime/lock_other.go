//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly)

package runtime

// RunLock is a no-op stub on platforms without POSIX flock support.
type RunLock struct{}

// AcquireRunLock is a no-op on platforms without POSIX flock support.
func AcquireRunLock(string) (*RunLock, error) {
	return &RunLock{}, nil
}

// Close is a no-op on platforms without POSIX flock support.
func (*RunLock) Close() error {
	return nil
}
