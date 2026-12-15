package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"filippo.io/age"
	"github.com/go-playground/validator/v10"
	"gopkg.in/yaml.v3"
)

type StrategyType string

const (
	StrategyTypeRestic       StrategyType = "restic"
	StrategyTypeBtrfsRestic  StrategyType = "btrfs_restic"
	StrategyTypeResticForget StrategyType = "restic_forget"
	StrategyTypeResticPrune  StrategyType = "restic_prune"
	StrategyTypeTarSSH       StrategyType = "tar_ssh"
	StrategyTypeTest         StrategyType = "test"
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

// JobConfig represents a single backup or maintenance strategy task.
type JobConfig struct {
	Name         string              `yaml:"name" validate:"required"`
	Type         StrategyType        `yaml:"type" validate:"required,oneof=restic btrfs_restic restic_forget restic_prune tar_ssh test"`
	Test         *TestConfig         `yaml:"test,omitempty"`
	Restic       *ResticConfig       `yaml:"restic,omitempty"`
	BtrfsRestic  *BtrfsResticConfig  `yaml:"btrfs_restic,omitempty"`
	ResticForget *ResticForgetConfig `yaml:"restic_forget,omitempty"`
	ResticPrune  *ResticPruneConfig  `yaml:"restic_prune,omitempty"`
	TarSSH       *TarSSHConfig       `yaml:"tar_ssh,omitempty"`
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
	return c == nil || c.OneFileSystem == nil || *c.OneFileSystem
}

type BtrfsResticConfig struct {
	SnapshotsRoot string            `yaml:"snapshots_root" validate:"required,dir"`
	Repository    string            `yaml:"repository" validate:"required"`
	Password      string            `yaml:"password" validate:"required"`
	PackSize      int               `yaml:"pack_size" validate:"omitempty,min=1"`
	Subvolumes    map[string]string `yaml:"subvolumes" validate:"required,min=1,dive,keys,required,endkeys,required,dir"`
	CacheDir      string            `yaml:"cache_dir" validate:"omitempty,dir"`
}

// ResticForgetConfig configures a `restic forget` snapshot retention job.
type ResticForgetConfig struct {
	Repository  string   `yaml:"repository" validate:"required"`
	Password    string   `yaml:"password" validate:"required"`
	PackSize    int      `yaml:"pack_size" validate:"omitempty,min=1"`
	CacheDir    string   `yaml:"cache_dir" validate:"omitempty,dir"`
	KeepLast    *int     `yaml:"keep_last,omitempty" validate:"omitempty,min=1"`
	KeepHourly  *int     `yaml:"keep_hourly,omitempty" validate:"omitempty,min=1"`
	KeepDaily   *int     `yaml:"keep_daily,omitempty" validate:"omitempty,min=1"`
	KeepWeekly  *int     `yaml:"keep_weekly,omitempty" validate:"omitempty,min=1"`
	KeepMonthly *int     `yaml:"keep_monthly,omitempty" validate:"omitempty,min=1"`
	KeepYearly  *int     `yaml:"keep_yearly,omitempty" validate:"omitempty,min=1"`
	KeepWithin  string   `yaml:"keep_within,omitempty"`
	Hosts       []string `yaml:"hosts,omitempty" validate:"omitempty,dive,required"`
	Tags        []string `yaml:"tags,omitempty" validate:"omitempty,dive,required"`
	Paths       []string `yaml:"paths,omitempty" validate:"omitempty,dive,required"`
	GroupBy     *string  `yaml:"group_by,omitempty"`
	Prune       bool     `yaml:"prune"`
	DryRun      bool     `yaml:"dry_run"`
}

// HasKeepPolicy reports whether at least one snapshot retention policy is configured.
func (c *ResticForgetConfig) HasKeepPolicy() bool {
	if c == nil {
		return false
	}
	return c.KeepLast != nil ||
		c.KeepHourly != nil ||
		c.KeepDaily != nil ||
		c.KeepWeekly != nil ||
		c.KeepMonthly != nil ||
		c.KeepYearly != nil ||
		c.KeepWithin != ""
}

// ResticPruneConfig configures a standalone `restic prune` maintenance job.
type ResticPruneConfig struct {
	Repository string `yaml:"repository" validate:"required"`
	Password   string `yaml:"password" validate:"required"`
	PackSize   int    `yaml:"pack_size" validate:"omitempty,min=1"`
	CacheDir   string `yaml:"cache_dir" validate:"omitempty,dir"`
	DryRun     bool   `yaml:"dry_run"`
}

type TarSSHEncryptionMode string

const (
	TarSSHEncryptionNone          TarSSHEncryptionMode = ""
	TarSSHEncryptionOpenSSL       TarSSHEncryptionMode = "openssl"
	TarSSHEncryptionAgeRecipients TarSSHEncryptionMode = "age_recipients"
	TarSSHEncryptionAgePassphrase TarSSHEncryptionMode = "age_passphrase"
)

type TarSSHConfig struct {
	Target          string   `yaml:"target" validate:"required,dir"`
	SSHServer       string   `yaml:"ssh_server" validate:"required"`
	OpenSSLType     string   `yaml:"openssl_type,omitempty"`
	OpenSSLPassword string   `yaml:"openssl_password,omitempty"`
	AgeRecipients   []string `yaml:"age_recipients,omitempty"`
	AgePassphrase   string   `yaml:"age_passphrase,omitempty"`
	FileName        string   `yaml:"file_name" validate:"required"`
	TimestampFormat string   `yaml:"timestamp_format"`
}

// EncryptionMode returns the configured encryption mode for a validated TarSSHConfig.
func (c *TarSSHConfig) EncryptionMode() TarSSHEncryptionMode {
	if c == nil {
		return TarSSHEncryptionNone
	}
	if len(c.AgeRecipients) > 0 {
		return TarSSHEncryptionAgeRecipients
	}
	if c.AgePassphrase != "" {
		return TarSSHEncryptionAgePassphrase
	}
	if c.OpenSSLType != "" || c.OpenSSLPassword != "" {
		return TarSSHEncryptionOpenSSL
	}
	return TarSSHEncryptionNone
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
	if job.ResticForget != nil {
		count++
	}
	if job.ResticPrune != nil {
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
		case StrategyTypeResticForget:
			if job.ResticForget == nil {
				return fmt.Errorf("job %q is missing restic_forget configuration block", job.Name)
			}
			if err := ValidateResticForget(job.ResticForget); err != nil {
				return fmt.Errorf("job %q: %w", job.Name, err)
			}
		case StrategyTypeResticPrune:
			if job.ResticPrune == nil {
				return fmt.Errorf("job %q is missing restic_prune configuration block", job.Name)
			}
		case StrategyTypeTarSSH:
			if job.TarSSH == nil {
				return fmt.Errorf("job %q is missing tar_ssh configuration block", job.Name)
			}
			if err := ValidateTarSSH(job.TarSSH); err != nil {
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

// ValidateResticForget validates retention policy, duration, grouping, and filter entries.
func ValidateResticForget(cfg *ResticForgetConfig) error {
	if cfg == nil {
		return fmt.Errorf("restic_forget configuration is nil")
	}
	if !cfg.HasKeepPolicy() {
		return fmt.Errorf("restic_forget requires at least one keep_* policy")
	}
	for _, k := range []struct {
		name string
		val  *int
	}{
		{"keep_last", cfg.KeepLast},
		{"keep_hourly", cfg.KeepHourly},
		{"keep_daily", cfg.KeepDaily},
		{"keep_weekly", cfg.KeepWeekly},
		{"keep_monthly", cfg.KeepMonthly},
		{"keep_yearly", cfg.KeepYearly},
	} {
		if k.val != nil && *k.val < 1 {
			return fmt.Errorf("restic_forget.%s must be at least 1, got %d", k.name, *k.val)
		}
	}
	if cfg.KeepWithin != "" {
		if err := ValidateResticDuration(cfg.KeepWithin); err != nil {
			return fmt.Errorf("invalid keep_within: %w", err)
		}
	}
	if cfg.GroupBy != nil {
		if err := ValidateResticGroupBy(*cfg.GroupBy); err != nil {
			return fmt.Errorf("invalid group_by: %w", err)
		}
	}
	for _, list := range []struct {
		field  string
		values []string
	}{
		{"hosts", cfg.Hosts},
		{"tags", cfg.Tags},
		{"paths", cfg.Paths},
	} {
		for _, v := range list.values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("restic_forget.%s entry must not be blank", list.field)
			}
			if strings.IndexFunc(v, unicode.IsControl) >= 0 {
				return fmt.Errorf("restic_forget.%s entry must not contain control characters", list.field)
			}
		}
	}
	return nil
}

// ValidateResticDuration checks Restic's duration format (one or more non-negative
// integer components with at least one positive value, using distinct units from
// y, m, d, h — e.g. "7d", "1y6m").
func ValidateResticDuration(raw string) error {
	if raw == "" {
		return fmt.Errorf("duration must not be empty")
	}
	const validUnits = "ymdh"
	var seen [len(validUnits)]bool
	hasNonZero := false
	i := 0
	for i < len(raw) {
		digitStart := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == digitStart || i >= len(raw) {
			return fmt.Errorf("invalid restic duration %q (expected e.g. 7d, 1y6m, 24h)", raw)
		}
		val, err := strconv.Atoi(raw[digitStart:i])
		if err != nil {
			return fmt.Errorf("invalid restic duration %q: %w", raw, err)
		}
		if val > 0 {
			hasNonZero = true
		}
		unitIdx := strings.IndexByte(validUnits, raw[i])
		if unitIdx < 0 || seen[unitIdx] {
			return fmt.Errorf("invalid restic duration %q (allowed units: y, m, d, h without repeats)", raw)
		}
		seen[unitIdx] = true
		i++
	}
	if !hasNonZero {
		return fmt.Errorf("invalid restic duration %q: duration must be greater than zero", raw)
	}
	return nil
}

// ValidateResticGroupBy checks Restic's --group-by syntax ("" to disable grouping,
// or a comma-separated list of distinct fields from host/hosts, path/paths, tag/tags).
func ValidateResticGroupBy(raw string) error {
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{}, 3)
	for part := range strings.SplitSeq(raw, ",") {
		var canonical string
		switch part {
		case "host", "hosts":
			canonical = "host"
		case "path", "paths":
			canonical = "paths"
		case "tag", "tags":
			canonical = "tags"
		default:
			return fmt.Errorf("unsupported group_by value %q (use \"\" to disable grouping, or comma-separated host,paths,tags)", raw)
		}
		if _, dup := seen[canonical]; dup {
			return fmt.Errorf("duplicate group_by field %q", part)
		}
		seen[canonical] = struct{}{}
	}
	return nil
}

// ValidateTarSSH checks tar_ssh filename templates and enforces exactly one
// valid, mutually exclusive encryption mode (age_recipients, age_passphrase, or openssl).
func ValidateTarSSH(cfg *TarSSHConfig) error {
	if cfg == nil {
		return fmt.Errorf("tar_ssh configuration is nil")
	}
	if err := ValidateTarSSHFileName(cfg.FileName); err != nil {
		return err
	}

	hasOpenSSL := cfg.OpenSSLType != "" || cfg.OpenSSLPassword != ""
	hasAgeRecipients := len(cfg.AgeRecipients) > 0
	hasAgePassphrase := cfg.AgePassphrase != ""

	modeCount := 0
	if hasOpenSSL {
		modeCount++
	}
	if hasAgeRecipients {
		modeCount++
	}
	if hasAgePassphrase {
		modeCount++
	}

	if modeCount == 0 {
		return fmt.Errorf("tar_ssh requires exactly one encryption mode (age_recipients, age_passphrase, or openssl_type + openssl_password)")
	}
	if modeCount > 1 {
		return fmt.Errorf("tar_ssh encryption modes (age_recipients, age_passphrase, openssl) are mutually exclusive")
	}

	if hasOpenSSL {
		if cfg.OpenSSLType == "" {
			return fmt.Errorf("tar_ssh.openssl_type is required when openssl_password is set")
		}
		if cfg.OpenSSLPassword == "" {
			return fmt.Errorf("tar_ssh.openssl_password is required when openssl_type is set")
		}
		if err := ValidateOpenSSLType(cfg.OpenSSLType); err != nil {
			return err
		}
		return nil
	}

	if hasAgeRecipients {
		seen := make(map[string]struct{}, len(cfg.AgeRecipients))
		for _, rawRecipient := range cfg.AgeRecipients {
			parsed, err := age.ParseX25519Recipient(rawRecipient)
			if err != nil {
				return fmt.Errorf("invalid tar_ssh.age_recipients entry %q: %w", rawRecipient, err)
			}
			canonical := parsed.String()
			if _, dup := seen[canonical]; dup {
				return fmt.Errorf("duplicate tar_ssh.age_recipients entry %q", canonical)
			}
			seen[canonical] = struct{}{}
		}
	}

	return nil
}

// allowedOpenSSLCiphers enumerates streamable, non-ECB OpenSSL `enc` cipher
// names. `openssl enc` passes the cipher as a `-<name>` flag in the same option
// namespace as control flags (`-out`, `-none`, `-base64`, etc.), so an explicit
// allowlist prevents option injection and silent unencrypted streams.
var allowedOpenSSLCiphers = map[string]struct{}{
	"aes-128-cbc": {}, "aes-192-cbc": {}, "aes-256-cbc": {},
	"aes-128-ctr": {}, "aes-192-ctr": {}, "aes-256-ctr": {},
	"aes-128-cfb": {}, "aes-192-cfb": {}, "aes-256-cfb": {},
	"aes-128-ofb": {}, "aes-192-ofb": {}, "aes-256-ofb": {},
	"aes128": {}, "aes192": {}, "aes256": {},
	"chacha20":         {},
	"camellia-128-cbc": {}, "camellia-192-cbc": {}, "camellia-256-cbc": {},
	"camellia-128-ctr": {}, "camellia-192-ctr": {}, "camellia-256-ctr": {},
	"camellia-128-cfb": {}, "camellia-192-cfb": {}, "camellia-256-cfb": {},
	"camellia-128-ofb": {}, "camellia-192-ofb": {}, "camellia-256-ofb": {},
	"camellia128": {}, "camellia192": {}, "camellia256": {},
	"aria-128-cbc": {}, "aria-192-cbc": {}, "aria-256-cbc": {},
	"aria-128-ctr": {}, "aria-192-ctr": {}, "aria-256-ctr": {},
	"aria-128-cfb": {}, "aria-192-cfb": {}, "aria-256-cfb": {},
	"aria-128-ofb": {}, "aria-192-ofb": {}, "aria-256-ofb": {},
	"aria128": {}, "aria192": {}, "aria256": {},
	"sm4-cbc": {}, "sm4-ctr": {}, "sm4-cfb": {}, "sm4-ofb": {}, "sm4": {},
}

// ValidateOpenSSLType validates tar_ssh.openssl_type against the allowlist of
// supported OpenSSL `enc` streaming cipher names.
func ValidateOpenSSLType(cipher string) error {
	if _, ok := allowedOpenSSLCiphers[cipher]; !ok {
		return fmt.Errorf("unsupported tar_ssh.openssl_type %q (expected a supported OpenSSL cipher such as aes-256-cbc or chacha20)", cipher)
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
		if job.ResticForget != nil && job.ResticForget.CacheDir == "" {
			job.ResticForget.CacheDir = systemdCacheDirectory
		}
		if job.ResticPrune != nil && job.ResticPrune.CacheDir == "" {
			job.ResticPrune.CacheDir = systemdCacheDirectory
		}
	}
}
