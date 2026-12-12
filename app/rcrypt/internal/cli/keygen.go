package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MagicNeko-Project/rcrypt/internal/crypt"
	"github.com/MagicNeko-Project/rcrypt/internal/obscure"
	"github.com/MagicNeko-Project/rcrypt/internal/rcloneconf"
)

const keygenUsage = `Usage: rcrypt keygen [flags]

Generate high-entropy CSPRNG credentials (unpadded base64url, matching rclone)
in text, rclone INI, shell env, JSON, or a 0600 standalone keyfile.

Flags:
`

func (a *App) runKeygen(_ context.Context, args []string) int {
	fs := newFlagSet("keygen", a.Stderr)
	var (
		bits       int
		noSalt     bool
		format     string
		remoteName string
		outputPath string
		force      bool
		mf         magicFlags
	)
	fs.IntVarP(&bits, "bits", "b", 256, "Entropy strength in bits: 128, 256, 512, or 1024")
	fs.BoolVar(&noSalt, "no-salt", false, "Generate only password and omit salt (password2)")
	fs.StringVarP(&format, "format", "f", "text", "Output format when not writing a keyfile: text, rclone, env, or json")
	fs.StringVarP(&remoteName, "name", "n", "mycrypt", "Section header name for --format rclone")
	fs.StringVarP(&outputPath, "output", "o", "", "Write standalone JSON keyfile atomically with mode 0600")
	fs.BoolVar(&force, "force", false, "Overwrite existing keyfile when --output is specified")
	mf.register(fs)

	if err := fs.Parse(args); err != nil {
		return handleParseErr(a, fs, keygenUsage, err)
	}
	if fs.NArg() != 0 {
		return a.fail(errUsage("keygen takes no positional arguments"))
	}
	if fs.Changed("output") && outputPath == "" {
		return a.fail(errUsage("--output path must not be empty"))
	}

	normFormat := strings.ToLower(strings.TrimSpace(format))
	if outputPath != "" && fs.Changed("format") && normFormat != "json" {
		return a.fail(errUsage("--output writes a JSON keyfile and cannot be combined with a non-json --format"))
	}
	if outputPath == "" && normFormat == "rclone" && (fs.Changed("magic") || fs.Changed("magic-hex") || mf.noMagic) {
		return a.fail(errUsage("--magic/--magic-hex/--no-magic cannot be represented in --format rclone (use --format json, env, text, or -o keyfile)"))
	}

	if outputPath == "" && normFormat == "rclone" {
		if _, err := sanitizeRcloneSectionName(remoteName); err != nil {
			return a.fail(err)
		}
	}

	customMagic, err := mf.resolve(fs, a, crypt.Magic{})
	if err != nil {
		return a.fail(err)
	}
	var magicHexPtr *string
	if customMagic.IsCustom() {
		h := customMagic.Hex()
		magicHexPtr = &h
	}
	if outputPath == "" && normFormat == "rclone" && customMagic.IsCustom() {
		_, _ = fmt.Fprintln(a.Stderr, "warning: custom magic from environment is not representable in rclone.conf INI format and will be omitted")
	}

	password, err := obscure.GeneratePassword(bits)
	if err != nil {
		if errors.Is(err, obscure.ErrInvalidBits) {
			return a.fail(errUsage(err.Error()))
		}
		return a.fail(err)
	}
	var salt string
	if !noSalt {
		salt, err = obscure.GeneratePassword(bits)
		if err != nil {
			if errors.Is(err, obscure.ErrInvalidBits) {
				return a.fail(errUsage(err.Error()))
			}
			return a.fail(err)
		}
	}

	kf := &rcloneconf.Keyfile{
		Password: password,
		Salt:     salt,
		MagicHex: magicHexPtr,
	}

	if outputPath != "" {
		if err := rcloneconf.SaveKeyfile(outputPath, kf, force); err != nil {
			return a.fail(err)
		}
		_, _ = fmt.Fprintf(a.Stderr, "Wrote %d-bit keyfile to %s (mode 0600)\n", bits, outputPath)
		return exitOK
	}

	switch normFormat {
	case "text":
		obsPass, err := obscure.Obscure(password)
		if err != nil {
			return a.fail(fmt.Errorf("failed to obscure password: %w", err))
		}
		_, _ = fmt.Fprintf(a.Stdout, "Password:           %s\n", password)
		var obsSalt string
		if !noSalt {
			obsSalt, err = obscure.Obscure(salt)
			if err != nil {
				return a.fail(fmt.Errorf("failed to obscure salt: %w", err))
			}
			_, _ = fmt.Fprintf(a.Stdout, "Salt (password2):   %s\n", salt)
		}
		_, _ = fmt.Fprintln(a.Stdout)
		_, _ = fmt.Fprintf(a.Stdout, "Obscured Password:  %s\n", obsPass)
		if !noSalt {
			_, _ = fmt.Fprintf(a.Stdout, "Obscured Salt:      %s\n", obsSalt)
		}
		if customMagic.IsCustom() {
			if customMagic.Len() == 0 {
				_, _ = fmt.Fprintln(a.Stdout, "\nMagic:              none (0 bytes)")
			} else {
				_, _ = fmt.Fprintf(a.Stdout, "\nMagic (hex):        %s (%s)\n", *magicHexPtr, formatMagicDisplay(customMagic.Bytes()))
			}
		}

	case "rclone":
		secName, err := sanitizeRcloneSectionName(remoteName)
		if err != nil {
			return a.fail(err)
		}
		obsPass, err := obscure.Obscure(password)
		if err != nil {
			return a.fail(fmt.Errorf("failed to obscure password: %w", err))
		}
		_, _ = fmt.Fprintf(a.Stdout, "[%s]\n", secName)
		_, _ = fmt.Fprintln(a.Stdout, "type = crypt")
		_, _ = fmt.Fprintln(a.Stdout, "remote = <REMOTE_PATH>")
		_, _ = fmt.Fprintln(a.Stdout, "filename_encryption = standard")
		_, _ = fmt.Fprintln(a.Stdout, "directory_name_encryption = true")
		_, _ = fmt.Fprintf(a.Stdout, "password = %s\n", obsPass)
		if !noSalt {
			obsSalt, err := obscure.Obscure(salt)
			if err != nil {
				return a.fail(fmt.Errorf("failed to obscure salt: %w", err))
			}
			_, _ = fmt.Fprintf(a.Stdout, "password2 = %s\n", obsSalt)
		}

	case "env":
		_, _ = fmt.Fprintf(a.Stdout, "RCRYPT_PASSWORD=%q\n", password)
		if !noSalt {
			_, _ = fmt.Fprintf(a.Stdout, "RCRYPT_SALT=%q\n", salt)
		}
		if customMagic.IsCustom() {
			_, _ = fmt.Fprintf(a.Stdout, "RCRYPT_MAGIC_HEX=%q\n", *magicHexPtr)
		}

	case "json":
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(kf); err != nil {
			return a.fail(fmt.Errorf("failed to encode JSON: %w", err))
		}

	default:
		return a.fail(errUsagef("unknown format %q (allowed: text, rclone, env, json)", format))
	}

	return exitOK
}

func sanitizeRcloneSectionName(raw string) (string, error) {
	sec := strings.TrimSuffix(strings.TrimSpace(raw), ":")
	if sec == "" {
		return "", errUsage("--name must not be empty")
	}
	for i := 0; i < len(sec); i++ {
		b := sec[i]
		if b < 0x20 || b == 0x7f || b == '[' || b == ']' || b == ':' || b == '=' {
			return "", errUsagef("invalid --name %q: contains disallowed character", raw)
		}
	}
	return sec, nil
}
