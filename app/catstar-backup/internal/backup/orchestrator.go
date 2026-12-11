package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/notify"
)

// Engine defines the contract for executing a backup strategy.
type Engine interface {
	Name() string
	Execute(ctx context.Context) error
}

// Orchestrator coordinates sequential execution of backup engines.
type Orchestrator struct {
	config        *config.Config
	logger        *slog.Logger
	notifier      *notify.CompositeNotifier
	engines       []Engine
	clockProvider clock.Provider
}

// NewOrchestrator constructs an orchestrator with configured engines and clock provider.
func NewOrchestrator(
	configuration *config.Config,
	logger *slog.Logger,
	notifier *notify.CompositeNotifier,
	engines []Engine,
	clockProvider clock.Provider,
) *Orchestrator {
	return &Orchestrator{
		config:        configuration,
		logger:        logger,
		notifier:      notifier,
		engines:       engines,
		clockProvider: clockProvider,
	}
}

// Run executes all configured engines sequentially, aggregating any encountered errors.
func (orchestrator *Orchestrator) Run(ctx context.Context) error {
	orchestrator.logger.Info("Starting backup orchestration")

	if orchestrator.config.Notifications.SendVerbose {
		startTimestamp := orchestrator.clockProvider.Now().Format("2006-01-02 15:04:05")
		startMessage := fmt.Sprintf("%s 开始备份时间: %s", orchestrator.config.App.MachineName, startTimestamp)
		orchestrator.notifier.Send(ctx, startMessage)
	}

	var accumulatedErrors []error

	for _, engine := range orchestrator.engines {
		orchestrator.logger.Info("Executing engine", "engine", engine.Name())

		if err := engine.Execute(ctx); err != nil {
			orchestrator.logger.Error("Engine execution failed",
				"engine", engine.Name(),
				"error", err,
			)
			accumulatedErrors = append(accumulatedErrors, fmt.Errorf("engine %s failed: %w", engine.Name(), err))
		}
	}

	if orchestrator.config.Notifications.SendVerbose {
		endTimestamp := orchestrator.clockProvider.Now().Format("2006-01-02 15:04:05")
		endMessage := fmt.Sprintf("%s 结束备份时间: %s", orchestrator.config.App.MachineName, endTimestamp)
		orchestrator.notifier.Send(context.WithoutCancel(ctx), endMessage)
	}

	if len(accumulatedErrors) > 0 {
		return errors.Join(accumulatedErrors...)
	}

	return nil
}

// ClassifyError inspects an aggregated backup error and returns the effective
// process exit code (1..255) and whether all reported errors were partial-success
// warnings (e.g. restic exit 3) rather than fatal failures.
func ClassifyError(err error) (exitCode int, partialOnly bool) {
	if err == nil {
		return 0, false
	}

	var fatalErrors []error
	var partialErrors []error
	collectClassifiedErrors(err, &fatalErrors, &partialErrors)

	if len(fatalErrors) > 0 {
		return extractExitCode(fatalErrors, 1), false
	}
	if len(partialErrors) > 0 {
		return extractExitCode(partialErrors, 3), true
	}
	return 1, false
}

func collectClassifiedErrors(err error, fatalOut, partialOut *[]error) {
	if err == nil {
		return
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range joined.Unwrap() {
			collectClassifiedErrors(sub, fatalOut, partialOut)
		}
		return
	}
	var partial interface{ IsPartialSuccess() bool }
	if errors.As(err, &partial) && partial.IsPartialSuccess() {
		*partialOut = append(*partialOut, err)
		return
	}
	*fatalOut = append(*fatalOut, err)
}

func extractExitCode(errs []error, fallback int) int {
	code := 0
	for _, err := range errs {
		var exitStatus interface{ ExitCode() int }
		if errors.As(err, &exitStatus) {
			if c := exitStatus.ExitCode(); c > 0 && c <= 255 {
				code = c
			}
		}
	}
	if code == 0 {
		return fallback
	}
	return code
}
