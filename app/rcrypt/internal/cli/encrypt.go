package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
)

const (
	encryptUsage = `Usage: rcrypt encrypt [flags] [FILE]

Encrypt FILE (or stdin when FILE is omitted or "-") into rclone-crypt stream format.
Outputs ciphertext to stdout unless -o/--output or -N/--encrypt-name is given.

Flags:
`
	decryptUsage = `Usage: rcrypt decrypt [flags] [FILE]

Decrypt FILE (or stdin when FILE is omitted or "-") from rclone-crypt stream format.
Outputs plaintext to stdout unless -o/--output or -N/--decrypt-name is given.

Flags:
`
)

func resolveInputArg(args []string) (path string, useStdin bool, err error) {
	switch len(args) {
	case 0:
		return "", true, nil
	case 1:
		if args[0] == "" {
			return "", false, errUsage("input file path must not be empty (omit or use '-' for stdin)")
		}
		if args[0] == "-" {
			return "", true, nil
		}
		return args[0], false, nil
	default:
		return "", false, errUsage("expected at most one input file argument")
	}
}

func (a *App) runEncrypt(ctx context.Context, args []string) int {
	fs := newFlagSet("encrypt", a.Stderr)
	var (
		cf          cipherFlags
		outputPath  string
		encryptName bool
		force       bool
	)
	cf.register(fs, true)
	fs.StringVarP(&outputPath, "output", "o", "", "Output file path ('-' for stdout)")
	fs.BoolVarP(&encryptName, "encrypt-name", "N", false, "Write output beside input file using its encrypted filename")
	fs.BoolVarP(&force, "force", "f", false, "Overwrite existing output file")

	if err := fs.Parse(args); err != nil {
		return handleParseErr(a, fs, encryptUsage, err)
	}
	inputArg, useStdin, err := resolveInputArg(fs.Args())
	if err != nil {
		return a.fail(err)
	}
	outputChanged := fs.Changed("output")
	if outputChanged && outputPath == "" {
		return a.fail(errUsage("--output path must not be empty (use '-' for stdout)"))
	}
	if encryptName && outputChanged {
		return a.fail(errUsage("--encrypt-name (-N) and --output (-o) are mutually exclusive"))
	}
	if encryptName && useStdin {
		return a.fail(errUsage("--encrypt-name (-N) requires a file path argument, not stdin"))
	}

	c, err := cf.buildCipher(ctx, fs, a, true, true)
	if err != nil {
		return a.fail(err)
	}
	defer c.Zero()

	toStdout := !encryptName && (!outputChanged || outputPath == "-")
	if encryptName {
		base := filepath.Base(inputArg)
		encBase, err := c.EncryptFileName(base)
		if err != nil {
			return a.fail(fmt.Errorf("failed to encrypt filename %q: %w", base, err))
		}
		if err := crypt.ValidateSafeBaseName(encBase); err != nil {
			return a.fail(err)
		}
		if encBase == base {
			return a.fail(fmt.Errorf("--encrypt-name produced the same filename %q as input (use -o to specify an output path)", encBase))
		}
		outputPath = filepath.Join(filepath.Dir(inputArg), encBase)
	}

	if err := a.streamTransform(ctx, inputArg, useStdin, outputPath, toStdout, force, func(in io.Reader, _ *os.File) (io.Reader, error) {
		return c.NewEncryptReader(in)
	}); err != nil {
		return a.fail(err)
	}
	return exitOK
}

