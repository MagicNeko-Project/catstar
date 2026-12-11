package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
	"gopkg.in/yaml.v3"
)

type StrategyType string

const (
	StrategyTypeRestic      StrategyType = "restic"
	StrategyTypeBtrfsRestic StrategyType = "btrfs_restic"
	StrategyTypeTarSSH      StrategyType = "tar_ssh"
	StrategyTypeTest        StrategyType = "test"
)

// Config represents the root configuration structure for backup operations.
type Config struct {
	App           AppConfig           `yaml:"app" validate:"required"`
	Notifications NotificationsConfig `yaml:"notifications"`
	Telemetry     TelemetryConfig     `yaml:"telemetry"`
	Jobs          []JobConfig         `yaml:"jobs" validate:"dive"`
}

// AppConfig defines global application settings.
type AppConfig struct {
	MachineName string `yaml:"machine_name" validate:"required"`
	TimeZone    string `yaml:"timezone" validate:"required,timezone"`
	LogLevel    string `yaml:"log_level" validate:"omitempty,oneof=debug info warn error"`
}

// NotificationsConfig defines notification sinks and settings.
type NotificationsConfig struct {
	SendSummary  bool            `yaml:"send_summary"`
	SendVerbose  bool            `yaml:"send_verbose"`
	SummaryHours []int           `yaml:"summary_hours" validate:"omitempty,dive,min=0,max=23"`
	Telegram     *TelegramConfig `yaml:"telegram,omitempty"`
	Discord      *DiscordConfig  `yaml:"discord,omitempty"`
	Debug        *DebugConfig    `yaml:"debug,omitempty"`
}

type TelegramConfig struct {
	BotToken    string `yaml:"bot_token" validate:"required"`
	ChatID      string `yaml:"chat_id" validate:"required"`
	SkipSummary bool   `yaml:"skip_summary"`
}

type DiscordConfig struct {
	WebhookURL  string `yaml:"webhook_url" validate:"required,url"`
	Username    string `yaml:"username" validate:"required"`
	SkipSummary bool   `yaml:"skip_summary"`
}

type DebugConfig struct {
	Enabled     bool `yaml:"enabled"`
	SkipSummary bool `yaml:"skip_summary"`
}

// TelemetryConfig defines HTTP endpoints for status tracking and logging.
type TelemetryConfig struct {
	PingStartURL     string `yaml:"ping_start_url" validate:"omitempty,url"`
	PingEndURL       string `yaml:"ping_end_url" validate:"omitempty,url"`
	PingAppendStatus bool   `yaml:"ping_append_status"`
	JournalUploadURL string `yaml:"journal_upload_url" validate:"omitempty,url"`
}

// JobConfig represents a single backup strategy task.
type JobConfig struct {
	Name        string             `yaml:"name" validate:"required"`
	Type        string             `yaml:"type" validate:"required,oneof=restic btrfs_restic tar_ssh test"`
	Test        *TestConfig        `yaml:"test,omitempty"`
	Restic      *ResticConfig      `yaml:"restic,omitempty"`
	BtrfsRestic *BtrfsResticConfig `yaml:"btrfs_restic,omitempty"`
	TarSSH      *TarSSHConfig      `yaml:"tar_ssh,omitempty"`
}

// TestConfig controls synthetic test job behavior, including failure injection.
type TestConfig struct {
	ExitCode int `yaml:"exit_code" validate:"min=0,max=255"`
}

type ResticConfig struct {
	Root          string `yaml:"root" validate:"required,dir"`
	Repository    string `yaml:"repository" validate:"required"`
	Password      string `yaml:"password" validate:"required"`
	PackSize      string `yaml:"pack_size" validate:"omitempty,numeric"`
	CacheDir      string `yaml:"cache_dir" validate:"omitempty,dir"`
	OneFileSystem *bool  `yaml:"one_file_system,omitempty"`
}

// UseOneFileSystem reports whether restic should pass --one-file-system (defaults to true).
func (c *ResticConfig) UseOneFileSystem() bool {
	return c.OneFileSystem == nil || *c.OneFileSystem
}

type BtrfsResticConfig struct {
	SnapshotsRoot string            `yaml:"snapshots_root" validate:"required,dir"`
	Repository    string            `yaml:"repository" validate:"required"`
	Password      string            `yaml:"password" validate:"required"`
	Subvolumes    map[string]string `yaml:"subvolumes" validate:"required,min=1,dive,keys,required,endkeys,required,dir"`
	CacheDir      string            `yaml:"cache_dir" validate:"omitempty,dir"`
}

type TarSSHConfig struct {
	Target          string `yaml:"target" validate:"required,dir"`
	SSHServer       string `yaml:"ssh_server" validate:"required"`
	OpenSSLType     string `yaml:"openssl_type" validate:"required"`
	OpenSSLPassword string `yaml:"openssl_password" validate:"required"`
	FileName        string `yaml:"file_name" validate:"required"`
}

