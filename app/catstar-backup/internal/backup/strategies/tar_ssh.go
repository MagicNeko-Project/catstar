package strategies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"filippo.io/age"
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

// TarSSHEngine runs a streaming backup pipeline:
//   - age mode:     tar | in-process zstd | in-process age | ssh
//   - openssl mode: tar | in-process zstd | openssl | ssh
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

	if err := config.ValidateTarSSH(engine.config); err != nil {
		return err
	}

	timestampLayout := engine.config.TimestampFormat
	if timestampLayout == "" {
		timestampLayout = defaultTarTimestampFormat
	}
	formattedTimestamp := engine.clockProvider.Now().Format(timestampLayout)
	targetFileName := strings.ReplaceAll(engine.config.FileName, "{timestamp}", formattedTimestamp)

	switch engine.config.EncryptionMode() {
	case config.TarSSHEncryptionAgeRecipients, config.TarSSHEncryptionAgePassphrase:
		return engine.executeAgePipeline(ctx, targetFileName)
	case config.TarSSHEncryptionOpenSSL:
		return engine.executeOpenSSLPipeline(ctx, targetFileName)
	default:
		return fmt.Errorf("unsupported tar_ssh encryption mode %q", engine.config.EncryptionMode())
	}
}

func (engine *TarSSHEngine) newTarCommand(ctx context.Context) Process {
	return engine.commandFactory.Create(ctx, "tar", "-c", "--xattrs", "--acls", "--numeric-owner", "--one-file-system", "--", engine.config.Target)
}

func (engine *TarSSHEngine) newSSHCommand(ctx context.Context, targetFileName string) Process {
	return engine.commandFactory.Create(ctx, "ssh", "-T", "-o", "BatchMode=yes", "--", engine.config.SSHServer, "cat > "+shellQuote(targetFileName))
}

func buildAgeRecipients(cfg *config.TarSSHConfig) ([]age.Recipient, error) {
	switch cfg.EncryptionMode() {
	case config.TarSSHEncryptionAgeRecipients:
		recipients := make([]age.Recipient, 0, len(cfg.AgeRecipients))
		for _, raw := range cfg.AgeRecipients {
			parsed, err := age.ParseX25519Recipient(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid age recipient %q: %w", raw, err)
			}
			recipients = append(recipients, parsed)
		}
		return recipients, nil
	case config.TarSSHEncryptionAgePassphrase:
		recipient, err := age.NewScryptRecipient(cfg.AgePassphrase)
		if err != nil {
			return nil, fmt.Errorf("failed to create age scrypt recipient: %w", err)
		}
		return []age.Recipient{recipient}, nil
	default:
		return nil, fmt.Errorf("tar_ssh config is not configured for age encryption")
	}
}

