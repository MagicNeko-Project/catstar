package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
kind: node
name: workstation
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /run/syncd/api.sock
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

	cfg, err := ParseNode([]byte(yamlText))
	if err != nil {
		t.Fatalf("ParseNode valid config failed: %v", err)
	}
	if cfg.Kind != KindNode {
		t.Fatalf("Kind got %q, want %q", cfg.Kind, KindNode)
	}
	if cfg.Binary != DefaultSyncthingBin {
		t.Fatalf("Binary got %q, want %q", cfg.Binary, DefaultSyncthingBin)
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
			name:    "empty_mapping_missing_kind",
			yaml:    "{}\n",
			wantErr: "kind is required",
		},
		{
			name:    "null_document",
			yaml:    "null\n",
			wantErr: "empty",
		},
		{
			name:    "sequence_root_rejected",
			yaml:    "- a\n- b\n",
			wantErr: "YAML mapping",
		},
		{
			name:    "missing_kind",
			yaml:    "identity: /var/lib/syncd/identity\ndata_dir: /var/lib/syncd/data\n",
			wantErr: "kind is required",
		},
		{
			name:    "null_kind",
			yaml:    "kind: null\n",
			wantErr: "kind is required",
		},
		{
			name:    "empty_string_kind",
			yaml:    "kind: \"\"\n",
			wantErr: "kind is required",
		},
		{
			name:    "non_string_kind",
			yaml:    "kind: 123\n",
			wantErr: "kind must be a string",
		},
		{
			name:    "unsupported_kind",
			yaml:    "kind: hub\n",
			wantErr: "unsupported kind",
		},
		{
			name:    "duplicate_kind_key",
			yaml:    "kind: node\nkind: relay\n",
			wantErr: "duplicate key \"kind\"",
		},
		{
			name: "unknown_top_level_field",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
mystery_key: true
`,
			wantErr: "mystery_key",
		},
		{
			name: "unknown_binary_field_rejected",
			yaml: `
kind: node
syncthing_bin: /usr/bin/syncthing
`,
			wantErr: "syncthing_bin",
		},
		{
			name: "relay_field_in_node_rejected",
			yaml: `
kind: node
listen: :22067
`,
			wantErr: "listen",
		},
		{
			name: "multi_document_yaml",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
---
kind: node
identity: /var/lib/syncd/identity2
`,
			wantErr: "single YAML document",
		},
		{
			name: "relative_identity_path",
			yaml: `
kind: node
identity: var/lib/syncd/identity
data_dir: /var/lib/syncd/data
`,
			wantErr: "absolute path",
		},
		{
			name: "forbidden_default_listen",
			yaml: `
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
kind: node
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
			name: "empty_ignore_pattern",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    ignore:
      - ""
`,
			wantErr: "must not be empty",
		},
		{
			name: "whitespace_ignore_pattern",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    ignore:
      - "   \t  "
`,
			wantErr: "must not be empty",
		},
		{
			name: "comment_ignore_pattern",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    ignore:
      - "// skip temp files"
`,
			wantErr: "Syncthing comment",
		},
		{
			name: "indented_comment_ignore_pattern",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    ignore:
      - "  // skip temp files"
`,
			wantErr: "Syncthing comment",
		},
		{
			name: "zero_send_bandwidth_limit",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  limits:
    send: "0"
`,
			wantErr: "omit for unlimited",
		},
		{
			name: "zero_recv_bandwidth_limit_with_unit",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  limits:
    recv: "0MB/s"
`,
			wantErr: "omit for unlimited",
		},
		{
			name: "duplicate_folder_paths",
			yaml: `
kind: node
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
kind: node
identity: /var/lib/syncd/same
data_dir: /var/lib/syncd/same/
`,
			wantErr: "distinct directories",
		},
		{
			name: "runtime_equals_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
runtime_dir: /var/lib/syncd/data
`,
			wantErr: "must not overlap data_dir",
		},
		{
			name: "control_socket_dot_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
control:
  socket: /run/syncd/.
`,
			wantErr: "not a directory",
		},
		{
			name: "folder_overlaps_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  bad:
    path: /var/lib/syncd/data
`,
			wantErr: "must not overlap",
		},
		{
			name: "relay_signed_port_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
transport:
  relays:
    primary:
      address: 10.0.0.1:+22067
      id: ` + testDeviceID("relay-signed-port") + `
`,
			wantErr: "port",
		},
		{
			name: "relay_bracketed_non_ip_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
transport:
  relays:
    primary:
      address: "[not-an-ip]:22067"
      id: ` + testDeviceID("relay-bracketed-host") + `
`,
			wantErr: "IPv6 literal",
		},
		{
			name: "relay_bracketed_ipv4_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
transport:
  relays:
    primary:
      address: "[10.0.0.1]:22067"
      id: ` + testDeviceID("relay-bracketed-ipv4") + `
`,
			wantErr: "IPv6 literal",
		},
		{
			name: "direct_signed_port_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
transport:
  listen:
    - "tcp://10.0.0.1:+22000"
`,
			wantErr: "invalid URL",
		},
		{
			name: "direct_bracketed_non_ip_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
transport:
  listen:
    - "tcp://[not-an-ip]:22000"
`,
			wantErr: "invalid URL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseNode([]byte(tc.yaml))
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
kind: relay
identity: /var/lib/syncd-relay/identity
listen: 0.0.0.0:22067
ext_address: relay.example.com:22067
protocol: tcp4
token_file: /etc/syncd/relay.token
limits:
  per_session: 10MB/s
  global: 100MiB/s
network_timeout: 2m
ping_interval: 1m
message_timeout: 45s
`
	cfg, err := ParseRelay([]byte(validYAML))
	if err != nil {
		t.Fatalf("ParseRelay failed: %v", err)
	}
	if cfg.Kind != KindRelay {
		t.Fatalf("Kind got %q, want %q", cfg.Kind, KindRelay)
	}
	if cfg.Binary != DefaultStrelaysrvBin {
		t.Fatalf("Binary got %q, want %q", cfg.Binary, DefaultStrelaysrvBin)
	}

	// Invalid protocol rejected
	_, err = ParseRelay([]byte("kind: relay\nidentity: /var/lib/relay\nprotocol: udp\n"))
	if err == nil || !strings.Contains(err.Error(), "protocol") {
		t.Fatalf("expected protocol error, got %v", err)
	}

	// Unknown and node-only fields rejected on kind: relay
	for _, badYAML := range []string{
		"kind: relay\nkeys_dir: /var/lib/relay\n",
		"kind: relay\nstrelaysrv_bin: /usr/bin/strelaysrv\n",
		"kind: relay\nper_session_rate: 10MB/s\n",
		"kind: relay\nglobal_rate: 50MB/s\n",
		"kind: relay\nfolders: {}\n",
		"kind: relay\npeers: {}\n",
		"kind: relay\ndata_dir: /var/lib/syncd/data\n",
	} {
		if _, err := ParseRelay([]byte(badYAML)); err == nil {
			t.Fatalf("expected ParseRelay to reject %q", badYAML)
		}
	}

	// Invalid relay host:port cases (signed port, bracketed non-IPv6 host).
	for _, badYAML := range []string{
		"kind: relay\nidentity: /var/lib/relay\nlisten: \"10.0.0.1:+22067\"\n",
		"kind: relay\nidentity: /var/lib/relay\nlisten: \"[not-an-ip]:22067\"\n",
		"kind: relay\nidentity: /var/lib/relay\nlisten: \"[10.0.0.1]:22067\"\n",
		"kind: relay\nidentity: /var/lib/relay\next_address: \"[not-an-ip]:22067\"\n",
	} {
		if _, err := ParseRelay([]byte(badYAML)); err == nil {
			t.Fatalf("expected ParseRelay to reject %q", badYAML)
		}
	}

	// Valid IPv6 bracketed relay listen address passes.
	if _, err := ParseRelay([]byte("kind: relay\nidentity: /var/lib/relay\nlisten: \"[::]:22067\"\n")); err != nil {
		t.Fatalf("expected valid IPv6 listen address to pass, got %v", err)
	}

	// Rate exceeding strelaysrv int/2 limit rejected
	_, err = ParseRelay([]byte("kind: relay\nidentity: /var/lib/relay\nlimits:\n  global: 2GB/s\n"))
	if err == nil || !strings.Contains(err.Error(), "exceeds strelaysrv maximum") {
		t.Fatalf("expected limits.global overflow error, got %v", err)
	}

	// Explicit zero relay bandwidth limits rejected.
	for _, badYAML := range []string{
		"kind: relay\nidentity: /var/lib/relay\nlimits:\n  per_session: \"0\"\n",
		"kind: relay\nidentity: /var/lib/relay\nlimits:\n  global: 0B/s\n",
	} {
		if _, err := ParseRelay([]byte(badYAML)); err == nil || !strings.Contains(err.Error(), "omit for unlimited") {
			t.Fatalf("expected omit-for-unlimited error for %q, got %v", badYAML, err)
		}
	}
}

