package action

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

const maxCapturedOutputBytes = 4096

// Executor runs configured recovery actions with timeout and optional dry-run suppression.
type Executor struct {
	dryRun bool
	logger *slog.Logger
}

// NewExecutor creates an action Executor.
func NewExecutor(dryRun bool, logger *slog.Logger) *Executor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Executor{
		dryRun: dryRun,
		logger: logger,
	}
}

// Execute runs a single recovery action step.
func (e *Executor) Execute(ctx context.Context, step config.ActionConfig) error {
	argv, err := resolveCommand(step)
	if err != nil {
		return err
	}

	if e.dryRun {
		e.logger.Info("dry-run: skipping recovery action",
			"action", step.Name,
			"type", step.Type,
			"argv", argv,
		)
		return nil
	}

	runCtx, cancel := context.WithTimeout(ctx, step.TimeoutDuration())
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	configureCommand(cmd)
	var out limitedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	e.logger.Warn("executing recovery action",
		"action", step.Name,
		"type", step.Type,
		"argv", argv,
		"timeout", step.TimeoutDuration(),
	)

	if err := cmd.Run(); err != nil {
		output := strings.TrimSpace(out.String())
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			if output != "" {
				return fmt.Errorf("action %q timed out after %s: %s", step.Name, step.TimeoutDuration(), output)
			}
			return fmt.Errorf("action %q timed out after %s", step.Name, step.TimeoutDuration())
		}
		if output != "" {
			return fmt.Errorf("action %q failed: %w: %s", step.Name, err, output)
		}
		return fmt.Errorf("action %q failed: %w", step.Name, err)
	}
	return nil
}

func resolveCommand(step config.ActionConfig) ([]string, error) {
	switch step.Type {
	case config.ActionRestartUnit:
		if step.Unit == "" || strings.HasPrefix(step.Unit, "-") {
			return nil, fmt.Errorf("invalid systemd unit %q", step.Unit)
		}
		bin := findBinary("systemctl", "/usr/bin/systemctl")
		return []string{bin, "restart", "--", step.Unit}, nil
	case config.ActionExec:
		if len(step.Argv) == 0 || strings.TrimSpace(step.Argv[0]) == "" {
			return nil, errors.New("exec action requires non-empty argv")
		}
		argv := make([]string, len(step.Argv))
		copy(argv, step.Argv)
		return argv, nil
	case config.ActionReboot:
		if bin, err := exec.LookPath("systemctl"); err == nil {
			return []string{bin, "reboot"}, nil
		}
		return []string{findBinary("reboot", "/sbin/reboot")}, nil
	default:
		return nil, fmt.Errorf("unsupported action type %q", step.Type)
	}
}

func findBinary(name, fallback string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	return fallback
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := maxCapturedOutputBytes - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return b.buf.String() + " [truncated]"
	}
	return b.buf.String()
}