func (engine *TarSSHEngine) executeAgePipeline(ctx context.Context, targetFileName string) error {
	recipients, err := buildAgeRecipients(engine.config)
	if err != nil {
		return err
	}

	pipelineCtx, cancelPipeline := context.WithCancel(ctx)
	defer cancelPipeline()

	tarCommand := engine.newTarCommand(pipelineCtx)
	sshCommand := engine.newSSHCommand(pipelineCtx, targetFileName)

	sshIn, err := engine.commandFactory.CreatePipe()
	if err != nil {
		return fmt.Errorf("failed to create age -> ssh pipe: %w", err)
	}

	tarStderr := newSlogWriter(engine.logger, slog.LevelWarn, "tar")
	sshStderr := newSlogWriter(engine.logger, slog.LevelWarn, "ssh")
	tarCommand.SetStderr(tarStderr)
	sshCommand.SetStdin(sshIn.Reader)
	sshCommand.SetStderr(sshStderr)

	// Start ssh before age.Encrypt because age.Encrypt writes the file header
	// synchronously and would block on an unbuffered pipe if ssh were not reading.
	if err := sshCommand.Start(); err != nil {
		_ = sshIn.Reader.Close()
		_ = sshIn.Writer.Close()
		return fmt.Errorf("failed to start ssh stage: %w", err)
	}
	if sshIn.CloseChildAfter {
		_ = sshIn.Reader.Close()
		sshIn.Reader = nil
	}

	sshInWriter := sshIn.Writer
	var (
		closeSSHInOnce sync.Once
		sshInCloseErr  error
	)
	closeSSHIn := func() error {
		closeSSHInOnce.Do(func() {
			sshInCloseErr = sshInWriter.Close()
		})
		return sshInCloseErr
	}

	stopCancelClose := context.AfterFunc(pipelineCtx, func() {
		_ = closeSSHIn()
	})
	defer stopCancelClose()

	abortWithSSH := func() error {
		cancelPipeline()
		_ = closeSSHIn()
		sshErr := sshCommand.Wait()
		sshStderr.Flush()
		return sshErr
	}

	ageWriter, err := age.Encrypt(sshInWriter, recipients...)
	if err != nil {
		sshErr := abortWithSSH()
		if sshErr != nil && hasPositiveExitCode(sshErr) {
			rootErr := fmt.Errorf("ssh stage failed: %w", sshErr)
			engine.logger.Error("Tar SSH Pipeline failed", "error", rootErr)
			return fmt.Errorf("pipeline execution failure: %w", rootErr)
		}
		rootErr := fmt.Errorf("age stage failed: %w", err)
		engine.logger.Error("Tar SSH Pipeline failed", "error", rootErr)
		return fmt.Errorf("pipeline execution failure: %w", rootErr)
	}

	// Synchronous single-threaded encoding avoids background encoder goroutines,
	// keeping early-abort paths leak-free and RSS bounded regardless of host CPU count.
	zstdEncoder, err := zstd.NewWriter(ageWriter, zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = abortWithSSH()
		return fmt.Errorf("failed to create zstd encoder: %w", err)
	}
	tarCommand.SetStdout(zstdEncoder)

	if err := tarCommand.Start(); err != nil {
		_ = abortWithSSH()
		return fmt.Errorf("failed to start tar stage: %w", err)
	}

	// stageErrs slots: [0: tar, 1: zstd, 2: age, 3: ssh].
	stageErrs := make([]error, 4)
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		err := tarCommand.Wait()
		tarStderr.Flush()
		if err != nil {
			if isTarFilesChangedWarning(err) {
				engine.logger.Warn("tar reported files changed while reading; archive is complete", "error", err)
			} else {
				cancelPipeline()
				_ = closeSSHIn()
				stageErrs[0] = fmt.Errorf("tar stage failed: %w", err)
				return
			}
		}

		if err := zstdEncoder.Close(); err != nil {
			cancelPipeline()
			_ = closeSSHIn()
			stageErrs[1] = fmt.Errorf("zstd stage failed: %w", err)
			return
		}

		ageCloseErr := ageWriter.Close()
		if err := closeSSHIn(); ageCloseErr == nil {
			ageCloseErr = err
		}
		if ageCloseErr != nil {
			cancelPipeline()
			stageErrs[2] = fmt.Errorf("age stage failed: %w", ageCloseErr)
		}
	}()

	go func() {
		defer wg.Done()
		err := sshCommand.Wait()
		sshStderr.Flush()
		if err != nil {
			cancelPipeline()
			stageErrs[3] = fmt.Errorf("ssh stage failed: %w", err)
		}
	}()
	wg.Wait()

	if rootErr := selectPipelineError(stageErrs); rootErr != nil {
		engine.logger.Error("Tar SSH Pipeline failed", "error", rootErr)
		return fmt.Errorf("pipeline execution failure: %w", rootErr)
	}

	engine.logger.Info("Tar SSH Pipeline completed successfully")
	return nil
}

func (engine *TarSSHEngine) executeOpenSSLPipeline(ctx context.Context, targetFileName string) error {
	pipelineCtx, cancelPipeline := context.WithCancel(ctx)
	defer cancelPipeline()

	tarCommand := engine.newTarCommand(pipelineCtx)
	sslCommand := engine.commandFactory.Create(pipelineCtx, "openssl", "enc", "-"+engine.config.OpenSSLType, "-pbkdf2", "-salt", "-pass", "env:CATSTAR_SSL_PASS")
	sshCommand := engine.newSSHCommand(pipelineCtx, targetFileName)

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
