package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/rcloneconf"
)

const inspectUsage = `Usage: rcrypt inspect [flags] [FILE]

Inspect an encrypted file or stdin header without needing any password.
Verifies the header magic, extracts the 24-byte nonce, and computes exact
plaintext size and block count when file size is known.

Exits with status 0 if the header and framing are valid, or 1 otherwise.

Flags:
`

func (a *App) runInspect(ctx context.Context, args []string) int {
	fs := newFlagSet("inspect", a.Stderr)
	var (
		mf      magicFlags
		keyfile string
		asJSON  bool
	)
	mf.register(fs)
	fs.StringVarP(&keyfile, "keyfile", "k", "", "Read expected magic_hex from a JSON keyfile (password is ignored)")
	fs.BoolVar(&asJSON, "json", false, "Output inspection result as JSON")

	if err := fs.Parse(args); err != nil {
		return handleParseErr(a, fs, inspectUsage, err)
	}
	inputArg, useStdin, err := resolveInputArg(fs.Args())
	if err != nil {
		return a.fail(err)
	}
	if fs.Changed("keyfile") && keyfile == "" {
		return a.fail(errUsage("--keyfile must not be empty"))
	}
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}

	var keyfileMagic crypt.Magic
	if keyfile != "" {
		kf, insecurePerms, err := rcloneconf.LoadKeyfile(keyfile)
		if err != nil {
			return a.fail(err)
		}
		if insecurePerms {
			_, _ = fmt.Fprintf(a.Stderr, "warning: keyfile %q has group/other permissions set (recommended 0600)\n", keyfile)
		}
		keyfileMagic, err = kf.Magic()
		if err != nil {
			return a.fail(err)
		}
	}

	expectedMagic, err := mf.resolve(fs, a, keyfileMagic)
	if err != nil {
		return a.fail(err)
	}

	var (
		in        io.Reader
		totalSize int64 = -1
	)
	if useStdin {
		var stopIn func()
		in, stopIn = cancelableReader(ctx, a.Stdin)
		defer stopIn()
	} else {
		f, err := openFileWithContext(ctx, func() (*os.File, error) {
			return os.Open(inputArg)
		})
		if err != nil {
			if ctx.Err() != nil {
				return a.fail(ctx.Err())
			}
			return a.fail(fmt.Errorf("failed to open %q: %w", inputArg, err))
		}
		defer f.Close()
		info, statErr := f.Stat()
		if statErr == nil && info.IsDir() {
			return a.fail(fmt.Errorf("input path %q is a directory", inputArg))
		}
		var stopIn func()
		in, stopIn = cancelableReader(ctx, f)
		defer stopIn()
		if statErr == nil && info.Mode().IsRegular() {
			totalSize = info.Size()
		}
	}

	res, err := crypt.Inspect(in, totalSize, expectedMagic)
	if err != nil {
		if ctx.Err() != nil {
			return a.fail(ctx.Err())
		}
		return a.fail(err)
	}

	if asJSON {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return a.fail(fmt.Errorf("failed to encode JSON: %w", err))
		}
	} else {
		a.printInspectText(res)
	}

	if !res.Valid {
		return exitErr
	}
	return exitOK
}

func (a *App) printInspectText(res *crypt.InspectResult) {
	status := "valid"
	if !res.Valid {
		status = "invalid"
	}
	_, _ = fmt.Fprintf(a.Stdout, "Status:         %s\n", status)
	if res.MagicLength == 0 {
		_, _ = fmt.Fprintln(a.Stdout, "Magic:          none (0 bytes)")
	} else {
		_, _ = fmt.Fprintf(a.Stdout, "Magic Match:    %t\n", res.MagicMatch)
		_, _ = fmt.Fprintf(a.Stdout, "Expected Magic: 0x%s (%d bytes)\n", res.ExpectedMagicHex, res.MagicLength)
		_, _ = fmt.Fprintf(a.Stdout, "Actual Magic:   0x%s (%q)\n", res.ActualMagicHex, res.ActualMagicASCII)
	}
	_, _ = fmt.Fprintf(a.Stdout, "Header Size:    %d bytes\n", res.HeaderSize)
	if res.NonceHex != "" {
		_, _ = fmt.Fprintf(a.Stdout, "Nonce:          %s\n", res.NonceHex)
	}
	if res.EncryptedSize != nil {
		_, _ = fmt.Fprintf(a.Stdout, "Encrypted Size: %d bytes\n", *res.EncryptedSize)
	}
	if res.DecryptedSize != nil {
		_, _ = fmt.Fprintf(a.Stdout, "Decrypted Size: %d bytes\n", *res.DecryptedSize)
	}
	if res.BlockCount != nil {
		_, _ = fmt.Fprintf(a.Stdout, "Blocks (64KiB): %d\n", *res.BlockCount)
	}
	if res.Issue != "" {
		_, _ = fmt.Fprintf(a.Stdout, "Issue:          %s\n", res.Issue)
	}
}
