package strategies

import (
	"errors"
	"fmt"
)

type exitCoder interface {
	error
	ExitCode() int
}

func exitCodeOf(err error) (int, bool) {
	if status, ok := errors.AsType[exitCoder](err); ok {
		return status.ExitCode(), true
	}
	return 0, false
}

// ExitCodeError represents a failure carrying an explicit process exit code.
type ExitCodeError struct {
	Code    int
	Message string
}

func (e *ExitCodeError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitCodeError) ExitCode() int { return e.Code }

// PartialSuccessError indicates a backup completed with warnings (such as
// restic exit 3 where some files were unreadable but a valid snapshot was saved).
type PartialSuccessError struct {
	Code    int
	Message string
	Err     error
}

func (e *PartialSuccessError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

func (e *PartialSuccessError) Unwrap() error          { return e.Err }
func (e *PartialSuccessError) ExitCode() int          { return e.Code }
func (e *PartialSuccessError) IsPartialSuccess() bool { return true }
