package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/identity"
)

func testDeviceID(seed string) string {
	return identity.DeviceIDFromCertDER([]byte(seed)).String()
}

func TestParseValidFullNodeConfig(t *testing.T) {
	relayID := testDeviceID("test-relay-1")
	nasID := testDeviceID("test-peer-nas")
	vpsID := testDeviceID("test-peer-vps")

	yamlText := `
name: workstation
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control_socket: /run/syncd/api.sock
transport:
  listen:
    - tcp://0.0.0.0:22000
    - quic://[::]:22000
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + relayID + `
      token_file: /etc/syncd/relay.token
  limits:
    send: 20MB/s
    recv: 50MiB/s
peers:
  nas:
    id: ` + nasID + `
    endpoints:
      - tcp://10.10.0.2:22000
    relays: [primary]
  vps-hub:
    id: ` + vpsID + `
    endpoints:
      - tcp://vps.example.com:22000
    untrusted: true
folders:
  notes:
    path: /home/user/notes
    mode: sync
    peers:
      - nas
      - peer: vps-hub
        password_file: /etc/syncd/notes-e2e.pass
    ignore:
      - ".DS_Store"
      - "*.tmp"
    conflicts: 10
    preserve:
      permissions: true
      ownership: false
      xattrs: false
    rescan_interval: 30m
    min_disk_free: 2%
`

	cfg, err := Parse([]byte(yamlText))
	if err != nil {
		t.Fatalf("Parse valid config failed: %v", err)
	}
	if cfg.SyncthingBin != DefaultSyncthingBin {
		t.Fatalf("SyncthingBin got %q, want %q", cfg.SyncthingBin, DefaultSyncthingBin)
	}
	if len(cfg.Folders["notes"].Peers) != 2 {
		t.Fatalf("expected 2 folder peers, got %d", len(cfg.Folders["notes"].Peers))
	}
	if cfg.Folders["notes"].Peers[0].Peer != "nas" || cfg.Folders["notes"].Peers[0].PasswordFile != "" {
		t.Fatalf("unexpected first folder peer: %+v", cfg.Folders["notes"].Peers[0])
	}
	if cfg.Folders["notes"].Peers[1].Peer != "vps-hub" || cfg.Folders["notes"].Peers[1].PasswordFile != "/etc/syncd/notes-e2e.pass" {
		t.Fatalf("unexpected second folder peer: %+v", cfg.Folders["notes"].Peers[1])
	}
	if cfg.Folders["notes"].RescanInterval.Std() != 30*time.Minute {
		t.Fatalf("rescan_interval got %v, want 30m", cfg.Folders["notes"].RescanInterval.Std())
	}
	if cfg.Peers["nas"].Compression != "metadata" {
		t.Fatalf("default compression got %q, want metadata", cfg.Peers["nas"].Compression)
	}
}

func TestParseRejectsInvalidNodeConfigs(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "empty_document",
			yaml:    "",
			wantErr: "empty",
		},
		{
			name: "unknown_top_level_field",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
mystery_key: true
`,
			wantErr: "mystery_key",
		},
		{
			name: "multi_document_yaml",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
---
identity: /var/lib/syncd/identity2
`,
			wantErr: "single YAML document",
		},
		{
			name: "relative_identity_path",
			yaml: `
identity: var/lib/syncd/identity
data_dir: /var/lib/syncd/data
`,
			wantErr: "absolute path",
		},
		{
			name: "forbidden_default_listen",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  listen: ["default"]
`,
			wantErr: "scheme",
		},
		{
			name: "forbidden_relay_in_listen",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  listen: ["relay://relay.example.com:22067"]
`,
			wantErr: "scheme",
		},
		{
			name: "bad_device_id_checksum",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  nas:
    id: P56IOI7-MZJNU2A-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
`,
			wantErr: "check digit",
		},
		{
			name: "duplicate_peer_device_id",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  nas1:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
  nas2:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
`,
			wantErr: "duplicates",
		},
		{
			name: "peer_unknown_relay_ref",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  nas:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
    relays: [nonexistent]
`,
			wantErr: "unknown relay",
		},
		{
			name: "untrusted_peer_without_password_file",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  vps:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
    untrusted: true
folders:
  notes:
    path: /srv/notes
    mode: sync
    peers: [vps]
`,
			wantErr: "requires password_file",
		},
		{
			name: "receive_encrypted_with_password_file",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  laptop:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
folders:
  vault:
    path: /srv/vault
    mode: receive_encrypted
    peers:
      - peer: laptop
        password_file: /etc/syncd/vault.pass
`,
			wantErr: "must not set password_file",
		},
		{
			name: "unknown_field_in_folder_peer_mapping",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  nas:
    id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
folders:
  notes:
    path: /srv/notes
    peers:
      - peer: nas
        bogus: 123
`,
			wantErr: "unknown field",
		},
		{
			name: "invalid_folder_mode",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    mode: mirror
`,
			wantErr: "mode",
		},
		{
			name: "non_canonical_uppercase_scheme_listen",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  listen: ["TCP://0.0.0.0:22000"]
`,
			wantErr: "canonical form",
		},
		{
			name: "trailing_slash_in_listen",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  listen: ["tcp://0.0.0.0:22000/"]
`,
			wantErr: "unexpected path",
		},
		{
			name: "invalid_relay_host_with_slash",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  relays:
    primary:
      address: relay.example.com/bad:22067
      id: P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2
`,
			wantErr: "invalid host",
		},
		{
			name: "subsecond_rescan_interval",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    rescan_interval: 500ms
`,
			wantErr: "whole number of seconds",
		},
		{
			name: "rescan_interval_exceeds_max_and_int32_seconds",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    rescan_interval: 600000h
`,
			wantErr: "exceeds 365d maximum",
		},
		{
			name: "multiline_ignore_pattern",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    ignore:
      - "*.tmp\n!keep"
`,
			wantErr: "without newlines",
		},
		{
			name: "duplicate_folder_paths",
			yaml: `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/notes
  b:
    path: /srv/notes/
`,
			wantErr: "duplicates",
		},
		{
			name: "identity_equals_data_dir",
			yaml: `
identity: /var/lib/syncd/same
data_dir: /var/lib/syncd/same/
`,
			wantErr: "distinct directories",
		},
		{
			name: "runtime_equals_data_dir",
			yaml: `
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
runtime_dir: /var/lib/syncd/data
`,
			wantErr: "must not equal data_dir",
		},
		{
			name: "control_socket_dot_dir",
			yaml: `
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
control_socket: /run/syncd/.
`,
			wantErr: "not a directory",
		},
		{
			name: "folder_overlaps_data_dir",
			yaml: `
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  bad:
    path: /var/lib/syncd/data
`,
			wantErr: "must not overlap",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseRelayConfig(t *testing.T) {
	validYAML := `
keys_dir: /var/lib/syncd-relay/keys
listen: 0.0.0.0:22067
ext_address: relay.example.com:22067
protocol: tcp4
token_file: /etc/syncd-relay/token
per_session_rate: 10MB/s
global_rate: 100MiB/s
network_timeout: 2m
ping_interval: 1m
message_timeout: 45s
`
	cfg, err := ParseRelay([]byte(validYAML))
	if err != nil {
		t.Fatalf("ParseRelay failed: %v", err)
	}
	if cfg.StrelaysrvBin != DefaultStrelaysrvBin {
		t.Fatalf("StrelaysrvBin got %q, want %q", cfg.StrelaysrvBin, DefaultStrelaysrvBin)
	}

	// Invalid protocol rejected
	_, err = ParseRelay([]byte("keys_dir: /var/lib/relay\nprotocol: udp\n"))
	if err == nil || !strings.Contains(err.Error(), "protocol") {
		t.Fatalf("expected protocol error, got %v", err)
	}

	// Rate exceeding strelaysrv int/2 limit rejected
	_, err = ParseRelay([]byte("keys_dir: /var/lib/relay\nglobal_rate: 2GB/s\n"))
	if err == nil || !strings.Contains(err.Error(), "exceeds strelaysrv maximum") {
		t.Fatalf("expected global_rate overflow error, got %v", err)
	}
}

func TestParseYAMLAnchorsAndAliases(t *testing.T) {
	peerID := testDeviceID("alias-peer")
	yamlText := `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  nas:
    id: ` + peerID + `
folders:
  a:
    path: /srv/a
    rescan_interval: &rescan 15m
    peers:
      - &nas_ref nas
  b:
    path: /srv/b
    rescan_interval: *rescan
    peers:
      - *nas_ref
`
	cfg, err := Parse([]byte(yamlText))
	if err != nil {
		t.Fatalf("Parse YAML with anchors/aliases failed: %v", err)
	}
	if cfg.Folders["b"].RescanInterval.Std() != 15*time.Minute {
		t.Fatalf("aliased rescan_interval got %v, want 15m", cfg.Folders["b"].RescanInterval.Std())
	}
	if len(cfg.Folders["b"].Peers) != 1 || cfg.Folders["b"].Peers[0].Peer != "nas" {
		t.Fatalf("aliased peer ref got %+v", cfg.Folders["b"].Peers)
	}
}

func TestParseRatesAndDiskSize(t *testing.T) {
	rateTests := []struct {
		input   string
		wantBps int64
		wantKiB int
	}{
		{"0", 0, 0},
		{"0B/s", 0, 0},
		{"512B/s", 512, 1}, // small positive cap never rounds down to 0 (unlimited)
		{"10KiB/s", 10240, 10},
		{"10MB/s", 10_000_000, 9766},
		{"20MiB/s", 20 * 1024 * 1024, 20480},
		{"8Mbps", 1_000_000, 977},
	}

	for _, tc := range rateTests {
		bps, err := ParseByteRate(tc.input)
		if err != nil {
			t.Fatalf("ParseByteRate(%q) failed: %v", tc.input, err)
		}
		if bps != tc.wantBps {
			t.Fatalf("ParseByteRate(%q) got %d, want %d", tc.input, bps, tc.wantBps)
		}
		kib, err := ParseRateKiBps(tc.input)
		if err != nil {
			t.Fatalf("ParseRateKiBps(%q) failed: %v", tc.input, err)
		}
		if kib != tc.wantKiB {
			t.Fatalf("ParseRateKiBps(%q) got %d, want %d", tc.input, kib, tc.wantKiB)
		}
	}

	for _, bad := range []string{"", "10", "-5MB/s", "10XB/s", "abcMB/s"} {
		if _, err := ParseByteRate(bad); err == nil {
			t.Fatalf("ParseByteRate(%q) unexpectedly succeeded", bad)
		}
	}

	sz, err := ParseDiskSize("1.5%")
	if err != nil || sz.Value != 1.5 || sz.Unit != "%" {
		t.Fatalf("ParseDiskSize(1.5%%) got (%+v, %v)", sz, err)
	}
	szKB, err := ParseDiskSize("500kB")
	if err != nil || szKB.Value != 500 || szKB.Unit != "kB" {
		t.Fatalf("ParseDiskSize(500kB) got (%+v, %v)", szKB, err)
	}
	if _, err := ParseDiskSize("150%"); err == nil {
		t.Fatal("expected error for >100% disk size")
	}
}

func TestReadSecretFileAndLoadSecrets(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "relay.token")
	passFile := filepath.Join(dir, "e2e.pass")
	emptyFile := filepath.Join(dir, "empty.txt")
	multiFile := filepath.Join(dir, "multi.txt")

	if err := os.WriteFile(tokenFile, []byte("secret-relay-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passFile, []byte("my-e2e-password\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multiFile, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadSecretFile(emptyFile); err == nil {
		t.Fatal("expected error for empty secret file")
	}
	if _, err := ReadSecretFile(multiFile); err == nil {
		t.Fatal("expected error for multi-line secret file")
	}
	if _, err := ReadSecretFile(dir); err == nil {
		t.Fatal("expected error for directory passed as secret file")
	}

	yamlText := `
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + testDeviceID("test-relay-2") + `
      token_file: ` + tokenFile + `
peers:
  vps:
    id: ` + testDeviceID("test-peer-vps2") + `
    relays: [primary]
    untrusted: true
folders:
  notes:
    path: /srv/notes
    peers:
      - peer: vps
        password_file: ` + passFile + `
`
	cfg, err := Parse([]byte(yamlText))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	secrets, err := cfg.LoadSecrets()
	if err != nil {
		t.Fatalf("LoadSecrets failed: %v", err)
	}
	if secrets.RelayTokens["primary"] != "secret-relay-token" {
		t.Fatalf("relay token got %q", secrets.RelayTokens["primary"])
	}
	if secrets.FolderPasswords["notes"]["vps"] != "my-e2e-password" {
		t.Fatalf("folder password got %q", secrets.FolderPasswords["notes"]["vps"])
	}
}

func TestAPIKeyPathAndRuntimeDirResolution(t *testing.T) {
	if got := APIKeyPath("/run/syncd/api.sock"); got != "/run/syncd/api.key" {
		t.Fatalf("APIKeyPath got %q, want /run/syncd/api.key", got)
	}
	if got := APIKeyPath("/run/syncd/ctl"); got != "/run/syncd/ctl.key" {
		t.Fatalf("APIKeyPath got %q, want /run/syncd/ctl.key", got)
	}
	if got := ResolveRuntimeDir("/custom/rt", "/run/systemd"); got != "/custom/rt" {
		t.Fatalf("ResolveRuntimeDir explicit got %q", got)
	}
	if got := ResolveRuntimeDir("", "/run/syncd/default"); got != "/run/syncd/default/runtime" {
		t.Fatalf("ResolveRuntimeDir env got %q", got)
	}
	if got := ResolveRuntimeDir("", "/run/syncd/default:/run/syncd-extra"); got != "/run/syncd/default/runtime" {
		t.Fatalf("ResolveRuntimeDir multi-dir env got %q", got)
	}
	if got := ResolveRuntimeDir("", ""); got != DefaultRuntimeDir {
		t.Fatalf("ResolveRuntimeDir default got %q", got)
	}
}