// Load reads and parses YAML configuration from the specified path,
// expands braced ${VAR} environment references on string scalars, and validates constraints.
func Load(configPath string) (*Config, error) {
	fileBytes, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}
	if bytes.IndexByte(fileBytes, 0) >= 0 {
		return nil, fmt.Errorf("configuration file contains NUL byte")
	}

	var rootNode yaml.Node
	if err := yaml.Unmarshal(fileBytes, &rootNode); err != nil {
		return nil, fmt.Errorf("failed to unmarshal YAML: %w", err)
	}

	if err := expandNodeEnv(&rootNode); err != nil {
		return nil, err
	}

	var parsedConfig Config
	if rootNode.Kind != 0 {
		if err := rootNode.Decode(&parsedConfig); err != nil {
			return nil, fmt.Errorf("failed to decode YAML configuration: %w", err)
		}
	}

	if parsedConfig.App.TimeZone == "" {
		parsedConfig.App.TimeZone = "UTC"
	}
	if parsedConfig.App.LogLevel == "" {
		parsedConfig.App.LogLevel = "info"
	}

	applySystemdCacheDirectoryDefaults(parsedConfig.Jobs)

	structValidator := validator.New(validator.WithRequiredStructEnabled())
	if err := structValidator.Struct(&parsedConfig); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	if err := validateJobs(&parsedConfig); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	location, err := time.LoadLocation(parsedConfig.App.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", parsedConfig.App.TimeZone, err)
	}
	time.Local = location

	return &parsedConfig, nil
}

func validateJobs(cfg *Config) error {
	now := time.Unix(0, 0).UTC()
	for _, job := range cfg.Jobs {
		switch StrategyType(job.Type) {
		case StrategyTypeRestic:
			if job.Restic == nil {
				return fmt.Errorf("job %q is missing restic configuration block", job.Name)
			}
		case StrategyTypeBtrfsRestic:
			if job.BtrfsRestic == nil {
				return fmt.Errorf("job %q is missing btrfs_restic configuration block", job.Name)
			}
			for key := range job.BtrfsRestic.Subvolumes {
				if err := ValidateSubvolumeKey(key); err != nil {
					return fmt.Errorf("job %q: %w", job.Name, err)
				}
			}
		case StrategyTypeTarSSH:
			if job.TarSSH == nil {
				return fmt.Errorf("job %q is missing tar_ssh configuration block", job.Name)
			}
			if _, err := FormatTarFileName(job.TarSSH.FileName, now); err != nil {
				return fmt.Errorf("job %q: invalid tar_ssh.file_name: %w", job.Name, err)
			}
		case StrategyTypeTest:
			// TestConfig is optional; defaults to exit_code 0.
		}
	}
	return nil
}

// ValidateSubvolumeKey checks that a btrfs snapshot key is a single safe path segment.
func ValidateSubvolumeKey(key string) error {
	if key == "" || key == "." || key == ".." || strings.ContainsAny(key, "/\\\x00") || filepath.Clean(key) != key {
		return fmt.Errorf("invalid btrfs subvolume key %q: must be a single path segment", key)
	}
	return nil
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

func expandNodeEnv(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		expanded := expandBracedEnv(node.Value)
		if strings.IndexByte(expanded, 0) >= 0 {
			return fmt.Errorf("configuration value contains NUL byte")
		}
		node.Value = expanded
		return nil
	}
	for _, child := range node.Content {
		if err := expandNodeEnv(child); err != nil {
			return err
		}
	}
	return nil
}

// expandBracedEnv expands strictly braced ${VAR_NAME} references using os.Getenv.
// Bare $VAR tokens are preserved literally so passwords containing '$' are not corrupted.
// Use $${VAR_NAME} to emit a literal "${VAR_NAME}".
func expandBracedEnv(input string) string {
	if !strings.Contains(input, "${") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))

	for i := 0; i < len(input); {
		if input[i] == '$' && i+2 < len(input) && input[i+1] == '$' && input[i+2] == '{' {
			out.WriteString("${")
			i += 3
			continue
		}
		if input[i] == '$' && i+1 < len(input) && input[i+1] == '{' {
			closeIdx := strings.IndexByte(input[i+2:], '}')
			if closeIdx > 0 {
				varName := input[i+2 : i+2+closeIdx]
				if isValidEnvVarName(varName) {
					out.WriteString(os.Getenv(varName))
					i += 2 + closeIdx + 1
					continue
				}
			}
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String()
}

func isValidEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func applySystemdCacheDirectoryDefaults(jobs []JobConfig) {
	if os.Getenv("RESTIC_CACHE_DIR") != "" {
		return
	}

	systemdCacheDirectory, _, _ := strings.Cut(os.Getenv("CACHE_DIRECTORY"), ":")
	if systemdCacheDirectory == "" {
		return
	}

	for jobIndex := range jobs {
		job := &jobs[jobIndex]
		if job.Restic != nil && job.Restic.CacheDir == "" {
			job.Restic.CacheDir = systemdCacheDirectory
		}
		if job.BtrfsRestic != nil && job.BtrfsRestic.CacheDir == "" {
			job.BtrfsRestic.CacheDir = systemdCacheDirectory
		}
	}
}
