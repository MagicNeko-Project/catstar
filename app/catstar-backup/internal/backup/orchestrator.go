package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/notify"
)

const defaultEndNotificationTimeout = 30 * time.Second

// Engine defines the contract for executing a backup strategy.
type Engine interface {
	Name() string
	Execute(ctx context.Context) error
}

// RunResult summarizes the aggregated outcome of all backup engines.
type RunResult struct {
	ExitCode    int
	PartialOnly bool
	Err         error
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

type partialSuccessError interface {
	error
	IsPartialSuccess() bool
}

type exitCodeError interface {
	error
	ExitCode() int
}

// Run executes all configured engines sequentially and aggregates outcomes.
// When multiple engines fail, the exit code follows last-fatal-wins (defaulting to 1
// if no fatal engine reported a positive code); if only partial-success errors occur,
// the last partial exit code is returned (defaulting to 3).
func (orchestrator *Orchestrator) Run(ctx context.Context) RunResult {
	orchestrator.logger.Info("Starting backup orchestration")

	if orchestrator.config.Notifications.SendVerbose {
		startTimestamp := orchestrator.clockProvider.Now().Format(time.DateTime)
		startMessage := fmt.Sprintf("%s 开始备份时间: %s", orchestrator.config.App.MachineName, startTimestamp)
		orchestrator.notifier.Send(ctx, startMessage)
	}

	var (
		accumulatedErrors []error
		hasFatal          bool
		fatalExitCode     int
		hasPartial        bool
		partialExitCode   int
	)

	for _, engine := range orchestrator.engines {
		orchestrator.logger.Info("Executing engine", "engine", engine.Name())
		if orchestrator.config.Notifications.SendVerbose {
			orchestrator.notifier.Send(ctx, fmt.Sprintf("%s 开始备份 (%s)", orchestrator.config.App.MachineName, engine.Name()))
		}

		if err := engine.Execute(ctx); err != nil {
			code := 0
			if exitStatus, ok := errors.AsType[exitCodeError](err); ok {
				if c := exitStatus.ExitCode(); c > 0 && c <= 255 {
					code = c
				}
			}

			if partial, ok := errors.AsType[partialSuccessError](err); ok && partial.IsPartialSuccess() {
				hasPartial = true
				if code != 0 {
					partialExitCode = code
				}
				orchestrator.logger.Warn("Engine completed with partial success",
					"engine", engine.Name(),
					"error", err,
				)
			} else {
				hasFatal = true
				if code != 0 {
					fatalExitCode = code
				}
				orchestrator.logger.Error("Engine execution failed",
					"engine", engine.Name(),
					"error", err,
				)
			}

			accumulatedErrors = append(accumulatedErrors, fmt.Errorf("engine %s failed: %w", engine.Name(), err))
		}
	}

	if orchestrator.config.Notifications.SendVerbose {
		endCtx, cancelEnd := context.WithTimeout(context.WithoutCancel(ctx), defaultEndNotificationTimeout)
		defer cancelEnd()

		endTimestamp := orchestrator.clockProvider.Now().Format(time.DateTime)
		endMessage := fmt.Sprintf("%s 结束备份时间: %s", orchestrator.config.App.MachineName, endTimestamp)
		orchestrator.notifier.Send(endCtx, endMessage)
	}

	if hasFatal {
		if fatalExitCode == 0 {
			fatalExitCode = 1
		}
		return RunResult{
			ExitCode:    fatalExitCode,
			PartialOnly: false,
			Err:         errors.Join(accumulatedErrors...),
		}
	}
	if hasPartial {
		if partialExitCode == 0 {
			partialExitCode = 3
		}
		return RunResult{
			ExitCode:    partialExitCode,
			PartialOnly: true,
			Err:         errors.Join(accumulatedErrors...),
		}
	}

	return RunResult{}
}