func (a *App) runDecrypt(ctx context.Context, args []string) int {
	fs := newFlagSet("decrypt", a.Stderr)
	var (
		cf          cipherFlags
		outputPath  string
		decryptName bool
		force       bool
		rangeSpec   string
	)
	cf.register(fs, true)
	fs.StringVarP(&outputPath, "output", "o", "", "Output file path ('-' for stdout)")
	fs.BoolVarP(&decryptName, "decrypt-name", "N", false, "Write output beside input file using its decrypted filename")
	fs.BoolVarP(&force, "force", "f", false, "Overwrite existing output file")
	fs.StringVar(&rangeSpec, "range", "", "Decrypt inclusive plaintext byte range START-END or START- (requires seekable file input)")

	if err := fs.Parse(args); err != nil {
		return handleParseErr(a, fs, decryptUsage, err)
	}
	inputArg, useStdin, err := resolveInputArg(fs.Args())
	if err != nil {
		return a.fail(err)
	}
	outputChanged := fs.Changed("output")
	if outputChanged && outputPath == "" {
		return a.fail(errUsage("--output path must not be empty (use '-' for stdout)"))
	}
	if decryptName && outputChanged {
		return a.fail(errUsage("--decrypt-name (-N) and --output (-o) are mutually exclusive"))
	}
	if decryptName && useStdin {
		return a.fail(errUsage("--decrypt-name (-N) requires a file path argument, not stdin"))
	}

	var (
		useRange    bool
		rangeOffset int64
		rangeLength int64
	)
	if fs.Changed("range") {
		rangeOffset, rangeLength, err = parseByteRange(rangeSpec)
		if err != nil {
			return a.fail(errUsage(err.Error()))
		}
		if useStdin {
			return a.fail(errUsage("--range requires a seekable file argument, not stdin"))
		}
		useRange = true
	}

	c, err := cf.buildCipher(ctx, fs, a, false, true)
	if err != nil {
		return a.fail(err)
	}
	defer c.Zero()

	toStdout := !decryptName && (!outputChanged || outputPath == "-")
	if decryptName {
		base := filepath.Base(inputArg)
		decBase, err := c.DecryptFileName(base)
		if err != nil {
			return a.fail(fmt.Errorf("failed to decrypt filename %q: %w", base, err))
		}
		if err := crypt.ValidateSafeBaseName(decBase); err != nil {
			return a.fail(err)
		}
		outputPath = filepath.Join(filepath.Dir(inputArg), decBase)
	}

	if err := a.streamTransform(ctx, inputArg, useStdin, outputPath, toStdout, force, func(in io.Reader, inFile *os.File) (io.Reader, error) {
		if !useRange {
			return c.NewDecryptReader(in)
		}
		if inFile == nil {
			return nil, errors.New("--range requires a seekable file input")
		}
		info, err := inFile.Stat()
		if err != nil {
			return nil, fmt.Errorf("failed to stat input file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("--range requires a seekable regular file input")
		}
		return c.NewDecryptRangeReader(inFile, rangeOffset, rangeLength)
	}); err != nil {
		return a.fail(err)
	}
	return exitOK
}

// parseByteRange parses inclusive HTTP-style ranges:
// "0-99" -> offset=0, length=100; "100-" -> offset=100, length=-1 (to EOF).
func parseByteRange(spec string) (offset, length int64, err error) {
	startStr, endStr, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok || startStr == "" {
		return 0, 0, fmt.Errorf("invalid --range %q (expected START-END or START-)", spec)
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid --range start %q", startStr)
	}
	if endStr == "" {
		return start, -1, nil
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < 0 {
		return 0, 0, fmt.Errorf("invalid --range end %q", endStr)
	}
	if end < start {
		return 0, 0, fmt.Errorf("invalid --range %q: end (%d) < start (%d)", spec, end, start)
	}
	diff := end - start
	if diff == math.MaxInt64 {
		return 0, 0, fmt.Errorf("invalid --range %q: range length overflows int64", spec)
	}
	return start, diff + 1, nil
}

func (a *App) streamTransform(
	ctx context.Context,
	inputArg string,
	useStdin bool,
	outputPath string,
	toStdout bool,
	force bool,
	wrap func(in io.Reader, inFile *os.File) (io.Reader, error),
) error {
	var (
		inReader io.Reader
		inFile   *os.File
		inInfo   os.FileInfo
	)
	if useStdin {
		var stopIn func()
		inReader, stopIn = cancelableReader(ctx, a.Stdin)
		defer stopIn()
	} else {
		f, err := openFileWithContext(ctx, func() (*os.File, error) {
			return os.Open(inputArg)
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("failed to open input %q: %w", inputArg, err)
		}
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("failed to stat input %q: %w", inputArg, statErr)
		}
		if info.IsDir() {
			_ = f.Close()
			return fmt.Errorf("input path %q is a directory", inputArg)
		}
		inFile = f
		inInfo = info
		var stopIn func()
		inReader, stopIn = cancelableReader(ctx, f)
		defer func() {
			stopIn()
			if inFile != nil {
				_ = inFile.Close()
			}
		}()
	}

	// Pre-flight output path validation before streaming.
	var (
		streamDirect = false
		sameFile     = false
		outInfo      os.FileInfo
		outStatErr   error
	)
	if !toStdout {
		_, lstatErr := os.Lstat(outputPath)
		if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
			return fmt.Errorf("failed to inspect output %q: %w", outputPath, lstatErr)
		}
		outInfo, outStatErr = os.Stat(outputPath)
		if outStatErr != nil && !errors.Is(outStatErr, os.ErrNotExist) {
			return fmt.Errorf("failed to inspect output %q: %w", outputPath, outStatErr)
		}
		if outStatErr == nil && outInfo.IsDir() {
			return fmt.Errorf("output path %q is a directory", outputPath)
		}
		if outStatErr == nil && !outInfo.Mode().IsRegular() {
			// Devices, FIFOs, /dev/null, /dev/stdout: stream directly without renaming.
			streamDirect = true
		} else {
			// Regular file or dangling symlink.
			if lstatErr == nil && !force {
				return fmt.Errorf("output file %q already exists (use --force to overwrite)", outputPath)
			}
			sameFile = outStatErr == nil && inInfo != nil && os.SameFile(inInfo, outInfo)
		}
	}

	transformed, err := wrap(inReader, inFile)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	if toStdout {
		outWriter, stopOut := cancelableWriter(ctx, a.Stdout)
		defer stopOut()
		return copyWithContext(ctx, outWriter, transformed)
	}

	if streamDirect {
		outFile, err := openFileWithContext(ctx, func() (*os.File, error) {
			return os.OpenFile(outputPath, os.O_WRONLY, 0)
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("failed to open output %q: %w", outputPath, err)
		}
		outWriter, stopOut := cancelableWriter(ctx, outFile)
		copyErr := copyWithContext(ctx, outWriter, transformed)
		stopOut()
		closeErr := outFile.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}

	// Atomic regular-file write via 0600 temp file in destination directory.
	dir := filepath.Dir(outputPath)
	tmp, err := os.CreateTemp(dir, ".rcrypt-tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set temp file permissions: %w", err)
	}
	if err := copyWithContext(ctx, tmp, transformed); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}

	if sameFile && inFile != nil {
		_ = inFile.Close()
		inFile = nil
	}

	if !force {
		// Atomic no-clobber publication via hardlink + unlink avoids TOCTOU overwrite races.
		if linkErr := os.Link(tmpPath, outputPath); linkErr == nil {
			_ = os.Remove(tmpPath)
			cleanup = false
			return nil
		} else if errors.Is(linkErr, os.ErrExist) {
			return fmt.Errorf("output file %q already exists (use --force to overwrite)", outputPath)
		} else if !errors.Is(linkErr, syscall.EPERM) && !errors.Is(linkErr, syscall.ENOTSUP) && !errors.Is(linkErr, syscall.EXDEV) {
			return fmt.Errorf("failed to publish output %q: %w", outputPath, linkErr)
		}
	}

	if err := os.Rename(tmpPath, outputPath); err != nil {
		return fmt.Errorf("failed to write output %q: %w", outputPath, err)
	}
	cleanup = false
	return nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, crypt.BlockDataSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			written, writeErr := dst.Write(buf[:n])
			if writeErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if readErr != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
