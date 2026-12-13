package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultStateFile        = "/var/lib/netheal/state.json"
	DefaultInterval         = 30 * time.Second
	DefaultRetryInterval    = 5 * time.Second
	DefaultCooldownInterval = 5 * time.Minute
	DefaultFailureThreshold = 3
	DefaultBootGrace        = 2 * time.Minute

	DefaultProbeTimeout        = 5 * time.Second
	DefaultActionTimeout       = 30 * time.Second
	DefaultActionSoak          = 30 * time.Second
	DefaultRebootSoak          = 60 * time.Second
	DefaultNotificationTimeout = 10 * time.Second
	DefaultNtfyURL             = "https://ntfy.sh"

	DefaultMaxReboots = 3
	DefaultWindow     = time.Hour
	DefaultMinGap     = 15 * time.Minute
)

// Duration wraps time.Duration for explicit Go duration strings in YAML and JSON.
type Duration time.Duration

// Std returns the underlying time.Duration.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

func (d Duration) String() string {
	return time.Duration(d).String()
}

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return fmt.Errorf("duration must be a quoted or unquoted duration string (e.g. \"30s\"), got %q", node.Value)
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(node.Value))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", node.Value, err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("duration JSON must be a duration string: %w", err)
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// QuorumMode specifies how many probes must succeed to consider connectivity healthy.
type QuorumMode string

const (
	QuorumAny   QuorumMode = "any"
	QuorumAll   QuorumMode = "all"
	QuorumCount QuorumMode = "count"
)

// Quorum represents a probe quorum policy ("any", "all", or an explicit count N).
type Quorum struct {
	Mode  QuorumMode
	Count int
}

// Required returns the number of successful probes required given total configured probes.
func (q Quorum) Required(total int) int {
	switch q.Mode {
	case QuorumAll:
		return total
	case QuorumCount:
		return q.Count
	default:
		return 1
	}
}

func (q Quorum) String() string {
	switch q.Mode {
	case QuorumAll:
		return "all"
	case QuorumCount:
		return strconv.Itoa(q.Count)
	default:
		return "any"
	}
}

func (q *Quorum) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("quorum must be \"any\", \"all\", or a positive integer")
	}
	switch node.Tag {
	case "!!str":
		switch strings.ToLower(strings.TrimSpace(node.Value)) {
		case "any":
			*q = Quorum{Mode: QuorumAny}
			return nil
		case "all":
			*q = Quorum{Mode: QuorumAll}
			return nil
		default:
			return fmt.Errorf("invalid quorum %q: expected \"any\", \"all\", or a positive integer", node.Value)
		}
	case "!!int":
		n, err := strconv.Atoi(strings.TrimSpace(node.Value))
		if err != nil || n <= 0 {
			return fmt.Errorf("invalid quorum %q: integer quorum must be >= 1", node.Value)
		}
		*q = Quorum{Mode: QuorumCount, Count: n}
		return nil
	default:
		return fmt.Errorf("invalid quorum %q: expected \"any\", \"all\", or a positive integer", node.Value)
	}
}

type ProbeType string

const (
	ProbeTCP  ProbeType = "tcp"
	ProbeDNS  ProbeType = "dns"
	ProbeHTTP ProbeType = "http"
)

type AddressFamily string

const (
	FamilyAny  AddressFamily = "any"
	FamilyIPv4 AddressFamily = "ipv4"
	FamilyIPv6 AddressFamily = "ipv6"
)

type ActionType string

const (
	ActionRestartUnit ActionType = "restart_unit"
	ActionExec        ActionType = "exec"
	ActionReboot      ActionType = "reboot"
)

type NotificationType string

const (
	NotifyNtfy    NotificationType = "ntfy"
	NotifyWebhook NotificationType = "webhook"
)

// Config is the root configuration for netheal.
type Config struct {
	StateFile     string               `yaml:"state_file"`
	Monitor       MonitorConfig        `yaml:"monitor"`
	Probes        []ProbeConfig        `yaml:"probes"`
	Actions       []ActionConfig       `yaml:"actions"`
	RebootBudget  RebootBudgetConfig   `yaml:"reboot_budget"`
	Notifications []NotificationConfig `yaml:"notifications"`
}

// MonitorConfig controls probe cadence, failure thresholds, and boot grace.
type MonitorConfig struct {
	Interval         Duration `yaml:"interval"`
	RetryInterval    Duration `yaml:"retry_interval"`
	CooldownInterval Duration `yaml:"cooldown_interval"`
	FailureThreshold int      `yaml:"failure_threshold"`
	BootGrace        Duration `yaml:"boot_grace"`
	Quorum           Quorum   `yaml:"quorum"`
}

