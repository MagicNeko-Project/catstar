package strategies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

const (
	defaultTarTimestampFormat = "2006-01-02_150405"
	// GNU tar exits 1 when files change while being read from a live filesystem.
	// The archive is still complete and restorable, so this is a warning, not a failure.
	tarExitCodeFilesChanged = 1
)

func isTarFilesChangedWarning(err error) bool {
	var exitStatus interface{ ExitCode() int }
	return errors.As(err, &exitStatus) && exitStatus.ExitCode() == tarExitCodeFilesChanged
}

func hasPositiveExitCode(err error) bool {
	var exitStatus interface{ ExitCode() int }
	return errors.As(err, &exitStatus) && exitStatus.ExitCode() > 0
}

// shellQuote wraps s in POSIX single quotes, escaping embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TarSSHEngine runs a streaming backup pipeline: tar | zstd | openssl | ssh.
type TarSSHEngine struct {
	jobName        string
	config         *config.TarSSHConfig
	logger         *slog.Logger
	commandFactory CommandFactory
	clockProvider  clock.Provider
}

func NewTarSSHEngine(
	jobName string,
	tarSSHConfig *config.TarSSHConfig,
	logger *slog.Logger,
	commandFactory CommandFactory,
	clockProvider clock.Provider,
) *TarSSHEngine {
	return &TarSSHEngine{
		jobName:        jobName,
		config:         tarSSHConfig,
		logger:         logger.With("job", jobName),
		commandFactory: commandFactory,
		clockProvider:  clockProvider,
	}
}

func (engine *TarSSHEngine) Name() string { return engine.jobName }

func (engine *TarSSHEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Tar SSH Backup Pipeline")

	if strings.ContainsAny(engine.config.FileName, "\r\n\x00") {
		return fmt.Errorf("invalid tar_ssh filename: must not contain newline or NUL characters")
	}

	timestampLayout := engine.config.TimestampFormat
	if timestampLayout == "" {
		timestampLayout = defaultTarTimestampFormat
	}
	formattedTimestamp := engine.clockProvider.Now().Format(timestampLayout)
	targetFileName := strings.ReplaceAll(engine.config.FileName, "{timestamp}", formattedTimestamp)

	pipelineCtx, cancelPipeline := context.WithCancel(ctx)
	defer cancelPipeline()

	tarCommand := engine.commandFactory.Create(pipelineCtx, "tar", "-cp", "--one-file-system", "--", engine.config.Target)
	zstdCommand := engine.commandFactory.Create(pipelineCtx, "zstd")
	sslCommand := engine.commandFactory.Create(pipelineCtx, "openssl", "enc", "-"+engine.config.OpenSSLType, "-pbkdf2", "-salt", "-pass", "env:CATSTAR_SSL_PASS")
	sshCommand := engine.commandFactory.Create(pipelineCtx, "ssh", "-T", "-o", "BatchMode=yes", "--", engine.config.SSHServer, "cat > "+shellQuote(targetFileName))

	sslCommand.SetEnv(append(os.Environ(), "CATSTAR_SSL_PASS="+engine.config.OpenSSLPassword))

	type stage struct {
		name      string
		process   Process
		stderr    *slogWriter
		isTarStep bool
	}
	stages := []stage{
		{name: "tar", process: tarCommand, isTarStep: true},
		{name: "zstd", process: zstdCommand},
		{name: "openssl", process: sslCommand},
		{name: "ssh", process: sshCommand},
	}

	linkCount := len(stages) - 1
	pipes := make([]PipePair, linkCount)
	closeRemainingPipes := func() {
		for i := range pipes {
			if pipes[i].Writer != nil {
				_ = pipes[i].Writer.Close()
				pipes[i].Writer = nil
			}
			if pipes[i].Reader != nil {
				_ = pipes[i].Reader.Close()
				pipes[i].Reader = nil
			}
		}
	}

	for i := 0; i < linkCount; i++ {
		pair, err := engine.commandFactory.CreatePipe()
		if err != nil {
			closeRemainingPipes()
			return fmt.Errorf("failed to create %s -> %s pipe: %w", stages[i].name, stages[i+1].name, err)
		}
		pipes[i] = pair
		stages[i].process.SetStdout(pair.Writer)
		stages[i+1].process.SetStdin(pair.Reader)
	}

	for i := range stages {
		stages[i].stderr = newSlogWriter(engine.logger, slog.LevelWarn, stages[i].name)
		stages[i].process.SetStderr(stages[i].stderr)
	}

	// Start each stage and immediately close the parent's copies of inherited OS pipe
	// ends so the parent holds zero pipe FDs while stages run. That guarantees EPIPE/SIGPIPE
	// propagates immediately if any downstream stage exits early.
	startedCount := 0
	for i, s := range stages {
		if err := s.process.Start(); err != nil {
			cancelPipeline()
			closeRemainingPipes()
			for j := 0; j < startedCount; j++ {
				_ = stages[j].process.Wait()
				stages[j].stderr.Flush()
			}
			return fmt.Errorf("failed to start %s stage: %w", s.name, err)
		}
		startedCount++
		if i < linkCount && pipes[i].CloseChildAfter {
			_ = pipes[i].Writer.Close()
			pipes[i].Writer = nil
		}
		if i > 0 && pipes[i-1].CloseChildAfter {
			_ = pipes[i-1].Reader.Close()
			pipes[i-1].Reader = nil
		}
	}

	stageErrs := make([]error, len(stages))
	var wg sync.WaitGroup
	for i := range stages {
		idx := i
		stageItem := stages[idx]
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := stageItem.process.Wait()
			stageItem.stderr.Flush()
			if err != nil && stageItem.isTarStep && isTarFilesChangedWarning(err) {
				engine.logger.Warn("tar reported files changed while reading; archive is complete", "error", err)
				return
			}
			if err != nil {
				cancelPipeline()
				stageErrs[idx] = fmt.Errorf("%s stage failed: %w", stageItem.name, err)
			}
		}()
	}
	wg.Wait()

	if rootErr := selectPipelineError(stageErrs); rootErr != nil {
		engine.logger.Error("Tar SSH Pipeline failed", "error", rootErr)
		return fmt.Errorf("pipeline execution failure: %w", rootErr)
	}

	engine.logger.Info("Tar SSH Pipeline completed successfully")
	return nil
}

// selectPipelineError chooses the primary stage failure deterministically from
// downstream to upstream: a stage with a positive exit code (e.g., ssh exit 255)
// outranks signal-terminated upstream stages (SIGPIPE/SIGKILL), falling back to
// any stage error (e.g., upstream SIGPIPE when a downstream stage exited 0 early).
func selectPipelineError(stageErrs []error) error {
	for i := len(stageErrs) - 1; i >= 0; i-- {
		if stageErrs[i] != nil && hasPositiveExitCode(stageErrs[i]) {
			return stageErrs[i]
		}
	}
	for i := len(stageErrs) - 1; i >= 0; i-- {
		if stageErrs[i] != nil {
			return stageErrs[i]
		}
	}
	return nil
}
