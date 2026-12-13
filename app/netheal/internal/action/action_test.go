package action

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

func durPtr(d time.Duration) *config.Duration {
	v := config.Duration(d)
	return &v
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestExecuteExecSuccessAndFailure(t *testing.T) {
	exec := NewExecutor(false, discardLogger())

	okStep := config.ActionConfig{
		Name:    "echo-ok",
		Type:    config.ActionExec,
		Argv:    []string{"/bin/sh", "-c", "exit 0"},
		Timeout: durPtr(5 * time.Second),
	}
	if err := exec.Execute(context.Background(), okStep); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	failStep := config.ActionConfig{
		Name:    "echo-fail",
		Type:    config.ActionExec,
		Argv:    []string{"/bin/sh", "-c", "echo diagnostic-failure >&2; exit 7"},
		Timeout: durPtr(5 * time.Second),
	}
	err := exec.Execute(context.Background(), failStep)
	if err == nil {
		t.Fatal("expected failure error, got nil")
	}
	if !strings.Contains(err.Error(), "diagnostic-failure") {
		t.Errorf("expected stderr output in error, got %q", err.Error())
	}
}

func TestExecuteTimeout(t *testing.T) {
	exec := NewExecutor(false, discardLogger())
	step := config.ActionConfig{
		Name:    "slow-cmd",
		Type:    config.ActionExec,
		Argv:    []string{"/bin/sleep", "5"},
		Timeout: durPtr(100 * time.Millisecond),
	}

	err := exec.Execute(context.Background(), step)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout message, got %q", err.Error())
	}
}

func TestExecuteTimeoutKillsProcessGroupAndDoesNotHangOnGrandchildPipe(t *testing.T) {
	exec := NewExecutor(false, discardLogger())
	step := config.ActionConfig{
		Name:    "grandchild-hang",
		Type:    config.ActionExec,
		Argv:    []string{"/bin/sh", "-c", "sleep 10 & wait"},
		Timeout: durPtr(150 * time.Millisecond),
	}

	started := time.Now()
	err := exec.Execute(context.Background(), step)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout message, got %q", err.Error())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Execute hung for %v waiting on grandchild stdout/stderr pipe", elapsed)
	}
}

func TestExecuteDryRunSkipsSideEffects(t *testing.T) {
	exec := NewExecutor(true, discardLogger())

	// Even a reboot or nonexistent binary succeeds in dry-run because nothing is spawned.
	for _, step := range []config.ActionConfig{
		{Name: "reboot", Type: config.ActionReboot},
		{Name: "restart", Type: config.ActionRestartUnit, Unit: "example.service"},
		{Name: "nonexistent", Type: config.ActionExec, Argv: []string{"/nonexistent/binary"}},
	} {
		if err := exec.Execute(context.Background(), step); err != nil {
			t.Errorf("dry-run failed for %s: %v", step.Name, err)
		}
	}
}

func TestResolveCommandRejectsFlagInjection(t *testing.T) {
	_, err := resolveCommand(config.ActionConfig{
		Type: config.ActionRestartUnit,
		Unit: "--now",
	})
	if err == nil {
		t.Fatal("expected error for flag-prefixed unit name")
	}
}

func TestLimitedBufferTruncatesOutput(t *testing.T) {
	var buf limitedBuffer
	chunk := strings.Repeat("a", maxCapturedOutputBytes+500)
	n, err := buf.Write([]byte(chunk))
	if err != nil || n != len(chunk) {
		t.Fatalf("Write returned (%d, %v)", n, err)
	}
	out := buf.String()
	if !strings.HasSuffix(out, " [truncated]") {
		t.Errorf("expected truncated suffix, got len=%d", len(out))
	}
	if len(out) > maxCapturedOutputBytes+32 {
		t.Errorf("buffer grew beyond cap: len=%d", len(out))
	}
}
