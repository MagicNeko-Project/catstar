//go:build !unix

package heal

// FileLock is a no-op lock placeholder on non-Unix platforms.
type FileLock struct{}

// AcquireLock returns a no-op lock on non-Unix platforms.
func AcquireLock(statePath string) (*FileLock, error) {
	return &FileLock{}, nil
}

// Release is a no-op on non-Unix platforms.
func (l *FileLock) Release() error {
	return nil
}
