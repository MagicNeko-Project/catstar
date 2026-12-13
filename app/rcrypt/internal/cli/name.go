package cli

import (
	"context"
	"fmt"
)

const nameUsage = `Usage: rcrypt name <enc|dec> [flags] <PATH>

Encrypt or decrypt a filename or slash-separated path using rclone crypt rules.

Flags:
`

func (a *App) runName(ctx context.Context, args []string) int {
	fs := newFlagSet("name", a.Stderr)
	var (
		cf    cipherFlags
		isDir bool
	)
	cf.register(fs, false)
	fs.BoolVar(&isDir, "dir", false, "Transform path as a directory path (no file suffix in off mode)")

	if len(args) == 0 {
		_, _ = fmt.Fprint(a.Stderr, nameUsage)
		fs.SetOutput(a.Stderr)
		fs.PrintDefaults()
		return exitUsage
	}
	if args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprint(a.Stdout, nameUsage)
		fs.SetOutput(a.Stdout)
		fs.PrintDefaults()
		return exitOK
	}

	var encrypt bool
	switch args[0] {
	case "enc", "encrypt", "e":
		encrypt = true
	case "dec", "decrypt", "d":
		encrypt = false
	default:
		return a.fail(errUsagef("expected action 'enc' or 'dec', got %q", args[0]))
	}

	if err := fs.Parse(args[1:]); err != nil {
		return handleParseErr(a, fs, nameUsage, err)
	}
	if fs.NArg() != 1 {
		return a.fail(errUsage("expected exactly one path argument"))
	}
	target := fs.Arg(0)

	c, err := cf.buildCipher(ctx, fs, a, false, false)
	if err != nil {
		return a.fail(err)
	}
	defer c.Zero()

	var result string
	switch {
	case encrypt && isDir:
		result, err = c.EncryptDirName(target)
	case encrypt && !isDir:
		result, err = c.EncryptFileName(target)
	case !encrypt && isDir:
		result, err = c.DecryptDirName(target)
	default:
		result, err = c.DecryptFileName(target)
	}
	if err != nil {
		return a.fail(err)
	}

	_, _ = fmt.Fprintln(a.Stdout, result)
	return exitOK
}
