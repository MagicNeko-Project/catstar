package strategies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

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

// TarSSHEngine runs a streaming backup pipeline: tar | in-process zstd | openssl | ssh.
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

	if err := config.ValidateTarSSHFileName(engine.config.FileName); err != nil {
		return err
	}

	timestampLayout := engine.config.TimestampFormat
	if timestampLayout == "" {
		timestampLayout = defaultTarTimestampFormat
	}
	formattedTimestamp := engine.clockProvider.Now().Format(timestampLayout)
	targetFileName := strings.ReplaceAll(engine.config.FileName, "{timestamp}", formattedTimestamp)

	pipelineCtx, cancelPipeline := context.WithCancel(ctx)
	defer cancelPipeline()

	tarCommand := engine.commandFactory.Create(pipelineCtx, "tar", "-c", "--xattrs", "--acls", "--numeric-owner", "--one-file-system", "--", engine.config.Target)
	sslCommand := engine.commandFactory.Create(pipelineCtx, "openssl", "enc", "-"+engine.config.OpenSSLType, "-pbkdf2", "-salt", "-pass", "env:CATSTAR_SSL_PASS")
	sshCommand := engine.commandFactory.Create(pipelineCtx, "ssh", "-T", "-o", "BatchMode=yes", "--", engine.config.SSHServer, "cat > "+shellQuote(targetFileName))

	sslCommand.SetEnv(append(os.Environ(), "CATSTAR_SSL_PASS="+engine.config.OpenSSLPassword))

	sslIn, err := engine.commandFactory.CreatePipe()
	if err != nil {
		return fmt.Errorf("failed to create zstd -> openssl pipe: %w", err)
	}
	sshIn, err := engine.commandFactory.CreatePipe()
	if err != nil {
		_ = sslIn.Reader.Close()
		_ = sslIn.Writer.Close()
		return fmt.Errorf("failed to create openssl -> ssh pipe: %w", err)
	}

	closeRemainingPipes := func() {
		for _, p := range []*PipePair{&sslIn, &sshIn} {
			if p.Writer != nil {
				_ = p.Writer.Close()
				p.Writer = nil
			}
			if p.Reader != nil {
				_ = p.Reader.Close()
				p.Reader = nil
			}
		}
	}

	// Synchronous single-threaded encoding avoids background encoder goroutines,
	// keeping early-abort paths leak-free and RSS bounded regardless of host CPU count.
	zstdEncoder, err := zstd.NewWriter(sslIn.Writer, zstd.WithEncoderConcurrency(1))
	if err != nil {
		closeRemainingPipes()
		return fmt.Errorf("failed to create zstd encoder: %w", err)
	}

	tarStderr := newSlogWriter(engine.logger, slog.LevelWarn, "tar")
	sslStderr := newSlogWriter(engine.logger, slog.LevelWarn, "openssl")
	sshStderr := newSlogWriter(engine.logger, slog.LevelWarn, "ssh")

	tarCommand.SetStdout(zstdEncoder)
	tarCommand.SetStderr(tarStderr)
	sslCommand.SetStdin(sslIn.Reader)
	sslCommand.SetStdout(sshIn.Writer)
	sslCommand.SetStderr(sslStderr)
	sshCommand.SetStdin(sshIn.Reader)
	sshCommand.SetStderr(sshStderr)

	type startedStage struct {
		process Process
		stderr  *slogWriter
	}
	var started []startedStage
	cleanupOnStartFailure := func() {
		cancelPipeline()
		closeRemainingPipes()
		for _, s := range started {
			_ = s.process.Wait()
			s.stderr.Flush()
		}
	}

	if err := tarCommand.Start(); err != nil {
		cleanupOnStartFailure()
		return fmt.Errorf("failed to start tar stage: %w", err)
	}
	started = append(started, startedStage{process: tarCommand, stderr: tarStderr})

	if err := sslCommand.Start(); err != nil {
		cleanupOnStartFailure()
		return fmt.Errorf("failed to start openssl stage: %w", err)
	}
	started = append(started, startedStage{process: sslCommand, stderr: sslStderr})
	if sslIn.CloseChildAfter {
		_ = sslIn.Reader.Close()
		sslIn.Reader = nil
	}
	if sshIn.CloseChildAfter {
		_ = sshIn.Writer.Close()
		sshIn.Writer = nil
	}

	if err := sshCommand.Start(); err != nil {
		cleanupOnStartFailure()
		return fmt.Errorf("failed to start ssh stage: %w", err)
	}
	if sshIn.CloseChildAfter {
		_ = sshIn.Reader.Close()
		sshIn.Reader = nil
	}

	sslInWriter := sslIn.Writer
	var (
		closeSSLInOnce sync.Once
		sslInCloseErr  error
	)
	closeSSLIn := func() error {
		closeSSLInOnce.Do(func() {
			sslInCloseErr = sslInWriter.Close()
		})
		return sslInCloseErr
	}

	stopCancelClose := context.AfterFunc(pipelineCtx, func() {
		_ = closeSSLIn()
	})
	defer stopCancelClose()

	// stageErrs slots: [0: tar, 1: zstd, 2: openssl, 3: ssh].
	stageErrs := make([]error, 4)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		err := tarCommand.Wait()
		tarStderr.Flush()
		if err != nil {
			if isTarFilesChangedWarning(err) {
				engine.logger.Warn("tar reported files changed while reading; archive is complete", "error", err)
			} else {
				cancelPipeline()
				_ = closeSSLIn()
				stageErrs[0] = fmt.Errorf("tar stage failed: %w", err)
				return
			}
		}

		closeErr := zstdEncoder.Close()
		if err := closeSSLIn(); closeErr == nil {
			closeErr = err
		}
		if closeErr != nil {
			cancelPipeline()
			stageErrs[1] = fmt.Errorf("zstd stage failed: %w", closeErr)
		}
	}()

	waitSubprocess := func(idx int, name string, proc Process, stderr *slogWriter) {
		defer wg.Done()
		err := proc.Wait()
		stderr.Flush()
		if err != nil {
			cancelPipeline()
			stageErrs[idx] = fmt.Errorf("%s stage failed: %w", name, err)
		}
	}

	wg.Add(2)
	go waitSubprocess(2, "openssl", sslCommand, sslStderr)
	go waitSubprocess(3, "ssh", sshCommand, sshStderr)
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
// outranks signal-terminated upstream stages (SIGPIPE/SIGKILL) or in-process
// zstd write errors, falling back to any stage error.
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
