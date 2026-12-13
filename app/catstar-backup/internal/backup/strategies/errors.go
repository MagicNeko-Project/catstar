package strategies

import "fmt"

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