func TestPolymorphicParseAndKindMismatch(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	t.Setenv("STATE_DIRECTORY", stateRoot)

	// Minimal all-defaults documents parse cleanly for both kinds.
	nodeDoc, err := Parse([]byte("kind: node\n"))
	if err != nil {
		t.Fatalf("Parse minimal node failed: %v", err)
	}
	if nodeDoc.Kind != KindNode || nodeDoc.Node == nil || nodeDoc.Relay != nil {
		t.Fatalf("unexpected minimal node document: %+v", nodeDoc)
	}
	if nodeDoc.IdentityDir() != filepath.Join(stateRoot, "identity") {
		t.Fatalf("nodeDoc.IdentityDir() = %q", nodeDoc.IdentityDir())
	}

	relayDoc, err := Parse([]byte("kind: relay\n"))
	if err != nil {
		t.Fatalf("Parse minimal relay failed: %v", err)
	}
	if relayDoc.Kind != KindRelay || relayDoc.Relay == nil || relayDoc.Node != nil {
		t.Fatalf("unexpected minimal relay document: %+v", relayDoc)
	}
	if relayDoc.IdentityDir() != filepath.Join(stateRoot, "identity") {
		t.Fatalf("relayDoc.IdentityDir() = %q", relayDoc.IdentityDir())
	}

	// Kind mismatch fails fast even if the mismatched document contains unknown fields.
	_, err = ParseNode([]byte("kind: relay\nbogus_field: true\n"))
	if mismatch, ok := errors.AsType[*KindMismatchError](err); !ok || mismatch.Got != KindRelay || mismatch.Expected != KindNode {
		t.Fatalf("ParseNode on relay YAML expected KindMismatchError, got %v", err)
	}

	_, err = ParseRelay([]byte("kind: node\nbogus_field: true\n"))
	if mismatch, ok := errors.AsType[*KindMismatchError](err); !ok || mismatch.Got != KindNode || mismatch.Expected != KindRelay {
		t.Fatalf("ParseRelay on node YAML expected KindMismatchError, got %v", err)
	}

	// LoadExpected attaches file path to KindMismatchError.
	cfgPath := filepath.Join(t.TempDir(), "relay.yaml")
	if err := os.WriteFile(cfgPath, []byte("kind: relay\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadNode(cfgPath)
	if mismatch, ok := errors.AsType[*KindMismatchError](err); !ok || mismatch.Path != cfgPath {
		t.Fatalf("LoadNode on relay file expected KindMismatchError with Path=%q, got %v", cfgPath, err)
	}

	// Whitespace around kind value, aliased kind value, and YAML merge keys decode cleanly.
	if _, err := Parse([]byte("kind: \"  node  \"\n")); err != nil {
		t.Fatalf("whitespace-padded kind failed: %v", err)
	}
	if doc, err := Parse([]byte("kind: &k relay\n")); err != nil || doc.Kind != KindRelay {
		t.Fatalf("anchored kind failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("name: &k node\nkind: *k\n")); err != nil || doc.Kind != KindNode || doc.Node.Name != "node" {
		t.Fatalf("aliased kind failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("<<: { kind: node }\nname: merged\n")); err != nil || doc.Kind != KindNode || doc.Node.Name != "merged" {
		t.Fatalf("merge-key kind failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("<<:\n  - { kind: node }\n  - { kind: relay }\n")); err != nil || doc.Kind != KindNode {
		t.Fatalf("sequence merge-key kind failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("<<: { <<: { kind: relay } }\n")); err != nil || doc.Kind != KindRelay {
		t.Fatalf("nested merge-key kind failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("<<:\n  - &m { name: dag }\n  - *m\n  - { kind: node }\n")); err != nil || doc.Kind != KindNode || doc.Node.Name != "dag" {
		t.Fatalf("DAG merge-key reuse failed: (%+v, %v)", doc, err)
	}
	if doc, err := Parse([]byte("kind: relay\n<<: { kind: node }\n")); err != nil || doc.Kind != KindRelay {
		t.Fatalf("explicit kind overriding merged kind failed: (%+v, %v)", doc, err)
	}
	if _, err := Parse([]byte("\"<<\": { kind: node }\n")); err == nil || !strings.Contains(err.Error(), "kind is required") {
		t.Fatalf("quoted \"<<\" should not be treated as merge key, got %v", err)
	}
	if _, err := Parse([]byte("&a\n<<: *a\n")); err == nil {
		t.Fatal("cyclic merge key unexpectedly succeeded")
	}

	// Malformed or non-merge YAML constructs must not produce bogus KindMismatchError.
	for _, tc := range []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "merge_tag_on_non_merge_key",
			yaml:    "!!merge foo: { kind: relay }\n",
			wantErr: "kind is required",
		},
		{
			name:    "duplicate_merge_keys",
			yaml:    "<<: { kind: relay }\n<<: { kind: node }\n",
			wantErr: "duplicate merge key",
		},
		{
			name:    "alias_to_sequence_merge_target",
			yaml:    "x: &s [ { kind: relay } ]\n<<: *s\n",
			wantErr: "map merge requires map or sequence of maps",
		},
		{
			name:    "sequence_merge_with_non_mapping_element",
			yaml:    "<<: [123, { kind: relay }]\n",
			wantErr: "map merge requires map or sequence of maps",
		},
		{
			name:    "cyclic_merge_in_sequence",
			yaml:    "&a\n<<:\n  - *a\n  - { kind: relay }\n",
			wantErr: "cyclic merge key",
		},
	} {
		_, err := ParseNode([]byte(tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.wantErr, err)
		}
		if _, ok := errors.AsType[*KindMismatchError](err); ok {
			t.Fatalf("%s: must not return KindMismatchError, got %v", tc.name, err)
		}
	}

	// Validated directory paths are normalized cleanly at the parse boundary.
	cleanNodeDoc, err := Parse([]byte(`
kind: node
identity: /var/lib/syncd/identity/
data_dir: /var/lib/syncd/data/
runtime_dir: /run/syncd/runtime/
folders:
  notes:
    path: /srv/notes/
    versioning:
      type: simple
      path: /srv/versions/notes/
`))
	if err != nil {
		t.Fatalf("Parse node with trailing slashes failed: %v", err)
	}
	if cleanNodeDoc.IdentityDir() != "/var/lib/syncd/identity" ||
		cleanNodeDoc.Node.DataDir != "/var/lib/syncd/data" ||
		cleanNodeDoc.Node.RuntimeDir != "/run/syncd/runtime" ||
		cleanNodeDoc.Node.Folders["notes"].Path != "/srv/notes" ||
		cleanNodeDoc.Node.Folders["notes"].Versioning.Path != "/srv/versions/notes" {
		t.Fatalf("node directory paths were not cleaned: %+v", cleanNodeDoc.Node)
	}
	cleanRelayDoc, err := Parse([]byte("kind: relay\nidentity: /var/lib/syncd-relay/identity///\n"))
	if err != nil {
		t.Fatalf("Parse relay with trailing slashes failed: %v", err)
	}
	if cleanRelayDoc.IdentityDir() != "/var/lib/syncd-relay/identity" {
		t.Fatalf("relay IdentityDir() = %q, want /var/lib/syncd-relay/identity", cleanRelayDoc.IdentityDir())
	}

	// ParseExpected rejects invalid expected kind values rather than producing a bogus KindMismatchError.
	if _, err := ParseExpected([]byte("kind: node\n"), Kind("bogus")); err == nil || !strings.Contains(err.Error(), "unsupported kind") {
		t.Fatalf("ParseExpected with bogus expected kind got %v", err)
	} else {
		if _, ok := errors.AsType[*KindMismatchError](err); ok {
			t.Fatalf("ParseExpected with bogus expected kind must not return KindMismatchError: %v", err)
		}
	}

	// Direct Validate() on zero structs rejects missing kind and negative relay timeouts.
	if err := (NodeConfig{}).Validate(); err == nil || !strings.Contains(err.Error(), "kind is required") {
		t.Fatalf("NodeConfig{}.Validate() expected kind error, got %v", err)
	}
	if err := (RelayConfig{}).Validate(); err == nil || !strings.Contains(err.Error(), "kind is required") {
		t.Fatalf("RelayConfig{}.Validate() expected kind error, got %v", err)
	}
	negDur := Duration(-5 * time.Second)
	negRelay := RelayConfig{
		Kind:           KindRelay,
		Identity:       "/var/lib/syncd-relay/identity",
		Listen:         ":22067",
		Protocol:       "tcp",
		NetworkTimeout: &negDur,
	}
	if err := negRelay.Validate(); err == nil || !strings.Contains(err.Error(), "network_timeout") {
		t.Fatalf("RelayConfig.Validate() expected negative network_timeout error, got %v", err)
	}
}

func TestExampleConfigsParseCleanly(t *testing.T) {
	nodeDoc, err := Load(filepath.Join("..", "..", "node.example.yaml"))
	if err != nil {
		t.Fatalf("Load node.example.yaml failed: %v", err)
	}
	if nodeDoc.Kind != KindNode || nodeDoc.Node == nil {
		t.Fatalf("node.example.yaml parsed as unexpected kind: %+v", nodeDoc)
	}

	relayDoc, err := Load(filepath.Join("..", "..", "relay.example.yaml"))
	if err != nil {
		t.Fatalf("Load relay.example.yaml failed: %v", err)
	}
	if relayDoc.Kind != KindRelay || relayDoc.Relay == nil {
		t.Fatalf("relay.example.yaml parsed as unexpected kind: %+v", relayDoc)
	}
}

func TestParseYAMLAnchorsAndAliases(t *testing.T) {
	peerID := testDeviceID("alias-peer")
	yamlText := `
kind: node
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
	cfg, err := ParseNode([]byte(yamlText))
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

	for _, bad := range []string{"", "0", "0.0", "0B/s", "0MB/s", "10", "-5MB/s", "10XB/s", "abcMB/s"} {
		if _, err := ParseByteRate(bad); err == nil {
			t.Fatalf("ParseByteRate(%q) unexpectedly succeeded", bad)
		}
		if _, err := ParseRateKiBps(bad); err == nil {
			t.Fatalf("ParseRateKiBps(%q) unexpectedly succeeded", bad)
		}
	}

	sz, err := ParseDiskSize("1.5%")
	if err != nil || sz.Value != 1.5 || sz.Unit != "%" {
		t.Fatalf("ParseDiskSize(1.5%%) got (%+v, %v)", sz, err)
	}
	diskCases := []struct {
		in       string
		wantVal  float64
		wantUnit string
	}{
		{"0", 0, "%"},
		{"0.0", 0, "%"},
		{"500kB", 500, "kB"},
		{"500KB", 500, "kB"},
		{"500K", 500, "kB"},
		{"10M", 10, "MB"},
		{"2G", 2, "GB"},
		{"1T", 1, "TB"},
	}
	for _, tc := range diskCases {
		got, err := ParseDiskSize(tc.in)
		if err != nil || got.Value != tc.wantVal || got.Unit != tc.wantUnit {
			t.Fatalf("ParseDiskSize(%q) got (%+v, %v), want (%v %q)", tc.in, got, err, tc.wantVal, tc.wantUnit)
		}
	}
	if _, err := ParseDiskSize("100"); err == nil {
		t.Fatal("expected error for non-zero unitless disk size")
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
kind: node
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
	cfg, err := ParseNode([]byte(yamlText))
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

	cases := []struct {
		name     string
		cfgDir   string
		systemd  string
		xdg      string
		cacheDir string
		goos     string
		isRoot   bool
		want     string
	}{
		{
			name:    "explicit_wins_over_all",
			cfgDir:  "/custom/rt",
			systemd: "/run/systemd",
			xdg:     "/run/user/1000",
			goos:    "linux",
			want:    "/custom/rt",
		},
		{
			name:    "systemd_single",
			systemd: "/run/syncd/default",
			xdg:     "/run/user/1000",
			goos:    "linux",
			want:    "/run/syncd/default/runtime",
		},
		{
			name:    "systemd_colon_separated",
			systemd: "/run/syncd/default:/run/syncd-extra",
			goos:    "linux",
			want:    "/run/syncd/default/runtime",
		},
		{
			name:     "xdg_runtime_dir_on_linux_user",
			xdg:      "/run/user/1000",
			cacheDir: "/home/user/.cache",
			goos:     "linux",
			want:     "/run/user/1000/syncd/runtime",
		},
		{
			name:     "relative_xdg_ignored_falls_back_to_cache",
			xdg:      "relative/xdg",
			cacheDir: "/home/user/.cache",
			goos:     "linux",
			want:     "/home/user/.cache/syncd/runtime",
		},
		{
			name:     "linux_root_prefers_run_tmpfs_over_pam_xdg_and_root_cache",
			xdg:      "/run/user/0",
			cacheDir: "/root/.cache",
			goos:     "linux",
			isRoot:   true,
			want:     DefaultRuntimeDir,
		},
		{
			name:    "relative_systemd_runtime_dir_ignored",
			systemd: "relative/runtime",
			xdg:     "/run/user/1000",
			goos:    "linux",
			want:    "/run/user/1000/syncd/runtime",
		},
		{
			name:     "macos_user_uses_cache_dir",
			cacheDir: "/Users/alice/Library/Caches",
			goos:     "darwin",
			want:     "/Users/alice/Library/Caches/syncd/runtime",
		},
		{
			name:     "macos_root_uses_cache_dir_since_run_absent",
			cacheDir: "/var/root/Library/Caches",
			goos:     "darwin",
			isRoot:   true,
			want:     "/var/root/Library/Caches/syncd/runtime",
		},
		{
			name: "final_default_fallback",
			goos: "linux",
			want: DefaultRuntimeDir,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRuntimeDir(tc.cfgDir, tc.systemd, tc.xdg, tc.cacheDir, tc.goos, tc.isRoot)
			if got != tc.want {
				t.Fatalf("resolveRuntimeDir() = %q, want %q", got, tc.want)
			}
		})
	}

	// Verify live ResolveRuntimeDir honors XDG_RUNTIME_DIR for non-root when explicit/systemd are empty.
	if os.Geteuid() != 0 {
		t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
		if got := ResolveRuntimeDir("", ""); got != "/run/user/4242/syncd/runtime" {
			t.Fatalf("ResolveRuntimeDir with XDG_RUNTIME_DIR got %q", got)
		}
	}
}

func TestHomePathExpansionAndValidation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home-user")
	t.Setenv("HOME", home)

	peerID := testDeviceID("tilde-peer")
	relayID := testDeviceID("tilde-relay")
	yamlText := `
kind: node
identity: ~/.local/share/syncd/identity
data_dir: ~/.local/share/syncd/data
runtime_dir: ~/.cache/syncd/runtime
control:
  socket: /tmp/syncd-test.sock
binary: ~/bin/syncthing
transport:
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + relayID + `
      token_file: ~/.config/syncd/relay.token
peers:
  vps:
    id: ` + peerID + `
    relays: [primary]
    untrusted: true
folders:
  notes:
    path: ~/notes
    peers:
      - peer: vps
        password_file: ~/.config/syncd/notes.pass
`
	cfg, err := ParseNode([]byte(yamlText))
	if err != nil {
		t.Fatalf("ParseNode with tilde paths failed: %v", err)
	}
	if cfg.Identity != filepath.Join(home, ".local/share/syncd/identity") {
		t.Fatalf("Identity = %q", cfg.Identity)
	}
	if cfg.DataDir != filepath.Join(home, ".local/share/syncd/data") {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.RuntimeDir != filepath.Join(home, ".cache/syncd/runtime") {
		t.Fatalf("RuntimeDir = %q", cfg.RuntimeDir)
	}
	if cfg.Binary != filepath.Join(home, "bin/syncthing") {
		t.Fatalf("Binary = %q", cfg.Binary)
	}
	if cfg.Transport.Relays["primary"].TokenFile != filepath.Join(home, ".config/syncd/relay.token") {
		t.Fatalf("relay token_file = %q", cfg.Transport.Relays["primary"].TokenFile)
	}
	if cfg.Folders["notes"].Path != filepath.Join(home, "notes") {
		t.Fatalf("folder path = %q", cfg.Folders["notes"].Path)
	}
	if cfg.Folders["notes"].Peers[0].PasswordFile != filepath.Join(home, ".config/syncd/notes.pass") {
		t.Fatalf("folder password_file = %q", cfg.Folders["notes"].Peers[0].PasswordFile)
	}

	relayCfg, err := ParseRelay([]byte("kind: relay\nidentity: ~/relay-identity\ntoken_file: ~/relay.token\nbinary: ~/bin/strelaysrv\n"))
	if err != nil {
		t.Fatalf("ParseRelay with tilde paths failed: %v", err)
	}
	if relayCfg.Identity != filepath.Join(home, "relay-identity") || relayCfg.TokenFile != filepath.Join(home, "relay.token") || relayCfg.Binary != filepath.Join(home, "bin/strelaysrv") {
		t.Fatalf("unexpected relay expanded paths: %+v", relayCfg)
	}

	// Named-user tilde prefixes (with or without slash) are explicitly rejected.
	for _, bad := range []string{"~other/id", "~other"} {
		if _, err := ParseNode([]byte("kind: node\nidentity: " + bad + "\ndata_dir: /var/lib/syncd/data\n")); err == nil || !strings.Contains(err.Error(), "another user") {
			t.Fatalf("expected named-user tilde rejection for %q, got %v", bad, err)
		}
	}

	// Bare "~" expands cleanly to home directory.
	if got, err := ExpandHomePath("~"); err != nil || got != filepath.Clean(home) {
		t.Fatalf("ExpandHomePath(~) = (%q, %v), want %q", got, err, home)
	}

	// HOME=/ must not produce leading "//".
	t.Setenv("HOME", "/")
	if got, err := ExpandHomePath("~/notes"); err != nil || got != "/notes" {
		t.Fatalf("ExpandHomePath(~/notes) with HOME=/ = (%q, %v), want /notes", got, err)
	}

	// Whitespace-only HOME produces a clean error without %!w(<nil>).
	t.Setenv("HOME", "   ")
	if _, err := ExpandHomePath("~/notes"); err == nil || strings.Contains(err.Error(), "%!w") {
		t.Fatalf("unexpected whitespace HOME error: %v", err)
	}

	t.Setenv("HOME", home)

	// Trailing slash on expanded control.socket is still rejected as directory.
	if _, err := ParseNode([]byte("kind: node\nidentity: ~/id\ndata_dir: ~/data\ncontrol:\n  socket: ~/run/\n")); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected control.socket directory rejection, got %v", err)
	}

	// Tilde path colliding with explicit absolute path is caught by collision validation.
	collisionYAML := "kind: node\nidentity: ~/same\ndata_dir: " + filepath.Join(home, "same") + "\n"
	if _, err := ParseNode([]byte(collisionYAML)); err == nil || !strings.Contains(err.Error(), "distinct directories") {
		t.Fatalf("expected identity/data_dir collision error, got %v", err)
	}

	// Exact platform sun_path boundary checks.
	if got := maxUnixSocketPathLen("linux"); got != 107 {
		t.Fatalf("maxUnixSocketPathLen(linux) = %d, want 107", got)
	}
	if got := maxUnixSocketPathLen("darwin"); got != 103 {
		t.Fatalf("maxUnixSocketPathLen(darwin) = %d, want 103", got)
	}
	if maxLen := maxUnixSocketPathLen(runtime.GOOS); maxLen > 0 {
		exactSock := "/" + strings.Repeat("a", maxLen-1)
		overSock := "/" + strings.Repeat("a", maxLen)
		if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  socket: " + exactSock + "\n")); err != nil {
			t.Fatalf("expected socket at boundary (len=%d) to pass, got %v", len(exactSock), err)
		}
		if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  socket: " + overSock + "\n")); err == nil || !strings.Contains(err.Error(), "Unix socket path limit") {
			t.Fatalf("expected Unix socket path limit error for len=%d, got %v", len(overSock), err)
		}
	}

	// Unset HOME does not break configs that use explicit absolute paths, but rejects ~ paths.
	t.Setenv("HOME", "")
	if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\n")); err != nil {
		t.Fatalf("absolute-path config should not require HOME: %v", err)
	}
	if _, err := ParseNode([]byte("kind: node\nidentity: ~/id\ndata_dir: /var/lib/syncd/data\n")); err == nil || !strings.Contains(err.Error(), "cannot determine home directory") {
		t.Fatalf("expected missing HOME error for tilde path, got %v", err)
	}
}

func TestDefaultStateDirsResolution(t *testing.T) {
	nodeCases := []struct {
		name      string
		systemd   string
		xdgData   string
		userCfg   string
		home      string
		goos      string
		isRoot    bool
		want      string
		wantError bool
	}{
		{
			name:    "systemd_state_directory_single",
			systemd: "/var/lib/syncd/work",
			home:    "/home/alice",
			goos:    "linux",
			want:    "/var/lib/syncd/work",
		},
		{
			name:    "systemd_state_directory_colon_separated",
			systemd: "relative:/var/lib/syncd/work:/var/lib/syncd/extra",
			goos:    "linux",
			want:    "/var/lib/syncd/work",
		},
		{
			name:   "linux_root_uses_var_lib",
			home:   "/root",
			goos:   "linux",
			isRoot: true,
			want:   "/var/lib/syncd",
		},
		{
			name:    "macos_user_uses_application_support",
			userCfg: "/Users/alice/Library/Application Support",
			home:    "/Users/alice",
			goos:    "darwin",
			want:    "/Users/alice/Library/Application Support/syncd",
		},
		{
			name:    "macos_root_uses_user_config_dir",
			userCfg: "/var/root/Library/Application Support",
			home:    "/var/root",
			goos:    "darwin",
			isRoot:  true,
			want:    "/var/root/Library/Application Support/syncd",
		},
		{
			name:    "linux_user_prefers_xdg_data_home",
			xdgData: "/home/alice/.xdg-data",
			home:    "/home/alice",
			goos:    "linux",
			want:    "/home/alice/.xdg-data/syncd",
		},
		{
			name:    "linux_user_ignores_relative_xdg_falls_back_to_home",
			xdgData: "relative/data",
			home:    "/home/alice",
			goos:    "linux",
			want:    "/home/alice/.local/share/syncd",
		},
		{
			name:      "non_root_missing_all_returns_error",
			goos:      "linux",
			wantError: true,
		},
	}

	for _, tc := range nodeCases {
		t.Run("node_"+tc.name, func(t *testing.T) {
			got, err := resolveNodeStateDir(tc.systemd, tc.xdgData, tc.userCfg, tc.home, tc.goos, tc.isRoot)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveNodeStateDir() = %q, want %q", got, tc.want)
			}
		})
	}

	relayCases := []struct {
		name    string
		systemd string
		xdgData string
		userCfg string
		home    string
		goos    string
		isRoot  bool
		want    string
	}{
		{
			name:    "systemd_relay_state_dir",
			systemd: "/var/lib/syncd-relay/primary",
			goos:    "linux",
			want:    "/var/lib/syncd-relay/primary/identity",
		},
		{
			name:   "linux_root_relay_identity",
			goos:   "linux",
			isRoot: true,
			want:   "/var/lib/syncd-relay/identity",
		},
		{
			name: "linux_user_relay_identity_disjoint",
			home: "/home/alice",
			goos: "linux",
			want: "/home/alice/.local/share/syncd/relay-identity",
		},
		{
			name:    "macos_user_relay_identity",
			userCfg: "/Users/alice/Library/Application Support",
			home:    "/Users/alice",
			goos:    "darwin",
			want:    "/Users/alice/Library/Application Support/syncd/relay-identity",
		},
	}

	for _, tc := range relayCases {
		t.Run("relay_"+tc.name, func(t *testing.T) {
			got, err := resolveRelayIdentityDir(tc.systemd, tc.xdgData, tc.userCfg, tc.home, tc.goos, tc.isRoot)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveRelayIdentityDir() = %q, want %q", got, tc.want)
			}
		})
	}

	// Minimal YAML omitting identity/data_dir populates defaults cleanly.
	stateRoot := filepath.Join(t.TempDir(), "state")
	t.Setenv("STATE_DIRECTORY", stateRoot)

	cfg, err := ParseNode([]byte("kind: node\nname: laptop\n"))
	if err != nil {
		t.Fatalf("ParseNode minimal YAML with defaults failed: %v", err)
	}
	if cfg.Identity != filepath.Join(stateRoot, "identity") || cfg.DataDir != filepath.Join(stateRoot, "data") {
		t.Fatalf("unexpected default node dirs: identity=%q data_dir=%q", cfg.Identity, cfg.DataDir)
	}

	// Explicit identity colliding with defaulted data_dir is still caught.
	if _, err := ParseNode([]byte("kind: node\nidentity: " + filepath.Join(stateRoot, "data") + "\n")); err == nil || !strings.Contains(err.Error(), "distinct directories") {
		t.Fatalf("expected identity/default data_dir collision error, got %v", err)
	}

	relayCfg, err := ParseRelay([]byte("kind: relay\nlisten: :22067\n"))
	if err != nil {
		t.Fatalf("ParseRelay minimal YAML with defaults failed: %v", err)
	}
	if relayCfg.Identity != filepath.Join(stateRoot, "identity") {
		t.Fatalf("unexpected default relay identity: %q", relayCfg.Identity)
	}
}

