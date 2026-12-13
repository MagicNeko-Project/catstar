package strategies

import (
	"context"
	"errors"
	"testing"
)

func TestTestEngine_Success(t *testing.T) {
	testEngine := NewTestEngine("test_job", 0, discardLogger())

	if testEngine.Name() != "test_job" {
		t.Fatalf("expected job name 'test_job', got %q", testEngine.Name())
	}

	if err := testEngine.Execute(context.Background()); err != nil {
		t.Fatalf("expected test engine execution to succeed, got %v", err)
	}
}

func TestTestEngine_FailureInjection(t *testing.T) {
	testEngine := NewTestEngine("test_fail_job", 42, discardLogger())

	err := testEngine.Execute(context.Background())
	if err == nil {
		t.Fatal("expected error for non-zero test exit_code")
	}
	var exitStatus interface{ ExitCode() int }
	if !errors.As(err, &exitStatus) || exitStatus.ExitCode() != 42 {
		t.Fatalf("expected exit code 42, got %v", err)
	}
}
