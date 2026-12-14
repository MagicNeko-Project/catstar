package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/syncd/internal/client"
	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

func TestCLIEndToEndNodeAndRelayWorkflow(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	socketPath := filepath.Join(base, "run", "api.sock")
	folderPath := filepath.Join(base, "notes")
	tokenFile := filepath.Join(base, "relay.token")
	passFile := filepath.Join(base, "notes.pass")
	binDir := filepath.Join(base, "bin")

	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeSyncthing := filepath.Join(binDir, "syncthing")
	fakeRelay := filepath.Join(binDir, "strelaysrv")
	for _, p := range []string{fakeSyncthing, fakeRelay} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(tokenFile, []byte("relay-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passFile, []byte("folder-secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	relayID := identity.DeviceIDFromCertDER([]byte("cli-test-relay")).String()
	vpsID := identity.DeviceIDFromCertDER([]byte("cli-test-vps")).String()

	nodeCfgPath := filepath.Join(base, "config.yaml")
	nodeYAML := `
name: test-node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
control_socket: ` + socketPath + `
syncthing_bin: ` + fakeSyncthing + `
transport:
  listen:
    - tcp://0.0.0.0:22000
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + relayID + `
      token_file: ` + tokenFile + `
peers:
  vps:
    id: ` + vpsID + `
    relays: [primary]
    untrusted: true
folders:
  notes:
    path: ` + folderPath + `
    mode: sync
    peers:
      - peer: vps
        password_file: ` + passFile + `
    ignore:
      - "*.tmp"
`
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. init
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"init", "-c", nodeCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("init failed (code %d): %s", code, stderr.String())
	}
	deviceID := strings.TrimSpace(stdout.String())
	if _, err := identity.ParseDeviceID(deviceID); err != nil {
		t.Fatalf("init emitted invalid device ID %q: %v", deviceID, err)
	}

	// 2. id matches init
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"id", "-c", nodeCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("id failed (code %d): %s", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != deviceID {
		t.Fatalf("id got %q, want %q", got, deviceID)
	}

	// 3. validate
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"validate", "-c", nodeCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("validate failed (code %d): %s", code, stderr.String())
	}

	// 4. render (redacted by default)
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"render", "-c", nodeCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("render failed (code %d): %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "relay-secret-token") || strings.Contains(stdout.String(), "folder-secret-pass") {
		t.Fatal("default render leaked secrets")
	}
	if !strings.Contains(stdout.String(), "REDACTED") {
		t.Fatal("default render missing REDACTED marker")
	}

	// 5. render --show-secrets
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"render", "-c", nodeCfgPath, "--show-secrets"}, &stdout, &stderr); code != 0 {
		t.Fatalf("render --show-secrets failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "relay-secret-token") || !strings.Contains(stdout.String(), "folder-secret-pass") {
		t.Fatal("render --show-secrets missing expected secret values")
	}

	// 6. init-folders
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init-folders", "-c", nodeCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("init-folders failed (code %d): %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(folderPath, ".stfolder")); err != nil {
		t.Fatalf("init-folders did not create .stfolder: %v", err)
	}

	// 7. conflicts (add a conflict file and verify JSON output)
	if err := os.WriteFile(filepath.Join(folderPath, "doc.sync-conflict-20261213-100000-ABCDEFG.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"conflicts", "-c", nodeCfgPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("conflicts failed (code %d): %s", code, stderr.String())
	}
	var conflictReport client.ConflictReport
	if err := json.Unmarshal(stdout.Bytes(), &conflictReport); err != nil {
		t.Fatalf("decode conflicts json: %v", err)
	}
	if len(conflictReport.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %+v", conflictReport)
	}

	// 8. run --dry-run
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"run", "-c", nodeCfgPath, "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run --dry-run failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "--no-port-probing") || !strings.Contains(stdout.String(), "--no-upgrade") {
		t.Fatalf("unexpected dry-run output:\n%s", stdout.String())
	}

	// 9. relay workflow: init --relay, relay-id, validate --relay, relay --dry-run
	relayKeysDir := filepath.Join(base, "relay-keys")
	relayCfgPath := filepath.Join(base, "relay.yaml")
	relayYAML := `
keys_dir: ` + relayKeysDir + `
listen: :22067
token_file: ` + tokenFile + `
strelaysrv_bin: ` + fakeRelay + `
`
	if err := os.WriteFile(relayCfgPath, []byte(relayYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init", "--relay", "-c", relayCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("init --relay failed (code %d): %s", code, stderr.String())
	}
	gotRelayID := strings.TrimSpace(stdout.String())

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"relay-id", "-c", relayCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("relay-id failed (code %d): %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != gotRelayID {
		t.Fatalf("relay-id mismatch: got %q, want %q", strings.TrimSpace(stdout.String()), gotRelayID)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"relay", "-c", relayCfgPath, "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("relay --dry-run failed (code %d): %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "relay-secret-token") || !strings.Contains(stdout.String(), "-token=REDACTED") {
		t.Fatalf("relay --dry-run did not redact token:\n%s", stdout.String())
	}
}

func TestCLIControlSocketSubcommands(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "api.sock")
	const apiKey = "cli-socket-test-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SystemStatus{MyID: "SELF-ID", Uptime: 60})
	})
	mux.HandleFunc("/rest/system/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SystemVersion{Version: "v2.0.0"})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.ConnectionsResponse{
			Connections: map[string]client.ConnectionInfo{
				"PEER-1": {Connected: true, Address: "10.0.0.2:22000", Type: "tcp-client"},
			},
		})
	})
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.FolderConfigSummary{
			{ID: "notes", Label: "Notes", Path: "/srv/notes", Type: "sendreceive"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, _ *http.Request) {
		// Syncthing populates both errors and deprecated pullErrors with the same count.
		_ = json.NewEncoder(w).Encode(client.FolderDBStatus{
			State:       "idle",
			GlobalFiles: 10,
			InSyncFiles: 7,
			NeedFiles:   3,
			Errors:      3,
			PullErrors:  3,
		})
	})
	mux.HandleFunc("/rest/config/devices", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.DeviceConfigSummary{
			{DeviceID: "SELF-ID", Name: "self"},
			{DeviceID: "PEER-1", Name: "nas"},
		})
	})
	mux.HandleFunc("/rest/db/scan", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	for _, sub := range [][]string{
		{"status", "--socket", socketPath},
		{"status", "--socket", socketPath, "--json"},
		{"peers", "--socket", socketPath},
		{"peers", "--socket", socketPath, "--json"},
		{"rescan", "--socket", socketPath},
		{"version"},
		{"run", "--help"},
		{"validate", "--help"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runCLI(sub, &stdout, &stderr); code != 0 {
			t.Fatalf("subcommand %v failed (code %d): %s", sub, code, stderr.String())
		}
		if sub[0] == "status" && len(sub) == 3 {
			// Verify errors=3 + pullErrors=3 is displayed as 3, never double-counted as 6.
			if strings.Contains(stdout.String(), "\t6") || !strings.Contains(stdout.String(), "3") {
				t.Fatalf("status output error count mismatch:\n%s", stdout.String())
			}
			for line := range strings.SplitSeq(stdout.String(), "\n") {
				if strings.HasPrefix(line, "notes") {
					fields := strings.Fields(line)
					if got := fields[len(fields)-1]; got != "3" {
						t.Fatalf("status error column got %q, want \"3\" (line: %q)", got, line)
					}
				}
			}
		}
	}
}

func TestValidateRejectsCorruptedCertPEM(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	if err := os.MkdirAll(identDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(identDir, identity.CertFilename), []byte("not-a-pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(base, "config.yaml")
	cfgYAML := "identity: " + identDir + "\ndata_dir: " + filepath.Join(base, "data") + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"validate", "-c", cfgPath}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected validate to fail on corrupted cert.pem, got code 0 (stdout=%q)", stdout.String())
	}
}

func TestRealExecveHandoffNodeAndRelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("execve handoff test requires Unix")
	}

	base := t.TempDir()
	binPath := filepath.Join(base, "syncd-bin")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build syncd binary: %v\n%s", err, string(out))
	}

	stubBin := filepath.Join(base, "dump-exec.sh")
	stubScript := `#!/bin/sh
printf 'ARGV=%s\n' "$*"
printf 'STNOUPGRADE=%s\n' "${STNOUPGRADE:-}"
printf 'STLOGFILE=%s\n' "${STLOGFILE:-}"
printf 'STGUIAPIKEY=%s\n' "${STGUIAPIKEY:-}"
printf 'STCONFDIR=%s\n' "${STCONFDIR:-}"
printf 'STPAUSED=%s\n' "${STPAUSED:-}"
`
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}

	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	socketPath := filepath.Join(base, "run", "api.sock")
	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}

	nodeCfgPath := filepath.Join(base, "node.yaml")
	nodeYAML := strings.Join([]string{
		"identity: " + identDir,
		"data_dir: " + dataDir,
		"runtime_dir: " + runtimeDir,
		"control_socket: " + socketPath,
		"syncthing_bin: " + stubBin,
	}, "\n") + "\n"
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(binPath, "run", "-c", nodeCfgPath)
	cmd.Env = append(os.Environ(), "STCONFDIR=/hijack", "STPAUSED=1", "STGUIAPIKEY=stale")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real syncd run execve failed: %v\n%s", err, string(out))
	}
	outStr := string(out)

	apiKeyBytes, err := os.ReadFile(config.APIKeyPath(socketPath))
	if err != nil {
		t.Fatalf("read generated api.key: %v", err)
	}
	wantAPIKey := strings.TrimSpace(string(apiKeyBytes))
	if !strings.Contains(outStr, "ARGV=serve --config="+runtimeDir+" --data="+dataDir+" --no-browser --no-restart --no-upgrade --no-port-probing --logfile=-") {
		t.Fatalf("unexpected execve argv:\n%s", outStr)
	}
	if !strings.Contains(outStr, "STNOUPGRADE=1\n") || !strings.Contains(outStr, "STLOGFILE=-\n") || !strings.Contains(outStr, "STGUIAPIKEY="+wantAPIKey+"\n") {
		t.Fatalf("missing expected ST* env vars after execve:\n%s", outStr)
	}
	if !strings.Contains(outStr, "STCONFDIR=\n") || !strings.Contains(outStr, "STPAUSED=\n") {
		t.Fatalf("ambient STCONFDIR/STPAUSED leaked across execve:\n%s", outStr)
	}

	// Real relay execve handoff
	relayKeys := filepath.Join(base, "relay-keys")
	if _, _, err := identity.EnsureIdentity(relayKeys, identity.RelayCommonName); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(base, "relay.token")
	if err := os.WriteFile(tokenFile, []byte("exec-relay-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relayCfgPath := filepath.Join(base, "relay.yaml")
	relayYAML := strings.Join([]string{
		"keys_dir: " + relayKeys,
		"listen: :22067",
		"token_file: " + tokenFile,
		"strelaysrv_bin: " + stubBin,
	}, "\n") + "\n"
	if err := os.WriteFile(relayCfgPath, []byte(relayYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	relayCmd := exec.Command(binPath, "relay", "-c", relayCfgPath)
	relayOut, err := relayCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real syncd relay execve failed: %v\n%s", err, string(relayOut))
	}
	relayOutStr := string(relayOut)
	if !strings.Contains(relayOutStr, "-pools= -status-srv= -nat=false -token=exec-relay-secret") {
		t.Fatalf("unexpected relay execve argv:\n%s", relayOutStr)
	}
}
