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

const defaultStreamingBlockSize = "bs=64K"

// GNU tar exits 1 when files change while being read from a live filesystem.
// The archive is still complete and restorable, so this is a warning, not a failure.
const tarExitCodeFilesChanged = 1

func isTarFilesChangedWarning(err error) bool {
	var exitStatus interface{ ExitCode() int }
	return errors.As(err, &exitStatus) && exitStatus.ExitCode() == tarExitCodeFilesChanged
}

// shellQuote wraps s in POSIX single quotes, escaping embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func startAndWaitPipelineProcess(pipelineProcess Process) error {
	if err := pipelineProcess.Start(); err != nil {
		return fmt.Errorf("failed to start pipeline process: %w", err)
	}
	return pipelineProcess.Wait()
}

// TarSSHEngine runs a streaming backup pipeline: tar | openssl | dd | ssh.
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

	targetFileName, err := config.FormatTarFileName(engine.config.FileName, engine.clockProvider.Now())
	if err != nil {
		return fmt.Errorf("invalid tar_ssh filename template: %w", err)
	}

	pipelineGroup, pipelineContext := errgroup.WithContext(ctx)

	tarCommand := engine.commandFactory.Create(pipelineContext, "tar", "-I", "zstd", "-cp", "--one-file-system", engine.config.Target)
	sslCommand := engine.commandFactory.Create(pipelineContext, "openssl", engine.config.OpenSSLType, "-salt", "-pass", "env:CATSTAR_SSL_PASS")
	ddCommand := engine.commandFactory.Create(pipelineContext, "dd", defaultStreamingBlockSize)
	sshCommand := engine.commandFactory.Create(pipelineContext, "ssh", "--", engine.config.SSHServer, "cat > "+shellQuote(targetFileName))

	sslCommand.SetEnv(append(os.Environ(), "CATSTAR_SSL_PASS="+engine.config.OpenSSLPassword))

	var pipesToClose []io.Closer
	defer func() {
		for _, pipe := range pipesToClose {
			_ = pipe.Close()
		}
	}()

	tarStdout, err := tarCommand.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create tar stdout pipe: %w", err)
	}
	pipesToClose = append(pipesToClose, tarStdout)
	sslCommand.SetStdin(tarStdout)

	sslStdout, err := sslCommand.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create openssl stdout pipe: %w", err)
	}
	pipesToClose = append(pipesToClose, sslStdout)
	ddCommand.SetStdin(sslStdout)

	ddStdout, err := ddCommand.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create dd stdout pipe: %w", err)
	}
	pipesToClose = append(pipesToClose, ddStdout)
	sshCommand.SetStdin(ddStdout)

	pipesToClose = nil

	tarCommand.SetStderr(newSlogWriter(engine.logger, slog.LevelError, "tar"))
	sslCommand.SetStderr(newSlogWriter(engine.logger, slog.LevelError, "openssl"))
	ddCommand.SetStderr(newSlogWriter(engine.logger, slog.LevelError, "dd"))
	sshCommand.SetStderr(newSlogWriter(engine.logger, slog.LevelError, "ssh"))

	pipelineGroup.Go(func() error {
		err := startAndWaitPipelineProcess(tarCommand)
		if isTarFilesChangedWarning(err) {
			engine.logger.Warn("tar reported files changed while reading; archive is complete", "error", err)
			return nil
		}
		return err
	})

	streamProcesses := []Process{sslCommand, ddCommand, sshCommand}
	for _, pipelineProcess := range streamProcesses {
		pipelineGroup.Go(func() error {
			return startAndWaitPipelineProcess(pipelineProcess)
		})
	}

	if err := pipelineGroup.Wait(); err != nil {
		engine.logger.Error("Tar SSH Pipeline failed", "error", err)
		return fmt.Errorf("pipeline execution failure: %w", err)
	}

	engine.logger.Info("Tar SSH Pipeline completed successfully")
	return nil
}