// ProbeConfig defines one connectivity probe.
type ProbeConfig struct {
	Name           string        `yaml:"name"`
	Type           ProbeType     `yaml:"type"`
	Target         string        `yaml:"target"`
	Domain         string        `yaml:"domain"`
	Server         string        `yaml:"server"`
	URL            string        `yaml:"url"`
	Method         string        `yaml:"method"`
	ExpectedStatus int           `yaml:"expected_status"`
	Timeout        *Duration     `yaml:"timeout"`
	Interface      string        `yaml:"interface"`
	Family         AddressFamily `yaml:"family"`
}

// TimeoutDuration returns the configured probe timeout or the default.
func (p ProbeConfig) TimeoutDuration() time.Duration {
	if p.Timeout != nil {
		return p.Timeout.Std()
	}
	return DefaultProbeTimeout
}

// ActionConfig defines one step in the ordered escalation ladder.
type ActionConfig struct {
	Name    string     `yaml:"name"`
	Type    ActionType `yaml:"type"`
	Unit    string     `yaml:"unit"`
	Argv    []string   `yaml:"argv"`
	Timeout *Duration  `yaml:"timeout"`
	Soak    *Duration  `yaml:"soak"`
}

// TimeoutDuration returns the configured action timeout or the default.
func (a ActionConfig) TimeoutDuration() time.Duration {
	if a.Timeout != nil {
		return a.Timeout.Std()
	}
	return DefaultActionTimeout
}

// SoakDuration returns the post-action soak window before re-probing.
func (a ActionConfig) SoakDuration() time.Duration {
	if a.Soak != nil {
		return a.Soak.Std()
	}
	if a.Type == ActionReboot {
		return DefaultRebootSoak
	}
	return DefaultActionSoak
}

// RebootBudgetConfig guards against unattended reboot loops.
type RebootBudgetConfig struct {
	MaxReboots int      `yaml:"max_reboots"`
	Window     Duration `yaml:"window"`
	MinGap     Duration `yaml:"min_gap"`
}

// NotificationConfig defines a deferred post-mortem notification target.
type NotificationConfig struct {
	Name          string            `yaml:"name"`
	Type          NotificationType  `yaml:"type"`
	URL           string            `yaml:"url"`
	Topic         string            `yaml:"topic"`
	Token         string            `yaml:"token"`
	TokenFile     string            `yaml:"token_file"`
	Headers       map[string]string `yaml:"headers"`
	Timeout       *Duration         `yaml:"timeout"`
	ResolvedToken string            `yaml:"-"`
}

// TimeoutDuration returns the configured notification request timeout or the default.
func (n NotificationConfig) TimeoutDuration() time.Duration {
	if n.Timeout != nil {
		return n.Timeout.Std()
	}
	return DefaultNotificationTimeout
}

// DefaultConfig returns a Config pre-populated with safe defaults.
func DefaultConfig() Config {
	return Config{
		Monitor: MonitorConfig{
			Interval:         Duration(DefaultInterval),
			RetryInterval:    Duration(DefaultRetryInterval),
			CooldownInterval: Duration(DefaultCooldownInterval),
			FailureThreshold: DefaultFailureThreshold,
			BootGrace:        Duration(DefaultBootGrace),
			Quorum:           Quorum{Mode: QuorumAny},
		},
		RebootBudget: RebootBudgetConfig{
			MaxReboots: DefaultMaxReboots,
			Window:     Duration(DefaultWindow),
			MinGap:     Duration(DefaultMinGap),
		},
	}
}

// Load reads, strictly parses, normalizes, and validates a YAML configuration file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data)
}

// Parse strictly parses, normalizes, and validates YAML configuration bytes.
func Parse(data []byte) (Config, error) {
	cfg := DefaultConfig()

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, errors.New("configuration file is empty")
		}
		return Config{}, fmt.Errorf("parse YAML config: %w", err)
	}

	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("configuration must contain a single YAML document")
	}

	if err := cfg.normalizeAndValidate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ResolveStateFile resolves the state file path using precedence:
// explicitFlag > config.StateFile > $STATE_DIRECTORY/state.json > DefaultStateFile.
func ResolveStateFile(explicitFlag, configStateFile, envStateDirectory string) string {
	if trimmed := strings.TrimSpace(explicitFlag); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(configStateFile); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(envStateDirectory); trimmed != "" {
		// systemd joins multiple StateDirectory= entries with ':'; use the first non-empty entry.
		for dir := range strings.SplitSeq(trimmed, ":") {
			if dir = strings.TrimSpace(dir); dir != "" {
				return filepath.Join(dir, "state.json")
			}
		}
	}
	return DefaultStateFile
}

