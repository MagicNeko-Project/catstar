package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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
	Jobs          []JobConfig         `yaml:"jobs" validate:"required,min=1,dive"`
}

// AppConfig defines global application settings.
type AppConfig struct {
	MachineName string         `yaml:"machine_name" validate:"required"`
	TimeZone    string         `yaml:"timezone" validate:"required,timezone"`
	LogLevel    string         `yaml:"log_level" validate:"omitempty,oneof=debug info warn error"`
	Location    *time.Location `yaml:"-"`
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
	WebhookURL  string `yaml:"webhook_url" validate:"required,http_url"`
	Username    string `yaml:"username" validate:"required"`
	SkipSummary bool   `yaml:"skip_summary"`
}

type DebugConfig struct {
	Enabled     bool `yaml:"enabled"`
	SkipSummary bool `yaml:"skip_summary"`
}

// TelemetryConfig defines HTTP endpoints for status tracking and logging.
type TelemetryConfig struct {
	PingStartURL     string `yaml:"ping_start_url" validate:"omitempty,http_url"`
	PingEndURL       string `yaml:"ping_end_url" validate:"omitempty,http_url"`
	PingAppendStatus bool   `yaml:"ping_append_status"`
	JournalUploadURL string `yaml:"journal_upload_url" validate:"omitempty,http_url"`
}

// JobConfig represents a single backup strategy task.
type JobConfig struct {
	Name        string             `yaml:"name" validate:"required"`
	Type        StrategyType       `yaml:"type" validate:"required,oneof=restic btrfs_restic tar_ssh test"`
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
	PackSize      int    `yaml:"pack_size" validate:"omitempty,min=1"`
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
	PackSize      int               `yaml:"pack_size" validate:"omitempty,min=1"`
	Subvolumes    map[string]string `yaml:"subvolumes" validate:"required,min=1,dive,keys,required,endkeys,required,dir"`
	CacheDir      string            `yaml:"cache_dir" validate:"omitempty,dir"`
}

type TarSSHConfig struct {
	Target          string `yaml:"target" validate:"required,dir"`
	SSHServer       string `yaml:"ssh_server" validate:"required"`
	OpenSSLType     string `yaml:"openssl_type" validate:"required"`
	OpenSSLPassword string `yaml:"openssl_password" validate:"required"`
	FileName        string `yaml:"file_name" validate:"required"`
	TimestampFormat string `yaml:"timestamp_format"`
}

// Load reads and parses YAML configuration from the specified path,
// expands braced ${VAR} environment references on string scalars, rejects unknown fields,
// and validates structure constraints.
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
		var encoded bytes.Buffer
		if err := yaml.NewEncoder(&encoded).Encode(&rootNode); err != nil {
			return nil, fmt.Errorf("failed to re-encode expanded YAML: %w", err)
		}
		decoder := yaml.NewDecoder(&encoded)
		decoder.KnownFields(true)
		if err := decoder.Decode(&parsedConfig); err != nil {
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
	parsedConfig.App.Location = location

	return &parsedConfig, nil
}

func countJobStrategyBlocks(job JobConfig) int {
	count := 0
	if job.Test != nil {
		count++
	}
	if job.Restic != nil {
		count++
	}
	if job.BtrfsRestic != nil {
		count++
	}
	if job.TarSSH != nil {
		count++
	}
	return count
}

func validateJobs(cfg *Config) error {
	seenNames := make(map[string]struct{}, len(cfg.Jobs))
	for _, job := range cfg.Jobs {
		if _, exists := seenNames[job.Name]; exists {
			return fmt.Errorf("duplicate job name %q", job.Name)
		}
		seenNames[job.Name] = struct{}{}

		expectedBlocks := 1
		switch job.Type {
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
			if err := ValidateTarSSHFileName(job.TarSSH.FileName); err != nil {
				return fmt.Errorf("job %q: %w", job.Name, err)
			}
		case StrategyTypeTest:
			if job.Test == nil {
				expectedBlocks = 0
			}
		}
		if countJobStrategyBlocks(job) != expectedBlocks {
			return fmt.Errorf("job %q of type %q must not define other strategy blocks", job.Name, job.Type)
		}
	}
	return nil
}

// ValidateTarSSHFileName checks tar_ssh.file_name for forbidden control characters,
// unsupported {placeholder} tokens (only {timestamp} is supported), and bash printf
// time specifiers (%(...)T).
func ValidateTarSSHFileName(fileName string) error {
	if strings.ContainsAny(fileName, "\r\n\x00") {
		return fmt.Errorf("tar_ssh.file_name must not contain newline or NUL characters")
	}
	for i := 0; i < len(fileName); {
		if fileName[i] == '{' {
			closeRel := strings.IndexByte(fileName[i+1:], '}')
			if closeRel < 0 {
				return fmt.Errorf("tar_ssh.file_name contains unclosed placeholder starting at %q", fileName[i:])
			}
			token := fileName[i : i+closeRel+2]
			if token != "{timestamp}" {
				return fmt.Errorf("tar_ssh.file_name contains unsupported placeholder %q (only {timestamp} is supported)", token)
			}
			i += closeRel + 2
			continue
		}
		if fileName[i] == '%' && i+1 < len(fileName) && fileName[i+1] == '(' {
			if closeRel := strings.Index(fileName[i+2:], ")T"); closeRel >= 0 {
				token := fileName[i : i+2+closeRel+2]
				return fmt.Errorf("tar_ssh.file_name contains unsupported printf time specifier %q (use {timestamp} with timestamp_format)", token)
			}
		}
		i++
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

func expandNodeEnv(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		expanded, err := expandBracedEnv(node.Value)
		if err != nil {
			return err
		}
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

// expandBracedEnv expands strictly braced ${VAR_NAME} references using os.LookupEnv,
// failing closed if a referenced environment variable is unset.
// Bare $VAR tokens are preserved literally so passwords containing '$' are not corrupted.
// Use $${VAR_NAME} to emit a literal "${VAR_NAME}".
func expandBracedEnv(input string) (string, error) {
	if !strings.Contains(input, "${") {
		return input, nil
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
					val, exists := os.LookupEnv(varName)
					if !exists {
						return "", fmt.Errorf("environment variable %q referenced in configuration is not set", varName)
					}
					out.WriteString(val)
					i += 2 + closeIdx + 1
					continue
				}
			}
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String(), nil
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
