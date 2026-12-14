//go:build !unix

package runtime

import "errors"

// Exec is only supported on Unix platforms that provide execve(2).
func Exec(_ ExecSpec) error {
	return errors.New("syscall.Exec is only supported on Unix platforms")
}
