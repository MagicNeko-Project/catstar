package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseMinimalValidConfigAppliesDefaults(t *testing.T) {
	yamlData := `
probes:
  - type: tcp
    target: 1.1.1.1:443
`
	cfg, err := Parse([]byte(yamlData))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Monitor.Interval.Std() != DefaultInterval {
		t.Errorf("interval = %v, want %v", cfg.Monitor.Interval.Std(), DefaultInterval)
	}
	if cfg.Monitor.RetryInterval.Std() != DefaultRetryInterval {
		t.Errorf("retry_interval = %v, want %v", cfg.Monitor.RetryInterval.Std(), DefaultRetryInterval)
	}
	if cfg.Monitor.CooldownInterval.Std() != DefaultCooldownInterval {
		t.Errorf("cooldown_interval = %v, want %v", cfg.Monitor.CooldownInterval.Std(), DefaultCooldownInterval)
	}
	if cfg.Monitor.FailureThreshold != DefaultFailureThreshold {
		t.Errorf("failure_threshold = %d, want %d", cfg.Monitor.FailureThreshold, DefaultFailureThreshold)
	}
	if cfg.Monitor.BootGrace.Std() != DefaultBootGrace {
		t.Errorf("boot_grace = %v, want %v", cfg.Monitor.BootGrace.Std(), DefaultBootGrace)
	}
	if cfg.Monitor.Quorum.Required(1) != 1 || cfg.Monitor.Quorum.String() != "any" {
		t.Errorf("quorum = %+v, want any", cfg.Monitor.Quorum)
	}
	if cfg.RebootBudget.MaxReboots != DefaultMaxReboots {
		t.Errorf("max_reboots = %d, want %d", cfg.RebootBudget.MaxReboots, DefaultMaxReboots)
	}
	if cfg.Probes[0].Name != "tcp-1" {
		t.Errorf("probe default name = %q, want tcp-1", cfg.Probes[0].Name)
	}
	if cfg.Probes[0].Family != FamilyAny {
		t.Errorf("probe default family = %q, want any", cfg.Probes[0].Family)
	}
	if cfg.Probes[0].TimeoutDuration() != DefaultProbeTimeout {
		t.Errorf("probe default timeout = %v, want %v", cfg.Probes[0].TimeoutDuration(), DefaultProbeTimeout)
	}
}

func TestParsePreservesExplicitZeroValues(t *testing.T) {
	yamlData := `
monitor:
  boot_grace: 0s
probes:
  - type: tcp
    target: 1.1.1.1:443
actions:
  - type: restart_unit
    unit: wg-quick@wg0.service
    soak: 0s
  - type: reboot
reboot_budget:
  max_reboots: 0
  min_gap: 0s
`
	cfg, err := Parse([]byte(yamlData))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Monitor.BootGrace.Std() != 0 {
		t.Errorf("boot_grace = %v, want 0", cfg.Monitor.BootGrace.Std())
	}
	if cfg.Actions[0].SoakDuration() != 0 {
		t.Errorf("actions[0].soak = %v, want 0", cfg.Actions[0].SoakDuration())
	}
	if cfg.Actions[1].SoakDuration() != DefaultRebootSoak {
		t.Errorf("actions[1].soak = %v, want %v", cfg.Actions[1].SoakDuration(), DefaultRebootSoak)
	}
	if cfg.RebootBudget.MaxReboots != 0 {
		t.Errorf("max_reboots = %d, want 0", cfg.RebootBudget.MaxReboots)
	}
	if cfg.RebootBudget.MinGap.Std() != 0 {
		t.Errorf("min_gap = %v, want 0", cfg.RebootBudget.MinGap.Std())
	}
}