func TestControlConfigResolution(t *testing.T) {
	cases := []struct {
		name      string
		xdg       string
		cacheDir  string
		goos      string
		isRoot    bool
		want      string
		wantError bool
	}{
		{
			name:     "linux_user_xdg_runtime_dir",
			xdg:      "/run/user/1000",
			cacheDir: "/home/alice/.cache",
			goos:     "linux",
			want:     "/run/user/1000/syncd/api.sock",
		},
		{
			name:     "relative_xdg_falls_back_to_cache",
			xdg:      "relative/xdg",
			cacheDir: "/home/alice/.cache",
			goos:     "linux",
			want:     "/home/alice/.cache/syncd/api.sock",
		},
		{
			name:     "linux_root_uses_run_even_with_pam_xdg_runtime_dir",
			xdg:      "/run/user/0",
			cacheDir: "/root/.cache",
			goos:     "linux",
			isRoot:   true,
			want:     "/run/syncd/api.sock",
		},
		{
			name:     "macos_user_uses_caches",
			cacheDir: "/Users/alice/Library/Caches",
			goos:     "darwin",
			want:     "/Users/alice/Library/Caches/syncd/api.sock",
		},
		{
			name:     "macos_root_uses_caches",
			cacheDir: "/var/root/Library/Caches",
			goos:     "darwin",
			isRoot:   true,
			want:     "/var/root/Library/Caches/syncd/api.sock",
		},
		{
			name:      "missing_all_returns_error",
			goos:      "linux",
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDefaultControlSocket(tc.xdg, tc.cacheDir, tc.goos, tc.isRoot)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveDefaultControlSocket() = %q, want %q", got, tc.want)
			}
		})
	}

	// Omitted, null, and enabled: false all disable the control socket without requiring HOME.
	t.Setenv("HOME", "")
	for _, disabledYAML := range []string{
		"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\n",
		"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol: null\n",
		"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  enabled: false\n",
	} {
		cfg, err := ParseNode([]byte(disabledYAML))
		if err != nil {
			t.Fatalf("disabled control YAML failed: %v\n%s", err, disabledYAML)
		}
		if cfg.ControlSocketPath() != "" {
			t.Fatalf("expected empty ControlSocketPath for disabled control, got %q", cfg.ControlSocketPath())
		}
	}

	// Enabled with socket omitted/null resolves OS default, ignores RUNTIME_DIRECTORY, and validates sun_path limit.
	if os.Geteuid() != 0 {
		t.Setenv("RUNTIME_DIRECTORY", "/run/syncd/ignored-instance")
		t.Setenv("XDG_RUNTIME_DIR", "/run/user/5000")
		for _, enabledDefaultYAML := range []string{
			"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol: {}\n",
			"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  enabled: true\n",
			"kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  socket: null\n",
		} {
			cfg, err := ParseNode([]byte(enabledDefaultYAML))
			if err != nil {
				t.Fatalf("ParseNode default control socket failed: %v\n%s", err, enabledDefaultYAML)
			}
			if cfg.ControlSocketPath() != "/run/user/5000/syncd/api.sock" {
				t.Fatalf("ControlSocketPath = %q, want /run/user/5000/syncd/api.sock", cfg.ControlSocketPath())
			}
		}

		if maxUnixSocketPathLen(runtime.GOOS) > 0 {
			t.Setenv("XDG_RUNTIME_DIR", "/"+strings.Repeat("x", 110))
			if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  enabled: true\n")); err == nil || !strings.Contains(err.Error(), "Unix socket path limit") {
				t.Fatalf("expected Unix socket path limit error for overlong default socket, got %v", err)
			}
		}
	}

	// Contradictory enabled: false + socket, magic strings, and relative paths are rejected.
	if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  enabled: false\n  socket: /run/syncd/api.sock\n")); err == nil || !strings.Contains(err.Error(), "must not be set when control.enabled is false") {
		t.Fatalf("expected contradictory control.enabled=false + socket error, got %v", err)
	}
	for _, bad := range []string{"auto", "none", "relative.sock"} {
		if _, err := ParseNode([]byte("kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\ncontrol:\n  socket: " + bad + "\n")); err == nil {
			t.Fatalf("expected error for control.socket: %s", bad)
		}
	}
}

func TestFolderVersioningValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	validYAML := `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  trash:
    path: /srv/trash
    mode: sync
    versioning:
      type: trashcan
      cleanout_days: 30
  simple:
    path: /srv/simple
    mode: receive
    versioning:
      type: simple
      keep: 5
      cleanout_days: 0
      cleanup_interval: 30m
      path: ~/versions/simple
  staggered:
    path: /srv/staggered
    mode: sync
    versioning:
      type: staggered
      max_age_days: 0
      cleanup_interval: 0
`
	cfg, err := ParseNode([]byte(validYAML))
	if err != nil {
		t.Fatalf("ParseNode valid versioning configs failed: %v", err)
	}
	if cfg.Folders["simple"].Versioning.Path != filepath.Join(home, "versions/simple") {
		t.Fatalf("versioning.path did not expand tilde: %q", cfg.Folders["simple"].Versioning.Path)
	}

	invalidCases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "receive_encrypted_disallows_versioning",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  vault:
    path: /srv/vault
    mode: receive_encrypted
    versioning:
      type: trashcan
`,
			wantErr: "receive_encrypted",
		},
		{
			name: "send_disallows_versioning",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  outbox:
    path: /srv/outbox
    mode: send
    versioning:
      type: simple
`,
			wantErr: "send",
		},
		{
			name: "unsupported_versioning_type",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: external
`,
			wantErr: "must be one of trashcan, simple, staggered",
		},
		{
			name: "keep_rejected_for_trashcan",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: trashcan
      keep: 5
`,
			wantErr: "keep is only valid",
		},
		{
			name: "cleanout_days_rejected_for_staggered",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: staggered
      cleanout_days: 7
`,
			wantErr: "cleanout_days is only valid",
		},
		{
			name: "max_age_days_rejected_for_simple",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      max_age_days: 30
`,
			wantErr: "max_age_days is only valid",
		},
		{
			name: "simple_keep_zero_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      keep: 0
`,
			wantErr: "keep must be >= 1",
		},
		{
			name: "negative_cleanout_days_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: trashcan
      cleanout_days: -1
`,
			wantErr: "cleanout_days must be >= 0",
		},
		{
			name: "negative_max_age_days_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: staggered
      max_age_days: -5
`,
			wantErr: "max_age_days must be >= 0",
		},
		{
			name: "subsecond_cleanup_interval_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: trashcan
      cleanup_interval: 500ms
`,
			wantErr: "whole number of seconds",
		},
		{
			name: "cleanup_interval_over_365d_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: trashcan
      cleanup_interval: 10000h
`,
			wantErr: "exceeds 365d maximum",
		},
		{
			name: "relative_versioning_path_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: .versions
`,
			wantErr: "absolute path",
		},
		{
			name: "versioning_path_equals_folder_root_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/a/
`,
			wantErr: "must not equal or contain folder path",
		},
		{
			name: "versioning_path_equals_other_folder_path_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/b
  b:
    path: /srv/b
`,
			wantErr: "must not overlap folders.b.path",
		},
		{
			name: "duplicate_versioning_paths_across_folders_rejected",
			yaml: `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/shared-versions
  b:
    path: /srv/b
    versioning:
      type: trashcan
      path: /srv/shared-versions/
`,
			wantErr: "duplicates folders.a.versioning.path",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseNode([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	// password_file: null in structured folder peer entries decodes cleanly as unset.
	peerID := testDeviceID("null-pass-peer")
	nullPassYAML := `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
peers:
  nas:
    id: ` + peerID + `
folders:
  notes:
    path: /srv/notes
    peers:
      - peer: nas
        password_file: null
`
	if cfg, err := ParseNode([]byte(nullPassYAML)); err != nil || cfg.Folders["notes"].Peers[0].PasswordFile != "" {
		t.Fatalf("expected password_file: null to parse as empty, got (%+v, %v)", cfg.Folders["notes"].Peers, err)
	}

	// receive_encrypted rejects contradictory preserve options and ignore patterns.
	for _, tc := range []struct {
		name    string
		snippet string
		wantErr string
	}{
		{"preserve_perms", "preserve:\n      permissions: true", "preserve"},
		{"preserve_owner", "preserve:\n      ownership: true", "preserve"},
		{"preserve_xattrs", "preserve:\n      xattrs: true", "preserve"},
		{"ignore_patterns", "ignore:\n      - '*.tmp'", "ignore"},
	} {
		t.Run("receive_encrypted_"+tc.name, func(t *testing.T) {
			y := "kind: node\nidentity: /var/lib/syncd/id\ndata_dir: /var/lib/syncd/data\nfolders:\n  vault:\n    path: /srv/vault\n    mode: receive_encrypted\n    " + tc.snippet + "\n"
			if _, err := ParseNode([]byte(y)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestPathContainmentAndRootRejection(t *testing.T) {
	rejected := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "identity_inside_folder",
			yaml: `
kind: node
identity: /srv/notes/.identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "folder_inside_identity",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /var/lib/syncd/identity/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "data_dir_inside_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /srv/notes/.data
folders:
  notes:
    path: /srv/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "runtime_dir_inside_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /srv/notes/.runtime
folders:
  notes:
    path: /srv/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "folder_inside_runtime_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /run/syncd/runtime
folders:
  notes:
    path: /run/syncd/runtime/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_inside_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /srv/notes/api.sock
folders:
  notes:
    path: /srv/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_nested_inside_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /srv/notes/sub/api.sock
folders:
  notes:
    path: /srv/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_inside_identity",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /var/lib/syncd/identity/api.sock
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_inside_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /var/lib/syncd/data/api.sock
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_inside_versioning_path",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /srv/versions/notes/api.sock
folders:
  notes:
    path: /srv/notes
    versioning:
      type: simple
      path: /srv/versions/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "control_socket_equals_runtime_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /run/syncd/rt
control:
  socket: /run/syncd/rt
`,
			wantErr: "must not equal or contain runtime_dir",
		},
		{
			name: "data_dir_inside_runtime_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /run/syncd/runtime/data
runtime_dir: /run/syncd/runtime
`,
			wantErr: "must not overlap data_dir",
		},
		{
			name: "runtime_dir_inside_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /var/lib/syncd/data/runtime
`,
			wantErr: "must not overlap data_dir",
		},
		{
			name: "identity_inside_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/data/identity
data_dir: /var/lib/syncd/data
`,
			wantErr: "must not overlap",
		},
		{
			name: "data_dir_inside_identity",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/identity/data
`,
			wantErr: "must not overlap",
		},
		{
			name: "identity_inside_runtime_dir",
			yaml: `
kind: node
identity: /run/syncd/runtime/identity
data_dir: /var/lib/syncd/data
runtime_dir: /run/syncd/runtime
`,
			wantErr: "must not overlap identity",
		},
		{
			name: "nested_folders",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  parent:
    path: /srv/sync
  child:
    path: /srv/sync/notes
`,
			wantErr: "must not overlap",
		},
		{
			name: "versioning_path_inside_other_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/b/.versions
  b:
    path: /srv/b
`,
			wantErr: "must not overlap folders.b.path",
		},
		{
			name: "versioning_path_contains_other_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/other
  b:
    path: /srv/other/b
`,
			wantErr: "must not overlap folders.b.path",
		},
		{
			name: "versioning_path_contains_own_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/group/a
    versioning:
      type: simple
      path: /srv/group
`,
			wantErr: "must not equal or contain folder path",
		},
		{
			name: "versioning_path_nested_inside_other_versioning_path",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /srv/versions
  b:
    path: /srv/b
    versioning:
      type: trashcan
      path: /srv/versions/b
`,
			wantErr: "must not overlap folders.a.versioning.path",
		},
		{
			name: "versioning_path_inside_runtime_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /run/syncd/runtime
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /run/syncd/runtime/versions
`,
			wantErr: "must not overlap folders.a.versioning.path",
		},
		{
			name: "folder_at_root",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  root:
    path: /
`,
			wantErr: "filesystem root",
		},
		{
			name: "runtime_dir_at_root",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /
`,
			wantErr: "filesystem root",
		},
		{
			name: "identity_at_root",
			yaml: `
kind: node
identity: /
data_dir: /var/lib/syncd/data
`,
			wantErr: "filesystem root",
		},
		{
			name: "data_dir_at_root",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /
`,
			wantErr: "filesystem root",
		},
		{
			name: "versioning_path_at_root",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  a:
    path: /srv/a
    versioning:
      type: simple
      path: /
`,
			wantErr: "filesystem root",
		},
		{
			name: "control_api_key_overlaps_folder",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /srv/notes.sock
folders:
  notes:
    path: /srv/notes.key
`,
			wantErr: "control API key path",
		},
		{
			name: "control_api_key_contains_runtime_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
runtime_dir: /run/syncd/api.key
control:
  socket: /run/syncd/api.sock
`,
			wantErr: "control API key path",
		},
		{
			name: "control_api_key_overlaps_identity",
			yaml: `
kind: node
identity: /var/lib/syncd/id.key
data_dir: /var/lib/syncd/data
control:
  socket: /var/lib/syncd/id.sock
`,
			wantErr: "control API key path",
		},
		{
			name: "control_api_key_overlaps_data_dir",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data.key
control:
  socket: /var/lib/syncd/data.sock
`,
			wantErr: "control API key path",
		},
		{
			name: "control_api_key_overlaps_versioning_path",
			yaml: `
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /srv/ver.sock
folders:
  notes:
    path: /srv/notes
    versioning:
      type: simple
      path: /srv/ver.key
`,
			wantErr: "control API key path",
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseNode([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	// Relay identity at filesystem root is also rejected.
	if _, err := ParseRelay([]byte("kind: relay\nidentity: /\n")); err == nil || !strings.Contains(err.Error(), "filesystem root") {
		t.Fatalf("expected relay root identity error, got %v", err)
	}

	// Clean sibling layout (including prefix-similar names, own-folder versioning,
	// and control.socket inside runtime_dir) is accepted.
	validLayout := `
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/id-data
runtime_dir: /run/syncd/rt
control:
  socket: /run/syncd/rt/api.sock
folders:
  note:
    path: /srv/note
    versioning:
      type: simple
      path: /srv/note/.versions
  notes:
    path: /srv/notes
    versioning:
      type: trashcan
      path: /srv/versions/notes
`
	if _, err := ParseNode([]byte(validLayout)); err != nil {
		t.Fatalf("valid sibling + own-folder versioning layout rejected: %v", err)
	}
}
