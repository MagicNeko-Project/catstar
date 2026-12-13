package strategies

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultProcessWaitDelay = 5 * time.Second

// PipePair holds both ends of an inter-process pipe.
// When CloseChildAfter is true (OS pipes), the parent closes each end once the
// child process inheriting it has started so EOF and EPIPE propagate cleanly.
type PipePair struct {
	Reader          io.ReadCloser
	Writer          io.WriteCloser
	CloseChildAfter bool
}

// Process abstracts command execution capabilities.
type Process interface {
	Start() error
	Wait() error
	SetStdin(io.Reader)
	SetStdout(io.Writer)
	SetStderr(io.Writer)
	SetEnv([]string)
}

// CommandFactory creates Process instances and inter-process pipes.
type CommandFactory interface {
	Create(ctx context.Context, commandName string, arguments ...string) Process
	CreatePipe() (PipePair, error)
}

type DefaultCommandFactory struct {
	logger    *slog.Logger
	waitDelay time.Duration
}

func NewDefaultCommandFactory(logger *slog.Logger) *DefaultCommandFactory {
	return &DefaultCommandFactory{
		logger:    logger,
		waitDelay: defaultProcessWaitDelay,
	}
}

func (factory *DefaultCommandFactory) CreatePipe() (PipePair, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return PipePair{}, err
	}
	return PipePair{
		Reader:          reader,
		Writer:          writer,
		CloseChildAfter: true,
	}, nil
}

func (factory *DefaultCommandFactory) Create(ctx context.Context, commandName string, arguments ...string) Process {
	command := exec.CommandContext(ctx, commandName, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	waitDelay := factory.waitDelay
	if waitDelay <= 0 {
		waitDelay = defaultProcessWaitDelay
	}
	command.WaitDelay = waitDelay

	return &defaultProcess{
		command: command,
		logger:  factory.logger,
	}
}

type defaultProcess struct {
	command *exec.Cmd
	logger  *slog.Logger
}

func (process *defaultProcess) Start() error {
	process.logger.Debug("Starting process", "command", process.command.Path, "arguments", process.command.Args)
	return process.command.Start()
}

func (process *defaultProcess) Wait() error {
	err := process.command.Wait()
	if err != nil {
		process.logger.Error("Process exited with error", "command", process.command.Path, "error", err)
	} else {
		process.logger.Debug("Process exited cleanly", "command", process.command.Path)
	}
	return err
}

func (process *defaultProcess) SetStdin(reader io.Reader) {
	process.command.Stdin = reader
}

func (process *defaultProcess) SetStdout(writer io.Writer) {
	process.command.Stdout = writer
}

func (process *defaultProcess) SetStderr(writer io.Writer) {
	process.command.Stderr = writer
}

func (process *defaultProcess) SetEnv(environmentVariables []string) {
	process.command.Env = environmentVariables
}

func runSimpleCommand(
	ctx context.Context,
	factory CommandFactory,
	logger *slog.Logger,
	environmentVariables []string,
	commandName string,
	arguments ...string,
) error {
	process := factory.Create(ctx, commandName, arguments...)
	if len(environmentVariables) > 0 {
		process.SetEnv(environmentVariables)
	}

	outputWriter := newSlogWriter(logger, slog.LevelInfo, commandName)
	process.SetStdout(outputWriter)
	process.SetStderr(outputWriter)

	if err := process.Start(); err != nil {
		return err
	}
	err := process.Wait()
	outputWriter.Flush()
	return err
}

const (
	maxSlogLineBytes        = 64 * 1024
	slogLineTruncatedSuffix = " ... [truncated]"
)

type slogWriter struct {
	mutex     sync.Mutex
	logger    *slog.Logger
	level     slog.Level
	prefix    string
	maxLine   int
	buf       bytes.Buffer
	truncated bool
}

func newSlogWriter(logger *slog.Logger, level slog.Level, prefix string) *slogWriter {
	return newBoundedSlogWriter(logger, level, prefix, maxSlogLineBytes)
}

func newBoundedSlogWriter(logger *slog.Logger, level slog.Level, prefix string, maxLine int) *slogWriter {
	if maxLine <= 0 {
		maxLine = maxSlogLineBytes
	}
	return &slogWriter{logger: logger, level: level, prefix: prefix, maxLine: maxLine}
}

func (writer *slogWriter) emitLocked() {
	if writer.buf.Len() == 0 && !writer.truncated {
		return
	}
	line := strings.TrimRight(writer.buf.String(), "\r")
	if writer.truncated {
		line += slogLineTruncatedSuffix
	}
	writer.buf.Reset()
	writer.truncated = false
	if line != "" {
		writer.logger.Log(context.Background(), writer.level, "Process Output", "command", writer.prefix, "output", line)
	}
}

func (writer *slogWriter) Write(payload []byte) (int, error) {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()

	rem := payload
	for len(rem) > 0 {
		nl := bytes.IndexByte(rem, '\n')
		segment := rem
		hasNewline := false
		if nl >= 0 {
			segment = rem[:nl]
			hasNewline = true
			// Ignore a single trailing CR on CRLF line endings before applying the byte cap.
			if len(segment) > 0 && segment[len(segment)-1] == '\r' {
				segment = segment[:len(segment)-1]
			}
		}

		if !writer.truncated {
			space := writer.maxLine - writer.buf.Len()
			if len(segment) > space {
				if space > 0 {
					writer.buf.Write(segment[:space])
				}
				writer.truncated = true
			} else {
				writer.buf.Write(segment)
			}
		}

		if hasNewline {
			writer.emitLocked()
			rem = rem[nl+1:]
		} else {
			break
		}
	}
	return len(payload), nil
}

func (writer *slogWriter) Flush() {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	writer.emitLocked()
}