func TestParseFullConfigWithTokenFile(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "ntfy.token")
	if err := os.WriteFile(tokenPath, []byte("  test-secret-token \n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	yamlData := `
state_file: /tmp/netheal-test/state.json
monitor:
  interval: 45s
  retry_interval: 10s
  cooldown_interval: 10m
  failure_threshold: 4
  boot_grace: 90s
  quorum: 2
probes:
  - name: cf-tcp
    type: tcp
    target: "[2606:4700:4700::1111]:443"
    family: ipv6
    interface: eth0
    timeout: 4s
  - name: cf-dns
    type: dns
    domain: example.com
    server: 1.1.1.1
    family: ipv4
  - name: check-http
    type: http
    url: https://example.com/generate_204
    method: HEAD
    expected_status: 204
actions:
  - type: restart_unit
    unit: systemd-networkd.service
  - type: exec
    argv: ["/usr/sbin/ip", "link", "show"]
    timeout: 15s
    soak: 10s
  - type: reboot
reboot_budget:
  max_reboots: 2
  window: 2h
  min_gap: 20m
notifications:
  - name: ops-ntfy
    type: ntfy
    topic: netheal-alerts
    token_file: ` + tokenPath + `
  - name: ops-hook
    type: webhook
    url: https://hooks.example.com/events
    token: inline-token
    headers:
      X-Source: netheal
`
	cfg, err := Parse([]byte(yamlData))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Monitor.Quorum.Required(3) != 2 || cfg.Monitor.Quorum.String() != "2" {
		t.Errorf("quorum = %+v, want count=2", cfg.Monitor.Quorum)
	}
	if cfg.Probes[1].Server != "1.1.1.1:53" {
		t.Errorf("dns server normalized = %q, want 1.1.1.1:53", cfg.Probes[1].Server)
	}
	if cfg.Probes[2].Method != "HEAD" || cfg.Probes[2].ExpectedStatus != 204 {
		t.Errorf("http probe = %+v", cfg.Probes[2])
	}
	if cfg.Actions[0].Name != "restart_unit(systemd-networkd.service)" {
		t.Errorf("action[0].name = %q", cfg.Actions[0].Name)
	}
	if cfg.Actions[1].Name != "exec(/usr/sbin/ip)" || cfg.Actions[1].TimeoutDuration() != 15*time.Second {
		t.Errorf("action[1] = %+v", cfg.Actions[1])
	}
	if cfg.Notifications[0].URL != DefaultNtfyURL {
		t.Errorf("ntfy default url = %q, want %q", cfg.Notifications[0].URL, DefaultNtfyURL)
	}
	if cfg.Notifications[0].ResolvedToken != "test-secret-token" {
		t.Errorf("ntfy resolved token = %q, want test-secret-token", cfg.Notifications[0].ResolvedToken)
	}
	if cfg.Notifications[1].ResolvedToken != "inline-token" {
		t.Errorf("webhook resolved token = %q, want inline-token", cfg.Notifications[1].ResolvedToken)
	}
}

func TestParseRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "empty file",
			yaml:    "",
			wantErr: "empty",
		},
		{
			name:    "unknown field rejected",
			yaml:    "bogus_key: 123\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "bogus_key",
		},
		{
			name:    "multi document rejected",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\n---\nprobes: []\n",
			wantErr: "single YAML document",
		},
		{
			name:    "no probes",
			yaml:    "monitor:\n  interval: 10s\n",
			wantErr: "at least one probe",
		},
		{
			name:    "quorum exceeds probe count",
			yaml:    "monitor:\n  quorum: 2\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "exceeds configured probe count",
		},
		{
			name:    "invalid quorum string",
			yaml:    "monitor:\n  quorum: majority\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "invalid quorum",
		},
		{
			name:    "zero integer quorum",
			yaml:    "monitor:\n  quorum: 0\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "integer quorum must be >= 1",
		},
		{
			name:    "bare integer duration rejected",
			yaml:    "monitor:\n  interval: 30\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "duration string",
		},
		{
			name:    "negative boot grace",
			yaml:    "monitor:\n  boot_grace: -1s\nprobes:\n  - type: tcp\n    target: 1.1.1.1:443\n",
			wantErr: "boot_grace",
		},
		{
			name:    "duplicate probe name",
			yaml:    "probes:\n  - name: p1\n    type: tcp\n    target: 1.1.1.1:443\n  - name: p1\n    type: tcp\n    target: 8.8.8.8:53\n",
			wantErr: "duplicate probe name",
		},
		{
			name:    "tcp missing port",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1\n",
			wantErr: "invalid tcp target",
		},
		{
			name:    "http invalid scheme",
			yaml:    "probes:\n  - type: http\n    url: ftp://example.com\n",
			wantErr: "unsupported scheme",
		},
		{
			name:    "http empty hostname with port",
			yaml:    "probes:\n  - type: http\n    url: https://:443/health\n",
			wantErr: "missing host",
		},
		{
			name:    "http invalid method",
			yaml:    "probes:\n  - type: http\n    url: https://example.com\n    method: POST\n",
			wantErr: "invalid http method",
		},
		{
			name:    "http invalid expected status",
			yaml:    "probes:\n  - type: http\n    url: https://example.com\n    expected_status: 999\n",
			wantErr: "expected_status",
		},
		{
			name:    "restart_unit flag injection blocked",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nactions:\n  - type: restart_unit\n    unit: --force\n",
			wantErr: "invalid systemd unit",
		},
		{
			name:    "exec empty argv",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nactions:\n  - type: exec\n    argv: []\n",
			wantErr: "non-empty argv",
		},
		{
			name:    "ntfy slash in topic",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nnotifications:\n  - type: ntfy\n    topic: bad/topic\n",
			wantErr: "valid topic",
		},
		{
			name:    "token and token_file mutually exclusive",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nnotifications:\n  - type: webhook\n    url: https://example.com/hook\n    token: abc\n    token_file: /nonexistent\n",
			wantErr: "mutually exclusive",
		},
		{
			name:    "negative max reboots",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nreboot_budget:\n  max_reboots: -1\n",
			wantErr: "max_reboots",
		},
		{
			name:    "negative reboot window when max_reboots zero",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nreboot_budget:\n  max_reboots: 0\n  window: -5m\n",
			wantErr: "reboot_budget.window",
		},
		{
			name:    "dns probe rejects tcp target field",
			yaml:    "probes:\n  - type: dns\n    domain: example.com\n    target: 1.1.1.1:53\n",
			wantErr: "does not accept tcp/http fields",
		},
		{
			name:    "tcp probe rejects http url field",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\n    url: https://example.com\n",
			wantErr: "does not accept dns/http fields",
		},
		{
			name:    "http probe rejects dns server field",
			yaml:    "probes:\n  - type: http\n    url: https://example.com\n    server: 1.1.1.1\n",
			wantErr: "does not accept tcp/dns fields",
		},
		{
			name:    "dns server rejects malformed multi-colon host",
			yaml:    "probes:\n  - type: dns\n    domain: example.com\n    server: bad:host:name\n",
			wantErr: "invalid dns server",
		},
		{
			name:    "tcp rejects bracketed non-IP host",
			yaml:    "probes:\n  - type: tcp\n    target: \"[not-an-ip]:443\"\n",
			wantErr: "must be a valid IP literal",
		},
		{
			name:    "tcp rejects signed port",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:+443\n",
			wantErr: "out of range",
		},
		{
			name:    "probe interface exceeding IFNAMSIZ rejected",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\n    interface: this_interface_name_is_too_long\n",
			wantErr: "max 15 chars",
		},
		{
			name:    "restart_unit rejects argv",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nactions:\n  - type: restart_unit\n    unit: foo.service\n    argv: [\"/bin/true\"]\n",
			wantErr: "does not accept argv",
		},
		{
			name:    "reboot rejects unit",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nactions:\n  - type: reboot\n    unit: foo.service\n",
			wantErr: "does not accept unit or argv",
		},
		{
			name:    "ntfy query char in topic rejected",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nnotifications:\n  - type: ntfy\n    topic: alerts?priority=5\n",
			wantErr: "valid topic",
		},
		{
			name:    "webhook rejects topic",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nnotifications:\n  - type: webhook\n    url: https://example.com/hook\n    topic: ops\n",
			wantErr: "does not accept topic",
		},
		{
			name:    "notification header rejects CRLF in value",
			yaml:    "probes:\n  - type: tcp\n    target: 1.1.1.1:443\nnotifications:\n  - type: ntfy\n    topic: ops\n    headers:\n      X-Test: \"bad\\r\\nvalue\"\n",
			wantErr: "CR/LF",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestResolveStateFilePrecedence(t *testing.T) {
	if got := ResolveStateFile("/flag/s.json", "/cfg/s.json", "/env"); got != "/flag/s.json" {
		t.Errorf("flag precedence failed: got %q", got)
	}
	if got := ResolveStateFile("", "/cfg/s.json", "/env"); got != "/cfg/s.json" {
		t.Errorf("config precedence failed: got %q", got)
	}
	if got := ResolveStateFile("", "", "/var/lib/netheal/wan0/"); got != "/var/lib/netheal/wan0/state.json" {
		t.Errorf("env precedence failed: got %q", got)
	}
	if got := ResolveStateFile("", "", "/var/lib/netheal/wan0:/var/lib/netheal/backup"); got != "/var/lib/netheal/wan0/state.json" {
		t.Errorf("colon-separated STATE_DIRECTORY failed: got %q", got)
	}
	if got := ResolveStateFile("", "", ""); got != DefaultStateFile {
		t.Errorf("default fallback failed: got %q", got)
	}
}

func TestDurationJSONRoundTrip(t *testing.T) {
	orig := Duration(90 * time.Second)
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if string(data) != `"1m30s"` {
		t.Fatalf("Marshal = %s, want \"1m30s\"", data)
	}
	var decoded Duration
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if decoded != orig {
		t.Errorf("round-trip = %v, want %v", decoded, orig)
	}
}