func (c *Config) normalizeAndValidate() error {
	if c.Monitor.Interval.Std() <= 0 {
		return errors.New("monitor.interval must be positive")
	}
	if c.Monitor.RetryInterval.Std() <= 0 {
		return errors.New("monitor.retry_interval must be positive")
	}
	if c.Monitor.CooldownInterval.Std() <= 0 {
		return errors.New("monitor.cooldown_interval must be positive")
	}
	if c.Monitor.FailureThreshold <= 0 {
		return errors.New("monitor.failure_threshold must be >= 1")
	}
	if c.Monitor.BootGrace.Std() < 0 {
		return errors.New("monitor.boot_grace must be >= 0")
	}

	if len(c.Probes) == 0 {
		return errors.New("at least one probe must be configured")
	}
	if c.Monitor.Quorum.Mode == QuorumCount && c.Monitor.Quorum.Count > len(c.Probes) {
		return fmt.Errorf("monitor.quorum (%d) exceeds configured probe count (%d)", c.Monitor.Quorum.Count, len(c.Probes))
	}

	if err := c.validateProbes(); err != nil {
		return err
	}
	if err := c.validateActions(); err != nil {
		return err
	}
	if err := c.validateRebootBudget(); err != nil {
		return err
	}
	if err := c.validateNotifications(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateProbes() error {
	seenNames := make(map[string]struct{}, len(c.Probes))
	for i := range c.Probes {
		p := &c.Probes[i]
		p.Type = ProbeType(strings.ToLower(strings.TrimSpace(string(p.Type))))
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			p.Name = fmt.Sprintf("%s-%d", p.Type, i+1)
		}
		if _, exists := seenNames[p.Name]; exists {
			return fmt.Errorf("probes[%d]: duplicate probe name %q", i, p.Name)
		}
		seenNames[p.Name] = struct{}{}

		if p.Timeout != nil && p.Timeout.Std() <= 0 {
			return fmt.Errorf("probes[%d] (%s): timeout must be positive", i, p.Name)
		}

		p.Family = AddressFamily(strings.ToLower(strings.TrimSpace(string(p.Family))))
		if p.Family == "" {
			p.Family = FamilyAny
		}
		switch p.Family {
		case FamilyAny, FamilyIPv4, FamilyIPv6:
		default:
			return fmt.Errorf("probes[%d] (%s): invalid family %q (expected any, ipv4, or ipv6)", i, p.Name, p.Family)
		}

		p.Interface = strings.TrimSpace(p.Interface)
		if p.Interface != "" {
			if len(p.Interface) > 15 || strings.Contains(p.Interface, "/") || containsWhitespaceOrControl(p.Interface) {
				return fmt.Errorf("probes[%d] (%s): interface %q is invalid (max 15 chars, no slashes or whitespace)", i, p.Name, p.Interface)
			}
		}

		switch p.Type {
		case ProbeTCP:
			if p.Domain != "" || p.Server != "" || p.URL != "" || p.Method != "" || p.ExpectedStatus != 0 {
				return fmt.Errorf("probes[%d] (%s): tcp probe does not accept dns/http fields (domain, server, url, method, expected_status)", i, p.Name)
			}
			p.Target = strings.TrimSpace(p.Target)
			if err := validateHostPort(p.Target); err != nil {
				return fmt.Errorf("probes[%d] (%s): invalid tcp target %q: %w", i, p.Name, p.Target, err)
			}
		case ProbeDNS:
			if p.Target != "" || p.URL != "" || p.Method != "" || p.ExpectedStatus != 0 {
				return fmt.Errorf("probes[%d] (%s): dns probe does not accept tcp/http fields (target, url, method, expected_status)", i, p.Name)
			}
			p.Domain = strings.TrimSpace(p.Domain)
			if p.Domain == "" || containsWhitespaceOrControl(p.Domain) {
				return fmt.Errorf("probes[%d] (%s): dns probe requires a valid domain", i, p.Name)
			}
			p.Server = strings.TrimSpace(p.Server)
			if p.Server != "" {
				normalized, err := normalizeDNSServer(p.Server)
				if err != nil {
					return fmt.Errorf("probes[%d] (%s): invalid dns server %q: %w", i, p.Name, p.Server, err)
				}
				p.Server = normalized
			}
		case ProbeHTTP:
			if p.Target != "" || p.Domain != "" || p.Server != "" {
				return fmt.Errorf("probes[%d] (%s): http probe does not accept tcp/dns fields (target, domain, server)", i, p.Name)
			}
			p.URL = strings.TrimSpace(p.URL)
			if err := validateHTTPURL(p.URL); err != nil {
				return fmt.Errorf("probes[%d] (%s): invalid http url %q: %w", i, p.Name, p.URL, err)
			}
			p.Method = strings.ToUpper(strings.TrimSpace(p.Method))
			if p.Method == "" {
				p.Method = http.MethodGet
			}
			if p.Method != http.MethodGet && p.Method != http.MethodHead {
				return fmt.Errorf("probes[%d] (%s): invalid http method %q (expected GET or HEAD)", i, p.Name, p.Method)
			}
			if p.ExpectedStatus != 0 && (p.ExpectedStatus < 100 || p.ExpectedStatus > 599) {
				return fmt.Errorf("probes[%d] (%s): expected_status %d must be 0 (any 2xx) or 100..599", i, p.Name, p.ExpectedStatus)
			}
		default:
			return fmt.Errorf("probes[%d]: unsupported probe type %q (expected tcp, dns, or http)", i, p.Type)
		}
	}
	return nil
}

func (c *Config) validateActions() error {
	for i := range c.Actions {
		a := &c.Actions[i]
		a.Type = ActionType(strings.ToLower(strings.TrimSpace(string(a.Type))))
		a.Name = strings.TrimSpace(a.Name)

		if a.Timeout != nil && a.Timeout.Std() <= 0 {
			return fmt.Errorf("actions[%d]: timeout must be positive", i)
		}
		if a.Soak != nil && a.Soak.Std() < 0 {
			return fmt.Errorf("actions[%d]: soak must be >= 0", i)
		}

		switch a.Type {
		case ActionRestartUnit:
			if len(a.Argv) > 0 {
				return fmt.Errorf("actions[%d]: restart_unit does not accept argv", i)
			}
			a.Unit = strings.TrimSpace(a.Unit)
			if a.Unit == "" {
				return fmt.Errorf("actions[%d]: restart_unit requires unit", i)
			}
			if strings.HasPrefix(a.Unit, "-") || containsWhitespaceOrControl(a.Unit) {
				return fmt.Errorf("actions[%d]: invalid systemd unit name %q", i, a.Unit)
			}
			if a.Name == "" {
				a.Name = fmt.Sprintf("restart_unit(%s)", a.Unit)
			}
		case ActionExec:
			if a.Unit != "" {
				return fmt.Errorf("actions[%d]: exec does not accept unit", i)
			}
			if len(a.Argv) == 0 || a.Argv[0] == "" || strings.TrimSpace(a.Argv[0]) != a.Argv[0] || containsControl(a.Argv[0]) {
				return fmt.Errorf("actions[%d]: exec requires non-empty argv with valid executable path", i)
			}
			if a.Name == "" {
				a.Name = fmt.Sprintf("exec(%s)", a.Argv[0])
			}
		case ActionReboot:
			if a.Unit != "" || len(a.Argv) > 0 {
				return fmt.Errorf("actions[%d]: reboot does not accept unit or argv", i)
			}
			if a.Name == "" {
				a.Name = "reboot"
			}
		default:
			return fmt.Errorf("actions[%d]: unsupported action type %q (expected restart_unit, exec, or reboot)", i, a.Type)
		}
	}
	return nil
}

func (c *Config) validateRebootBudget() error {
	if c.RebootBudget.MaxReboots < 0 {
		return errors.New("reboot_budget.max_reboots must be >= 0")
	}
	if c.RebootBudget.Window.Std() < 0 {
		return errors.New("reboot_budget.window must be >= 0")
	}
	if c.RebootBudget.MaxReboots > 0 && c.RebootBudget.Window.Std() <= 0 {
		return errors.New("reboot_budget.window must be positive when max_reboots > 0")
	}
	if c.RebootBudget.MinGap.Std() < 0 {
		return errors.New("reboot_budget.min_gap must be >= 0")
	}
	return nil
}

func (c *Config) validateNotifications() error {
	seenNames := make(map[string]struct{}, len(c.Notifications))
	for i := range c.Notifications {
		n := &c.Notifications[i]
		n.Type = NotificationType(strings.ToLower(strings.TrimSpace(string(n.Type))))
		n.Name = strings.TrimSpace(n.Name)
		if n.Name == "" {
			n.Name = fmt.Sprintf("%s-%d", n.Type, i+1)
		}
		if _, exists := seenNames[n.Name]; exists {
			return fmt.Errorf("notifications[%d]: duplicate notification name %q", i, n.Name)
		}
		seenNames[n.Name] = struct{}{}

		if n.Timeout != nil && n.Timeout.Std() <= 0 {
			return fmt.Errorf("notifications[%d] (%s): timeout must be positive", i, n.Name)
		}

		n.Token = strings.TrimSpace(n.Token)
		n.TokenFile = strings.TrimSpace(n.TokenFile)
		if n.Token != "" && n.TokenFile != "" {
			return fmt.Errorf("notifications[%d] (%s): token and token_file are mutually exclusive", i, n.Name)
		}
		if n.TokenFile != "" {
			raw, err := os.ReadFile(n.TokenFile)
			if err != nil {
				return fmt.Errorf("notifications[%d] (%s): read token_file %q: %w", i, n.Name, n.TokenFile, err)
			}
			resolved := strings.TrimSpace(string(raw))
			if resolved == "" {
				return fmt.Errorf("notifications[%d] (%s): token_file %q is empty", i, n.Name, n.TokenFile)
			}
			n.ResolvedToken = resolved
		} else {
			n.ResolvedToken = n.Token
		}

		for key, val := range n.Headers {
			if strings.TrimSpace(key) == "" || containsWhitespaceOrControl(key) || strings.Contains(key, ":") {
				return fmt.Errorf("notifications[%d] (%s): invalid header name %q", i, n.Name, key)
			}
			if strings.ContainsAny(val, "\r\n") {
				return fmt.Errorf("notifications[%d] (%s): header %q value must not contain CR/LF", i, n.Name, key)
			}
		}

		switch n.Type {
		case NotifyNtfy:
			n.URL = strings.TrimSpace(n.URL)
			if n.URL == "" {
				n.URL = DefaultNtfyURL
			}
			if err := validateHTTPURL(n.URL); err != nil {
				return fmt.Errorf("notifications[%d] (%s): invalid ntfy url %q: %w", i, n.Name, n.URL, err)
			}
			n.Topic = strings.TrimSpace(n.Topic)
			if n.Topic == "" || containsWhitespaceOrControl(n.Topic) || strings.ContainsAny(n.Topic, "/?#%") {
				return fmt.Errorf("notifications[%d] (%s): ntfy requires a valid topic without slashes, query/fragment characters, or whitespace", i, n.Name)
			}
		case NotifyWebhook:
			if n.Topic != "" {
				return fmt.Errorf("notifications[%d] (%s): webhook does not accept topic", i, n.Name)
			}
			n.URL = strings.TrimSpace(n.URL)
			if err := validateHTTPURL(n.URL); err != nil {
				return fmt.Errorf("notifications[%d] (%s): invalid webhook url %q: %w", i, n.Name, n.URL, err)
			}
		default:
			return fmt.Errorf("notifications[%d]: unsupported notification type %q (expected ntfy or webhook)", i, n.Type)
		}
	}
	return nil
}

func validateHostPort(target string) error {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(host) == "" || containsWhitespaceOrControl(host) {
		return errors.New("empty or invalid host")
	}
	if strings.HasPrefix(target, "[") && net.ParseIP(host) == nil {
		return fmt.Errorf("bracketed host %q must be a valid IP literal", host)
	}
	if portStr == "" || !isDigitsOnly(portStr) {
		return fmt.Errorf("port %q out of range 1..65535", portStr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("port %q out of range 1..65535", portStr)
	}
	return nil
}

func normalizeDNSServer(server string) (string, error) {
	if _, _, err := net.SplitHostPort(server); err == nil {
		if err := validateHostPort(server); err != nil {
			return "", err
		}
		return server, nil
	}
	// Accept bare IPv4, bare IPv6, or bare hostname (no colons) and append default DNS port 53.
	if containsWhitespaceOrControl(server) {
		return "", errors.New("contains whitespace or control characters")
	}
	if strings.Contains(server, ":") && net.ParseIP(server) == nil {
		return "", errors.New("invalid IPv6 literal or host:port")
	}
	withPort := net.JoinHostPort(server, "53")
	if err := validateHostPort(withPort); err != nil {
		return "", err
	}
	return withPort, nil
}

func validateHTTPURL(raw string) error {
	if raw == "" {
		return errors.New("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q (expected http or https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("missing host")
	}
	return nil
}

func containsWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func containsControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isDigitsOnly(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
