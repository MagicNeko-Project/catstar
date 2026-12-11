package strategies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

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

// FormatTarFileName expands bash-style %(<strftime>)T placeholders and standard
// strftime tokens (%Y, %y, %m, %d, %H, %M, %S, %F, %T, %s, %z, %Z, %%).
// Unknown format specifiers return an error instead of silently remaining literal.
func FormatTarFileName(template string, timestamp time.Time) (string, error) {
	var out strings.Builder
	out.Grow(len(template) + 16)

	for i := 0; i < len(template); {
		if template[i] != '%' {
			out.WriteByte(template[i])
			i++
			continue
		}
		if i+1 >= len(template) {
			return "", fmt.Errorf("trailing '%%' in filename template %q", template)
		}
		if template[i+1] == '(' {
			end := strings.Index(template[i+2:], ")T")
			if end < 0 {
				return "", fmt.Errorf("unclosed '%%(... )T' placeholder in filename template %q", template)
			}
			inner := template[i+2 : i+2+end]
			expanded, err := expandStrftime(inner, timestamp)
			if err != nil {
				return "", fmt.Errorf("invalid time format in %q: %w", template, err)
			}
			out.WriteString(expanded)
			i += 2 + end + 2
			continue
		}

		token, err := expandStrftimeToken(template[i+1], timestamp)
		if err != nil {
			return "", fmt.Errorf("invalid format specifier in %q: %w", template, err)
		}
		out.WriteString(token)
		i += 2
	}

	return out.String(), nil
}

func expandStrftime(format string, timestamp time.Time) (string, error) {
	var out strings.Builder
	for i := 0; i < len(format); {
		if format[i] != '%' {
			out.WriteByte(format[i])
			i++
			continue
		}
		if i+1 >= len(format) {
			return "", fmt.Errorf("trailing '%%' in strftime format %q", format)
		}
		token, err := expandStrftimeToken(format[i+1], timestamp)
		if err != nil {
			return "", err
		}
		out.WriteString(token)
		i += 2
	}
	return out.String(), nil
}

func expandStrftimeToken(spec byte, timestamp time.Time) (string, error) {
	switch spec {
	case '%':
		return "%", nil
	case 'Y':
		return timestamp.Format("2006"), nil
	case 'y':
		return timestamp.Format("06"), nil
	case 'm':
		return timestamp.Format("01"), nil
	case 'd':
		return timestamp.Format("02"), nil
	case 'H':
		return timestamp.Format("15"), nil
	case 'M':
		return timestamp.Format("04"), nil
	case 'S':
		return timestamp.Format("05"), nil
	case 'F':
		return timestamp.Format("2006-01-02"), nil
	case 'T':
		return timestamp.Format("15:04:05"), nil
	case 's':
		return strconv.FormatInt(timestamp.Unix(), 10), nil
	case 'z':
		return timestamp.Format("-0700"), nil
	case 'Z':
		return timestamp.Format("MST"), nil
	default:
		return "", fmt.Errorf("unsupported strftime specifier '%%%c'", spec)
	}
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

	targetFileName, err := FormatTarFileName(engine.config.FileName, engine.clockProvider.Now())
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
