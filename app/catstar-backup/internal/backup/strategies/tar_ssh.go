package strategies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/notify"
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

// shellQuote wraps s in POSIX single quotes, escaping embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TarSSHEngine runs a streaming backup pipeline: tar | zstd | openssl | ssh.
type TarSSHEngine struct {
	jobName        string
	machineName    string
	verbose        bool
	config         *config.TarSSHConfig
	logger         *slog.Logger
	notifier       *notify.CompositeNotifier
	commandFactory CommandFactory
	clockProvider  clock.Provider
}

func NewTarSSHEngine(
	jobName string,
	machineName string,
	verbose bool,
	tarSSHConfig *config.TarSSHConfig,
	logger *slog.Logger,
	notifier *notify.CompositeNotifier,
	commandFactory CommandFactory,
	clockProvider clock.Provider,
) *TarSSHEngine {
	return &TarSSHEngine{
		jobName:        jobName,
		machineName:    machineName,
		verbose:        verbose,
		config:         tarSSHConfig,
		logger:         logger.With("job", jobName),
		notifier:       notifier,
		commandFactory: commandFactory,
		clockProvider:  clockProvider,
	}
}

func (engine *TarSSHEngine) Name() string { return engine.jobName }

func (engine *TarSSHEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Tar SSH Backup Pipeline")
	if engine.verbose {
		engine.notifier.Send(ctx, fmt.Sprintf("%s 开始备份 (%s)：tar.zst", engine.machineName, engine.jobName))
	}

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
	sslCommand := engine.commandFactory.Create(pipelineCtx, "openssl", engine.config.OpenSSLType, "-salt", "-pass", "env:CATSTAR_SSL_PASS")
	sshCommand := engine.commandFactory.Create(pipelineCtx, "ssh", "--", engine.config.SSHServer, "cat > "+shellQuote(targetFileName))

	sslCommand.SetEnv(append(os.Environ(), "CATSTAR_SSL_PASS="+engine.config.OpenSSLPassword))

	type stage struct {
		name      string
		process   Process
		isTarStep bool
	}
	stages := []stage{
		{name: "tar", process: tarCommand, isTarStep: true},
		{name: "zstd", process: zstdCommand},
		{name: "openssl", process: sslCommand},
		{name: "ssh", process: sshCommand},
	}

	var pipesToClose []io.Closer
	closeUnstartedPipes := func() {
		for _, p := range pipesToClose {
			_ = p.Close()
		}
		pipesToClose = nil
	}

	for i := 0; i < len(stages)-1; i++ {
		stdoutPipe, err := stages[i].process.StdoutPipe()
		if err != nil {
			closeUnstartedPipes()
			return fmt.Errorf("failed to create %s stdout pipe: %w", stages[i].name, err)
		}
		pipesToClose = append(pipesToClose, stdoutPipe)
		stages[i+1].process.SetStdin(stdoutPipe)
	}

	for _, s := range stages {
		s.process.SetStderr(newSlogWriter(engine.logger, slog.LevelWarn, s.name))
	}

	// Start all stages synchronously in order before waiting so no upstream
	// Wait() can close a StdoutPipe read end before the downstream stage starts.
	startedCount := 0
	for _, s := range stages {
		if err := s.process.Start(); err != nil {
			cancelPipeline()
			closeUnstartedPipes()
			for j := 0; j < startedCount; j++ {
				_ = stages[j].process.Wait()
			}
			return fmt.Errorf("failed to start %s stage: %w", s.name, err)
		}
		startedCount++
	}
	pipesToClose = nil

	pipelineGroup, groupCtx := errgroup.WithContext(pipelineCtx)
	for _, s := range stages {
		stageItem := s
		pipelineGroup.Go(func() error {
			err := stageItem.process.Wait()
			if err != nil && stageItem.isTarStep && isTarFilesChangedWarning(err) {
				engine.logger.Warn("tar reported files changed while reading; archive is complete", "error", err)
				return nil
			}
			if err != nil {
				cancelPipeline()
				return fmt.Errorf("%s stage failed: %w", stageItem.name, err)
			}
			return nil
		})
	}
	_ = groupCtx

	if err := pipelineGroup.Wait(); err != nil {
		engine.logger.Error("Tar SSH Pipeline failed", "error", err)
		return fmt.Errorf("pipeline execution failure: %w", err)
	}

	engine.logger.Info("Tar SSH Pipeline completed successfully")
	return nil
}
