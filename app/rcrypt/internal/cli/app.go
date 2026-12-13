package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/obscure"
	"github.com/MagicNeko-Project/rcrypt/internal/rcloneconf"
)

const (
	exitOK    = 0
	exitErr   = 1
	exitUsage = 2
)

type usageError struct {
	err error
}

func (u *usageError) Error() string { return u.err.Error() }
func (u *usageError) Unwrap() error { return u.err }

func errUsage(msg string) error {
	return &usageError{err: errors.New(msg)}
}

func errUsagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

func (a *App) fail(err error) int {
	_, _ = fmt.Fprintf(a.Stderr, "error: %v\n", err)
	if _, ok := errors.AsType[*usageError](err); ok {
		return exitUsage
	}
	return exitErr
}

// App encapsulates CLI dependencies so commands can be tested deterministically
// without mutating process globals or touching a controlling terminal.
type App struct {
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	LookupEnv    func(string) (string, bool)
	ReadPassword func(ctx context.Context, prompt string) (string, error)
	Version      string
}

// NewDefaultApp constructs an App wired to standard OS I/O, environment, and /dev/tty password prompts.
func NewDefaultApp(version string) *App {
	app := &App{
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		LookupEnv: os.LookupEnv,
		Version:   version,
	}
	app.ReadPassword = app.readPasswordFromTTY
	return app
}

func (a *App) lookupEnv(key string) (string, bool) {
	if a.LookupEnv != nil {
		return a.LookupEnv(key)
	}
	return os.LookupEnv(key)
}

func (a *App) getenv(key string) string {
	v, _ := a.lookupEnv(key)
	return v
}

func (a *App) readPassword(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.ReadPassword != nil {
		return a.ReadPassword(ctx, prompt)
	}
	return a.readPasswordFromTTY(ctx, prompt)
}

func (a *App) readPasswordFromTTY(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("cannot prompt for password (no controlling terminal; set RCRYPT_PASSWORD, RCLONE_CONFIG_PASS, --keyfile, or --remote): %w", err)
	}

	fd := int(tty.Fd())
	oldState, stateErr := term.GetState(fd)

	if _, err := fmt.Fprint(tty, prompt); err != nil {
		_ = tty.Close()
		return "", fmt.Errorf("failed to write password prompt: %w", err)
	}

	type result struct {
		raw []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// Pin tty until term.ReadPassword returns so GC cannot close fd on cancel.
		defer runtime.KeepAlive(tty)
		if ctx.Err() != nil {
			ch <- result{err: ctx.Err()}
			return
		}
		raw, rErr := term.ReadPassword(fd)
		ch <- result{raw: raw, err: rErr}
	}()

	select {
	case <-ctx.Done():
		if stateErr == nil {
			_ = term.Restore(fd, oldState)
		}
		_, _ = fmt.Fprintln(tty)
		// Do not close tty while term.ReadPassword may still hold fd; process exit
		// reclaims the descriptor without risking FD-number reuse.
		return "", ctx.Err()
	case res := <-ch:
		_, _ = fmt.Fprintln(tty)
		_ = tty.Close()
		if res.err != nil {
			return "", fmt.Errorf("failed to read password: %w", res.err)
		}
		pass := string(res.raw)
		clear(res.raw)
		return pass, nil
	}
}

// Run executes the CLI command specified by args and returns an exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printRootUsage(a.Stderr)
		return exitUsage
	}

	switch args[0] {
	case "-h", "--help", "help":
		a.printRootUsage(a.Stdout)
		return exitOK
	case "-v", "--version", "version":
		v := a.Version
		if v == "" {
			v = "dev"
		}
		_, _ = fmt.Fprintf(a.Stdout, "rcrypt %s\n", v)
		return exitOK
	case "encrypt", "enc", "e":
		return a.runEncrypt(ctx, args[1:])
	case "decrypt", "dec", "d":
		return a.runDecrypt(ctx, args[1:])
	case "name", "n":
		return a.runName(ctx, args[1:])
	case "inspect", "info":
		return a.runInspect(ctx, args[1:])
	case "keygen", "kg":
		return a.runKeygen(ctx, args[1:])
	default:
		_, _ = fmt.Fprintf(a.Stderr, "error: unknown command %q\n\n", args[0])
		a.printRootUsage(a.Stderr)
		return exitUsage
	}
}

