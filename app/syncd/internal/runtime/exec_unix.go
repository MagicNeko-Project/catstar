//go:build unix

package runtime

import "syscall"

// Exec replaces the current process image with spec.Binary via execve(2).
func Exec(spec ExecSpec) error {
	return syscall.Exec(spec.Binary, spec.Argv, spec.Env)
}
