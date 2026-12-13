package strategies

import (
	"context"
	"fmt"
	"log/slog"
)

// TestEngine simulates a backup run with an optional configured exit code.
type TestEngine struct {
	jobName  string
	exitCode int
	logger   *slog.Logger
}

func NewTestEngine(
	jobName string,
	exitCode int,
	logger *slog.Logger,
) *TestEngine {
	return &TestEngine{
		jobName:  jobName,
		exitCode: exitCode,
		logger:   logger.With("job", jobName),
	}
}

func (engine *TestEngine) Name() string { return engine.jobName }

func (engine *TestEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Test Backup Engine")

	for stepIndex := 1; stepIndex <= 2; stepIndex++ {
		engine.logger.Info(fmt.Sprintf("测试备份消息：123*%d", stepIndex))
	}

	if engine.exitCode != 0 {
		return &ExitCodeError{
			Code:    engine.exitCode,
			Message: fmt.Sprintf("test engine simulated failure with exit code %d", engine.exitCode),
		}
	}

	return nil
}