func (a *App) printRootUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: rcrypt <command> [flags] [args]

Standalone rclone-crypt compatible encryption, decryption, filename transform,
header inspection, and key generation tool with customizable file header magic.

Commands:
  encrypt (enc, e)   Encrypt a file or stdin stream
  decrypt (dec, d)   Decrypt a file or stdin stream (supports --range)
  name    (n)        Encrypt or decrypt filenames and directory paths
  inspect (info)     Inspect header magic, nonce, and exact plaintext size (no key needed)
  keygen  (kg)       Generate CSPRNG credentials or a 0600 keyfile
  version            Print version information

Environment variables:
  RCRYPT_PASSWORD    Password (set to "" to explicitly use an empty password)
  RCRYPT_SALT        Optional salt (password2)
  RCRYPT_MAGIC       Custom file header magic as raw string (set to "" for 0-byte magic)
  RCRYPT_MAGIC_HEX   Custom file header magic as hex bytes without 0x prefix (set to "" for 0-byte magic)
  RCLONE_CONFIG      Path to rclone.conf
  RCLONE_CONFIG_PASS Password for encrypted (RCLONE_ENCRYPT_V0) rclone.conf

Run "rcrypt <command> --help" for command-specific flags.
`)
}

type magicFlags struct {
	magic    string
	magicHex string
	noMagic  bool
}

func (m *magicFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&m.magic, "magic", "", "Custom file header magic as raw string (0..1024 bytes; default RCLONE\\x00\\x00)")
	fs.StringVar(&m.magicHex, "magic-hex", "", "Custom file header magic as hex bytes without 0x prefix (0..1024 bytes)")
	fs.BoolVar(&m.noMagic, "no-magic", false, "Use 0-byte header magic (24-byte nonce-only header)")
}

// resolve resolves magic with precedence: CLI flag > env > keyfile > default (zero crypt.Magic).
func (m *magicFlags) resolve(fs *pflag.FlagSet, a *App, keyfileMagic crypt.Magic) (crypt.Magic, error) {
	cliMagicSet := fs.Changed("magic")
	cliHexSet := fs.Changed("magic-hex")
	cliNoMagic := m.noMagic
	cliCount := 0
	if cliMagicSet {
		cliCount++
	}
	if cliHexSet {
		cliCount++
	}
	if cliNoMagic {
		cliCount++
	}
	if cliCount > 1 {
		return crypt.Magic{}, errUsage("--magic, --magic-hex, and --no-magic are mutually exclusive")
	}
	if cliNoMagic {
		return crypt.NoMagic(), nil
	}
	if cliMagicSet {
		magic, err := crypt.CustomMagic([]byte(m.magic))
		if err != nil {
			return crypt.Magic{}, errUsagef("--magic: %w", err)
		}
		return magic, nil
	}
	if cliHexSet {
		magic, err := crypt.ParseMagicHex(m.magicHex)
		if err != nil {
			return crypt.Magic{}, errUsagef("--magic-hex: %w", err)
		}
		return magic, nil
	}

	envMagic, envMagicSet := a.lookupEnv("RCRYPT_MAGIC")
	envHex, envHexSet := a.lookupEnv("RCRYPT_MAGIC_HEX")
	if envMagicSet && envHexSet {
		return crypt.Magic{}, errUsage("RCRYPT_MAGIC and RCRYPT_MAGIC_HEX are mutually exclusive")
	}
	if envMagicSet {
		magic, err := crypt.CustomMagic([]byte(envMagic))
		if err != nil {
			return crypt.Magic{}, errUsagef("RCRYPT_MAGIC: %w", err)
		}
		return magic, nil
	}
	if envHexSet {
		magic, err := crypt.ParseMagicHex(envHex)
		if err != nil {
			return crypt.Magic{}, errUsagef("RCRYPT_MAGIC_HEX: %w", err)
		}
		return magic, nil
	}

	return keyfileMagic, nil
}

type cipherFlags struct {
	remote       string
	rcloneConf   string
	keyfile      string
	noSalt       bool
	obscured     bool
	nameMode     string
	nameEncoding string
	dirNameEnc   bool
	suffix       string
	magic        magicFlags
}

func (cf *cipherFlags) register(fs *pflag.FlagSet, withMagic bool) {
	fs.StringVarP(&cf.remote, "remote", "r", "", "Read crypt remote credentials and filename settings from rclone.conf")
	fs.StringVarP(&cf.rcloneConf, "rclone-conf", "c", "", "Path to rclone.conf (defaults to $RCLONE_CONFIG or ~/.config/rclone/rclone.conf)")
	fs.StringVarP(&cf.keyfile, "keyfile", "k", "", "Path to standalone JSON keyfile")
	fs.BoolVar(&cf.noSalt, "no-salt", false, "Do not prompt for or read salt (password2)")
	fs.BoolVar(&cf.obscured, "obscured", false, "Treat env/prompt password and salt inputs as rclone-obscured strings")
	fs.StringVar(&cf.nameMode, "name-enc", string(crypt.NameModeStandard), "Filename encryption mode: standard, obfuscate, or off")
	fs.StringVar(&cf.nameEncoding, "encoding", string(crypt.NameEncodingBase32), "Filename encoding for standard mode: base32, base64, or base32768")
	fs.BoolVar(&cf.dirNameEnc, "dir-name-enc", true, "Encrypt directory names in multi-segment paths")
	fs.StringVar(&cf.suffix, "suffix", ".bin", "Encrypted filename suffix for --name-enc=off (use 'none' for empty)")
	if withMagic {
		cf.magic.register(fs)
	}
}

func (cf *cipherFlags) buildCipher(ctx context.Context, fs *pflag.FlagSet, a *App, confirmForEncrypt, withMagic bool) (*crypt.Cipher, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fs.Changed("remote") && strings.TrimSpace(cf.remote) == "" {
		return nil, errUsage("--remote must not be empty")
	}
	if fs.Changed("keyfile") && cf.keyfile == "" {
		return nil, errUsage("--keyfile must not be empty")
	}
	if fs.Changed("rclone-conf") && cf.rcloneConf == "" {
		return nil, errUsage("--rclone-conf must not be empty")
	}
	if cf.remote != "" && cf.keyfile != "" {
		return nil, errUsage("--remote and --keyfile are mutually exclusive")
	}
	if cf.rcloneConf != "" && cf.remote == "" {
		return nil, errUsage("--rclone-conf requires --remote")
	}
	if cf.obscured && (cf.remote != "" || cf.keyfile != "") {
		return nil, errUsage("--obscured cannot be combined with --remote or --keyfile")
	}

	opts := crypt.Options{
		NameMode:     crypt.NameModeStandard,
		NameEncoding: crypt.NameEncodingBase32,
	}
	var keyfileMagic crypt.Magic

	switch {
	case cf.remote != "":
		confPath := cf.rcloneConf
		if confPath == "" {
			var err error
			confPath, err = rcloneconf.DefaultConfigPath(a.getenv)
			if err != nil {
				return nil, err
			}
		}
		rc, err := rcloneconf.LoadRemote(confPath, cf.remote, func() (string, error) {
			if p := a.getenv("RCLONE_CONFIG_PASS"); p != "" {
				return p, nil
			}
			return a.readPassword(ctx, "Enter rclone config password: ")
		})
		if err != nil {
			return nil, err
		}
		opts.Password = rc.Password
		if !cf.noSalt {
			opts.Salt = rc.Salt
		}
		opts.NameMode = rc.NameMode
		opts.NameEncoding = rc.NameEncoding
		dirEnc := rc.DirNameEncryption
		opts.DirNameEncryption = &dirEnc
		opts.Suffix = rc.Suffix

	case cf.keyfile != "":
		kf, insecurePerms, err := rcloneconf.LoadKeyfile(cf.keyfile)
		if err != nil {
			return nil, err
		}
		if insecurePerms {
			_, _ = fmt.Fprintf(a.Stderr, "warning: keyfile %q has group/other permissions set (recommended 0600)\n", cf.keyfile)
		}
		opts.Password = kf.Password
		if !cf.noSalt {
			opts.Salt = kf.Salt
		}
		if kf.NameMode != "" {
			opts.NameMode = crypt.NameMode(kf.NameMode)
		}
		if kf.NameEncoding != "" {
			opts.NameEncoding = crypt.NameEncoding(kf.NameEncoding)
		}
		if kf.DirNameEncryption != nil {
			v := *kf.DirNameEncryption
			opts.DirNameEncryption = &v
		}
		if kf.Suffix != "" {
			opts.Suffix = kf.Suffix
		}
		if withMagic {
			keyfileMagic, err = kf.Magic()
			if err != nil {
				return nil, err
			}
		}

	default:
		if envPass, ok := a.lookupEnv("RCRYPT_PASSWORD"); ok {
			opts.Password = envPass
			if !cf.noSalt {
				opts.Salt = a.getenv("RCRYPT_SALT")
			}
		} else {
			pass, err := a.readPassword(ctx, "Password: ")
			if err != nil {
				return nil, err
			}
			if confirmForEncrypt && pass != "" {
				confirm, err := a.readPassword(ctx, "Confirm password: ")
				if err != nil {
					return nil, err
				}
				if confirm != pass {
					return nil, errors.New("passwords do not match")
				}
			}
			opts.Password = pass
			if !cf.noSalt && pass != "" {
				salt, err := a.readPassword(ctx, "Salt (leave blank if none): ")
				if err != nil {
					return nil, err
				}
				opts.Salt = salt
			}
		}

		if cf.obscured {
			if opts.Password != "" {
				rev, err := obscure.Reveal(opts.Password)
				if err != nil {
					return nil, fmt.Errorf("failed to reveal obscured password: %w", err)
				}
				opts.Password = rev
			}
			if opts.Salt != "" {
				rev, err := obscure.Reveal(opts.Salt)
				if err != nil {
					return nil, fmt.Errorf("failed to reveal obscured salt: %w", err)
				}
				opts.Salt = rev
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Explicit CLI overrides for filename settings.
	if fs.Changed("name-enc") {
		mode, err := crypt.ParseNameMode(cf.nameMode)
		if err != nil {
			return nil, errUsagef("--name-enc: %w", err)
		}
		opts.NameMode = mode
	}
	if fs.Changed("encoding") {
		enc, err := crypt.ParseNameEncoding(cf.nameEncoding)
		if err != nil {
			return nil, errUsagef("--encoding: %w", err)
		}
		opts.NameEncoding = enc
	}
	if fs.Changed("dir-name-enc") {
		v := cf.dirNameEnc
		opts.DirNameEncryption = &v
	}
	if fs.Changed("suffix") {
		if err := crypt.ValidateSuffix(cf.suffix); err != nil {
			return nil, errUsagef("--suffix: %w", err)
		}
		opts.Suffix = cf.suffix
	}

	if withMagic {
		magic, err := cf.magic.resolve(fs, a, keyfileMagic)
		if err != nil {
			return nil, err
		}
		opts.Magic = magic
	}

	c, err := crypt.NewCipher(opts)
	if err != nil {
		return nil, err
	}
	if c.HasEmptyPassword() {
		_, _ = fmt.Fprintln(a.Stderr, "WARNING: using an empty password (all-zero encryption key; provides no confidentiality)")
	}
	return c, nil
}

func newFlagSet(name string, out io.Writer) *pflag.FlagSet {
	fs := pflag.NewFlagSet(name, pflag.ContinueOnError)
	fs.SetOutput(out)
	// Suppress pflag's built-in stderr Usage dump on -h/--help; handleParseErr prints cleanly to stdout.
	fs.Usage = func() {}
	return fs
}

func handleParseErr(a *App, fs *pflag.FlagSet, usage string, err error) int {
	if errors.Is(err, pflag.ErrHelp) {
		_, _ = fmt.Fprint(a.Stdout, usage)
		fs.SetOutput(a.Stdout)
		fs.PrintDefaults()
		return exitOK
	}
	_, _ = fmt.Fprintf(a.Stderr, "error: %v\n", err)
	return exitUsage
}

func formatMagicDisplay(magic []byte) string {
	var b strings.Builder
	for _, c := range magic {
		if c >= 0x20 && c <= 0x7e {
			b.WriteByte(c)
		} else {
			_, _ = fmt.Fprintf(&b, "\\x%02x", c)
		}
	}
	return b.String()
}
