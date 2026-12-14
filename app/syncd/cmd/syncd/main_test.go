package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/client"
	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sd-*")
	if err != nil {
		t.Fatalf("create short socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "a.sock")
}

func TestCLIEndToEndNodeAndRelayWorkflow(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	socketPath := shortSocketPath(t)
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
kind: node
name: test-node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
control:
  socket: ` + socketPath + `
binary: ` + fakeSyncthing + `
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
    path: ` + folderPath + `/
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
	if !strings.Contains(stdout.String(), `path="`+folderPath+`"`) {
		t.Fatalf("render did not clean folder path:\n%s", stdout.String())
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
	if !strings.Contains(stdout.String(), "notes\t"+folderPath+"\t") {
		t.Fatalf("init-folders did not print cleaned folder path: %q", stdout.String())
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

	// 8. run --dry-run (must not create runtime_dir or api.key)
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"run", "-c", nodeCfgPath, "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run --dry-run failed (code %d): %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "--no-port-probing") || !strings.Contains(stdout.String(), "--no-upgrade") {
		t.Fatalf("unexpected dry-run output:\n%s", stdout.String())
	}
	if _, err := os.Stat(runtimeDir); !os.IsNotExist(err) {
		t.Fatalf("run --dry-run unexpectedly created runtime_dir %q", runtimeDir)
	}
	if _, err := os.Stat(config.APIKeyPath(socketPath)); !os.IsNotExist(err) {
		t.Fatalf("run --dry-run unexpectedly created api.key %q", config.APIKeyPath(socketPath))
	}

	// 9. polymorphic relay workflow: init, id, validate, run --dry-run
	relayIdentityDir := filepath.Join(base, "relay-identity")
	relayCfgPath := filepath.Join(base, "relay.yaml")
	relayYAML := `
kind: relay
identity: ` + relayIdentityDir + `/
listen: :22067
token_file: ` + tokenFile + `
limits:
  per_session: 5MB/s
  global: 20MB/s
binary: ` + fakeRelay + `
`
	if err := os.WriteFile(relayCfgPath, []byte(relayYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init", "-c", relayCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("init on relay YAML failed (code %d): %s", code, stderr.String())
	}
	gotRelayID := strings.TrimSpace(stdout.String())

	// Verify generated relay certificate has CN=strelaysrv.
	if gotCN := readCertCommonName(t, filepath.Join(relayIdentityDir, identity.CertFilename)); gotCN != identity.RelayCommonName {
		t.Fatalf("relay cert CN = %q, want %q", gotCN, identity.RelayCommonName)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"id", "-c", relayCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("id on relay YAML failed (code %d): %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != gotRelayID {
		t.Fatalf("id mismatch on relay YAML: got %q, want %q", strings.TrimSpace(stdout.String()), gotRelayID)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"validate", "-c", relayCfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("validate on relay YAML failed (code %d): %s", code, stderr.String())
	}
	wantRelayValidate := "Configuration valid (relay): listen=:22067 protocol=tcp identity=" + relayIdentityDir + "\n"
	if stdout.String() != wantRelayValidate {
		t.Fatalf("unexpected relay validate output:\ngot:  %q\nwant: %q", stdout.String(), wantRelayValidate)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"run", "-c", relayCfgPath, "--kind", "relay", "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run --dry-run on relay YAML failed (code %d): %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "relay-secret-token") ||
		!strings.Contains(stdout.String(), "-token=REDACTED") ||
		!strings.Contains(stdout.String(), gotRelayID) ||
		!strings.Contains(stdout.String(), "Identity:  "+relayIdentityDir+"\n") {
		t.Fatalf("relay run --dry-run output mismatch:\n%s", stdout.String())
	}

	// 10. Node-only commands fail fast with clear kind-mismatch error on kind: relay configs.
	for _, cmd := range [][]string{
		{"render", "-c", relayCfgPath},
		{"init-folders", "-c", relayCfgPath},
		{"status", "-c", relayCfgPath},
		{"peers", "-c", relayCfgPath},
		{"inspect", "-c", relayCfgPath},
		{"conflicts", "-c", relayCfgPath},
		{"rescan", "-c", relayCfgPath},
		{"revert", "-c", relayCfgPath, "--folder", "notes"},
		{"override", "-c", relayCfgPath, "--folder", "notes"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runCLI(cmd, &stdout, &stderr); code != 1 {
			t.Fatalf("node-only command %v on relay YAML got code %d, want 1 (stderr=%q)", cmd, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), `only supports "node" configs`) || !strings.Contains(stderr.String(), `has kind "relay", expected "node"`) {
			t.Fatalf("node-only command %v unexpected error: %q", cmd, stderr.String())
		}
	}

	// 11. --kind guardrails reject mismatched configs on polymorphic commands.
	for _, cmd := range [][]string{
		{"init", "--kind", "node", "-c", relayCfgPath},
		{"id", "--kind", "node", "-c", relayCfgPath},
		{"validate", "--kind", "node", "-c", relayCfgPath},
		{"run", "--kind", "node", "-c", relayCfgPath, "--dry-run"},
		{"init", "--kind", "relay", "-c", nodeCfgPath},
		{"id", "--kind", "relay", "-c", nodeCfgPath},
		{"validate", "--kind", "relay", "-c", nodeCfgPath},
		{"run", "--kind", "relay", "-c", nodeCfgPath, "--dry-run"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runCLI(cmd, &stdout, &stderr); code != 1 {
			t.Fatalf("mismatched --kind command %v got code %d, want 1 (stderr=%q)", cmd, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "expected") {
			t.Fatalf("mismatched --kind command %v unexpected stderr: %q", cmd, stderr.String())
		}
	}

	// 12. Unknown subcommands, invalid --kind, and mutually exclusive --dir + --config return exit code 2.
	mutuallyExclusiveDir := filepath.Join(base, "never-created-dir")
	for _, cmd := range [][]string{
		{"relay", "-c", relayCfgPath},
		{"relay-id", "-c", relayCfgPath},
		{"init", "--kind", "bogus"},
		{"id", "--kind", "bogus"},
		{"validate", "--kind", "bogus"},
		{"run", "--kind", "bogus"},
		{"init", "-c", relayCfgPath, "--dir", mutuallyExclusiveDir},
		{"id", "-c", relayCfgPath, "--dir", mutuallyExclusiveDir},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runCLI(cmd, &stdout, &stderr); code != 2 {
			t.Fatalf("invalid CLI invocation %v got code %d, want 2 (stderr=%q)", cmd, code, stderr.String())
		}
	}
	if _, err := os.Stat(mutuallyExclusiveDir); !os.IsNotExist(err) {
		t.Fatalf("mutually exclusive init -c --dir unexpectedly created %q", mutuallyExclusiveDir)
	}
}

func readCertCommonName(t *testing.T, certPath string) string {
	t.Helper()
	raw, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("read cert %q: %v", certPath, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("cert %q missing PEM block", certPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert %q: %v", certPath, err)
	}
	return cert.Subject.CommonName
}

func TestCLIControlSocketSubcommands(t *testing.T) {
	socketPath := shortSocketPath(t)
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
	var lastScanQuery string
	mux.HandleFunc("/rest/db/scan", func(w http.ResponseWriter, r *http.Request) {
		lastScanQuery = r.URL.RawQuery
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
		{"conflicts", "-c", "/nonexistent/ignored.yaml", "--socket", socketPath, "--json"},
		{"rescan", "--socket", socketPath},
		{"rescan", "subdir/file.txt", "--folder", "notes", "--socket", socketPath},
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
		if sub[0] == "rescan" && len(sub) > 3 {
			if lastScanQuery != "folder=notes&sub=subdir%2Ffile.txt" {
				t.Fatalf("post-positional rescan query got %q, want folder=notes&sub=subdir%%2Ffile.txt", lastScanQuery)
			}
		}
		if len(sub) == 2 && sub[1] == "--help" {
			if !strings.Contains(stdout.String(), "--config") {
				t.Fatalf("%v help missing from stdout (stdout=%q, stderr=%q)", sub, stdout.String(), stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("%v wrote unexpected help output to stderr: %q", sub, stderr.String())
			}
		}
	}

	// Unknown flags and invalid CLI paths must print diagnostics to stderr and exit 2.
	for _, bad := range [][]string{
		{"validate", "--bogus"},
		{"run", "-c"},
		{"status", "--socket", "~other/api.sock"},
		{"init", "--dir", "~other/id"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runCLI(bad, &stdout, &stderr); code != 2 {
			t.Fatalf("subcommand %v got exit code %d, want 2 (stderr=%q)", bad, code, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("subcommand %v wrote unexpected stdout on error: %q", bad, stdout.String())
		}
		if strings.TrimSpace(stderr.String()) == "" {
			t.Fatalf("subcommand %v exited 2 with empty stderr", bad)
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
	nodeCfgPath := filepath.Join(base, "node.yaml")
	nodeYAML := "kind: node\nidentity: " + identDir + "\ndata_dir: " + filepath.Join(base, "data") + "\n"
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"validate", "-c", nodeCfgPath}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected validate to fail on corrupted node cert.pem, got code 0 (stdout=%q)", stdout.String())
	}

	relayCfgPath := filepath.Join(base, "relay.yaml")
	relayYAML := "kind: relay\nidentity: " + identDir + "\n"
	if err := os.WriteFile(relayCfgPath, []byte(relayYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"validate", "-c", relayCfgPath}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected validate to fail on corrupted relay cert.pem, got code 0 (stdout=%q)", stdout.String())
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
printf 'STNOPORTPROBING=%s\n' "${STNOPORTPROBING:-}"
printf 'STGUIAPIKEY=%s\n' "${STGUIAPIKEY:-}"
printf 'STCONFDIR=%s\n' "${STCONFDIR:-}"
printf 'STPAUSED=%s\n' "${STPAUSED:-}"
printf 'STAUDIT=%s\n' "${STAUDIT:-}"
`
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}

	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	socketPath := shortSocketPath(t)
	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}

	nodeCfgPath := filepath.Join(base, "node.yaml")
	nodeYAML := strings.Join([]string{
		"kind: node",
		"identity: " + identDir,
		"data_dir: " + dataDir,
		"runtime_dir: " + runtimeDir,
		"control:",
		"  socket: " + socketPath,
		"binary: " + stubBin,
	}, "\n") + "\n"
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(binPath, "run", "--kind", "node", "-c", nodeCfgPath)
	cmd.Env = append(os.Environ(), "STCONFDIR=/hijack", "STPAUSED=1", "STGUIAPIKEY=stale", "STAUDIT=1")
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
	if !strings.Contains(outStr, "ARGV=serve --config="+runtimeDir+" --data="+dataDir+" --no-browser --no-restart --no-upgrade --logfile=-") {
		t.Fatalf("unexpected execve argv:\n%s", outStr)
	}
	if strings.Contains(outStr, "--no-port-probing") {
		t.Fatalf("unexpected v2-only --no-port-probing in argv:\n%s", outStr)
	}
	if !strings.Contains(outStr, "STNOUPGRADE=1\n") || !strings.Contains(outStr, "STLOGFILE=-\n") || !strings.Contains(outStr, "STNOPORTPROBING=1\n") || !strings.Contains(outStr, "STGUIAPIKEY="+wantAPIKey+"\n") {
		t.Fatalf("missing expected ST* env vars after execve:\n%s", outStr)
	}
	if !strings.Contains(outStr, "STCONFDIR=\n") || !strings.Contains(outStr, "STPAUSED=\n") || !strings.Contains(outStr, "STAUDIT=\n") {
		t.Fatalf("ambient STCONFDIR/STPAUSED/STAUDIT leaked across execve:\n%s", outStr)
	}

	// Real relay execve handoff via unified `syncd run --kind relay`
	relayIdentity := filepath.Join(base, "relay-identity")
	if _, _, err := identity.EnsureIdentity(relayIdentity, identity.RelayCommonName); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(base, "relay.token")
	if err := os.WriteFile(tokenFile, []byte("exec-relay-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relayCfgPath := filepath.Join(base, "relay.yaml")
	relayYAML := strings.Join([]string{
		"kind: relay",
		"identity: " + relayIdentity,
		"listen: :22067",
		"token_file: " + tokenFile,
		"binary: " + stubBin,
	}, "\n") + "\n"
	if err := os.WriteFile(relayCfgPath, []byte(relayYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	relayCmd := exec.Command(binPath, "run", "--kind", "relay", "-c", relayCfgPath)
	relayOut, err := relayCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real syncd run (relay) execve failed: %v\n%s", err, string(relayOut))
	}
	relayOutStr := string(relayOut)
	if !strings.Contains(relayOutStr, "-pools= -status-srv= -nat=false -token=exec-relay-secret") {
		t.Fatalf("unexpected relay execve argv:\n%s", relayOutStr)
	}
}

func TestConfigPathDiscoveryAndLongFlag(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	userCfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	userCfg := filepath.Join(userCfgDir, "syncd", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(userCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	userYAML := "kind: node\nidentity: ~/.local/share/syncd/id\ndata_dir: ~/.local/share/syncd/data\n"
	if err := os.WriteFile(userCfg, []byte(userYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-root discovery finds user config automatically without -c/--config.
	t.Setenv(envConfigPath, "")
	if os.Geteuid() != 0 {
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"validate"}, &stdout, &stderr); code != 0 {
			t.Fatalf("validate via user config discovery failed (code %d): %s", code, stderr.String())
		}
	}

	// SYNCD_CONFIG env var overrides default discovery for both node and relay configs and supports ~ expansion.
	envCfg := filepath.Join(home, "custom.yaml")
	if err := os.WriteFile(envCfg, []byte(userYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envConfigPath, "~/custom.yaml")
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"validate"}, &stdout, &stderr); code != 0 {
		t.Fatalf("validate via SYNCD_CONFIG failed (code %d): %s", code, stderr.String())
	}

	relayCfg := filepath.Join(home, "relay.yaml")
	if err := os.WriteFile(relayCfg, []byte("kind: relay\nidentity: ~/relay-identity\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envConfigPath, "~/relay.yaml")
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"validate"}, &stdout, &stderr); code != 0 {
		t.Fatalf("validate relay via SYNCD_CONFIG failed (code %d): %s", code, stderr.String())
	}

	// Explicit --config long flag overrides SYNCD_CONFIG.
	t.Setenv(envConfigPath, "/nonexistent/env.yaml")
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"validate", "--config", envCfg}, &stdout, &stderr); code != 0 {
		t.Fatalf("validate via --config failed (code %d): %s", code, stderr.String())
	}

	// CLI --dir supports tilde expansion and --kind relay sets CN=strelaysrv.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init", "--dir", "~/cli-init-id", "--kind", "relay"}, &stdout, &stderr); code != 0 {
		t.Fatalf("init --dir ~/cli-init-id --kind relay failed (code %d): %s", code, stderr.String())
	}
	certPath := filepath.Join(home, "cli-init-id", identity.CertFilename)
	if gotCN := readCertCommonName(t, certPath); gotCN != identity.RelayCommonName {
		t.Fatalf("init --dir --kind relay CN = %q, want %q", gotCN, identity.RelayCommonName)
	}

	// Unit-test all precedence branches of resolveConfigPathWith.
	existing := map[string]bool{}
	exists := func(p string) bool { return existing[p] }

	got, err := resolveConfigPathWith("", "", "/Users/alice/Library/Application Support", defaultConfigPath, defaultConfigFilename, false, exists)
	if err != nil || got != "/Users/alice/Library/Application Support/syncd/config.yaml" {
		t.Fatalf("non-root missing fallback = (%q, %v)", got, err)
	}
	got, err = resolveConfigPathWith("", "", "relative/cfg", defaultConfigPath, defaultConfigFilename, false, exists)
	if err != nil || got != defaultConfigPath {
		t.Fatalf("relative userConfigDir should fall back to systemPath, got (%q, %v)", got, err)
	}
	existing[defaultConfigPath] = true
	got, err = resolveConfigPathWith("", "", "/Users/alice/Library/Application Support", defaultConfigPath, defaultConfigFilename, false, exists)
	if err != nil || got != defaultConfigPath {
		t.Fatalf("non-root system fallback when present = (%q, %v)", got, err)
	}
	existing["/Users/alice/Library/Application Support/syncd/config.yaml"] = true
	got, err = resolveConfigPathWith("", "", "/Users/alice/Library/Application Support", defaultConfigPath, defaultConfigFilename, false, exists)
	if err != nil || got != "/Users/alice/Library/Application Support/syncd/config.yaml" {
		t.Fatalf("non-root prefers user config over system = (%q, %v)", got, err)
	}
	got, err = resolveConfigPathWith("", "", "/root/.config", defaultConfigPath, defaultConfigFilename, true, exists)
	if err != nil || got != defaultConfigPath {
		t.Fatalf("root prefers system config = (%q, %v)", got, err)
	}
	delete(existing, defaultConfigPath)
	existing["/root/.config/syncd/config.yaml"] = true
	got, err = resolveConfigPathWith("", "", "/root/.config", defaultConfigPath, defaultConfigFilename, true, exists)
	if err != nil || got != "/root/.config/syncd/config.yaml" {
		t.Fatalf("root falls back to user config when system missing = (%q, %v)", got, err)
	}
}

func TestRunDryRunAndDuplicateRunPreserveLiveDaemonFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("execve live-lock test requires Unix")
	}

	base := t.TempDir()
	binPath := filepath.Join(base, "syncd-bin")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build syncd binary: %v\n%s", err, string(out))
	}

	readyFile := filepath.Join(base, "daemon-ready")
	stubBin := filepath.Join(base, "hold-daemon.sh")
	stubScript := "#!/bin/sh\ntouch '" + strings.ReplaceAll(readyFile, "'", "'\\''") + "'\nexec sleep 30\n"
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}

	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	socketPath := shortSocketPath(t)
	folderPath := filepath.Join(base, "notes")
	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(folderPath, ".stfolder"), 0o755); err != nil {
		t.Fatal(err)
	}

	nodeCfgPath := filepath.Join(base, "node.yaml")
	nodeYAML := strings.Join([]string{
		"kind: node",
		"identity: " + identDir,
		"data_dir: " + dataDir,
		"runtime_dir: " + runtimeDir,
		"control:",
		"  socket: " + socketPath,
		"binary: " + stubBin,
		"folders:",
		"  notes:",
		"    path: " + folderPath,
		"    ignore:",
		"      - \"*.tmp\"",
	}, "\n") + "\n"
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	liveCmd := exec.Command(binPath, "run", "-c", nodeCfgPath)
	if err := liveCmd.Start(); err != nil {
		t.Fatalf("start live syncd run: %v", err)
	}
	liveDone := make(chan struct{})
	go func() {
		_ = liveCmd.Wait()
		close(liveDone)
	}()
	t.Cleanup(func() {
		select {
		case <-liveDone:
		default:
			_ = liveCmd.Process.Signal(syscall.SIGKILL)
			<-liveDone
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		select {
		case <-liveDone:
			t.Fatalf("live stub daemon exited prematurely before readiness")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("live stub daemon did not become ready: %v", err)
	}

	configXMLPath := filepath.Join(runtimeDir, "config.xml")
	apiKeyPath := config.APIKeyPath(socketPath)
	stignorePath := filepath.Join(folderPath, ".stignore")

	snapshot := func(path string) ([]byte, time.Time) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		return data, fi.ModTime()
	}

	xmlBefore, xmlMtime := snapshot(configXMLPath)
	keyBefore, keyMtime := snapshot(apiKeyPath)
	ignBefore, ignMtime := snapshot(stignorePath)

	// 1. `syncd run --dry-run` while live daemon is running must succeed without touching any file.
	dryOut, err := exec.Command(binPath, "run", "-c", nodeCfgPath, "--dry-run").CombinedOutput()
	if err != nil {
		t.Fatalf("dry-run while live failed: %v\n%s", err, string(dryOut))
	}
	for _, check := range []struct {
		path  string
		want  []byte
		mtime time.Time
	}{
		{configXMLPath, xmlBefore, xmlMtime},
		{apiKeyPath, keyBefore, keyMtime},
		{stignorePath, ignBefore, ignMtime},
	} {
		got, gotMtime := snapshot(check.path)
		if !bytes.Equal(got, check.want) || !gotMtime.Equal(check.mtime) {
			t.Fatalf("--dry-run mutated live file %s", check.path)
		}
	}

	// 2. A second `syncd run` must fail on lock contention before mutating api.key/config.xml/.stignore.
	dupOut, err := exec.Command(binPath, "run", "-c", nodeCfgPath).CombinedOutput()
	if err == nil {
		t.Fatalf("expected duplicate syncd run to fail, got exit 0:\n%s", string(dupOut))
	}
	if !strings.Contains(string(dupOut), "already running") {
		t.Fatalf("duplicate syncd run error missing 'already running':\n%s", string(dupOut))
	}
	for _, check := range []struct {
		path  string
		want  []byte
		mtime time.Time
	}{
		{configXMLPath, xmlBefore, xmlMtime},
		{apiKeyPath, keyBefore, keyMtime},
		{stignorePath, ignBefore, ignMtime},
	} {
		got, gotMtime := snapshot(check.path)
		if !bytes.Equal(got, check.want) || !gotMtime.Equal(check.mtime) {
			t.Fatalf("duplicate run mutated live file %s", check.path)
		}
	}

	// 3. After SIGKILL of live execve'd daemon, kernel releases .syncd.lock and a fresh run succeeds.
	_ = liveCmd.Process.Signal(syscall.SIGKILL)
	<-liveDone

	quickBin := filepath.Join(base, "quick-exit.sh")
	if err := os.WriteFile(quickBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nodeYAMLQuick := strings.Replace(nodeYAML, stubBin, quickBin, 1)
	if err := os.WriteFile(nodeCfgPath, []byte(nodeYAMLQuick), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(binPath, "run", "-c", nodeCfgPath).CombinedOutput(); err != nil {
		t.Fatalf("syncd run after SIGKILL lock release failed: %v\n%s", err, string(out))
	}
}

func TestZeroConfigInitAndIDBootstrap(t *testing.T) {
	home := t.TempDir()
	nodeStateRoot := filepath.Join(home, "node-state")
	relayStateRoot := filepath.Join(home, "relay-state")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv(envConfigPath, "")

	// Zero-flag node init -> id works before any YAML exists (skip live no-config test only if host /etc/syncd/config.yaml exists).
	if _, err := os.Stat(defaultConfigPath); os.IsNotExist(err) {
		t.Setenv("STATE_DIRECTORY", nodeStateRoot)
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"init"}, &stdout, &stderr); code != 0 {
			t.Fatalf("zero-flag init failed (code %d): %s", code, stderr.String())
		}
		nodeID := strings.TrimSpace(stdout.String())
		if _, err := identity.ParseDeviceID(nodeID); err != nil {
			t.Fatalf("invalid device ID from zero-flag init: %v", err)
		}

		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"id"}, &stdout, &stderr); code != 0 {
			t.Fatalf("zero-flag id failed (code %d): %s", code, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != nodeID {
			t.Fatalf("zero-flag id = %q, want %q", got, nodeID)
		}

		// Writing a minimal YAML omitting identity/data_dir uses the same bootstrapped identity.
		minimalCfg := filepath.Join(home, "minimal.yaml")
		if err := os.WriteFile(minimalCfg, []byte("kind: node\nname: laptop\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"render", "-c", minimalCfg}, &stdout, &stderr); code != 0 {
			t.Fatalf("render minimal YAML failed (code %d): %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), nodeID) {
			t.Fatalf("rendered XML missing bootstrapped Device ID %s:\n%s", nodeID, stdout.String())
		}

		// Zero-config relay init --kind relay -> id --kind relay works before any YAML exists.
		t.Setenv("STATE_DIRECTORY", relayStateRoot)
		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"init", "--kind", "relay"}, &stdout, &stderr); code != 0 {
			t.Fatalf("zero-flag init --kind relay failed (code %d): %s", code, stderr.String())
		}
		relayID := strings.TrimSpace(stdout.String())
		if gotCN := readCertCommonName(t, filepath.Join(relayStateRoot, "identity", identity.CertFilename)); gotCN != identity.RelayCommonName {
			t.Fatalf("zero-config relay CN = %q, want %q", gotCN, identity.RelayCommonName)
		}
		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"id", "--kind", "relay"}, &stdout, &stderr); code != 0 {
			t.Fatalf("zero-flag id --kind relay failed (code %d): %s", code, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != relayID {
			t.Fatalf("zero-flag id --kind relay = %q, want %q", got, relayID)
		}
	}

	// Corrupt auto-discovered user YAML must fail loudly on zero-flag init/id rather than falling back silently.
	if os.Geteuid() != 0 {
		userCfgDir, err := os.UserConfigDir()
		if err != nil {
			t.Fatalf("UserConfigDir: %v", err)
		}
		corruptCfg := filepath.Join(userCfgDir, "syncd", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(corruptCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(corruptCfg, []byte("kind: node\nunknown_key: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"init"}, &stdout, &stderr); code != 1 {
			t.Fatalf("zero-flag init with corrupt auto-discovered YAML got code %d, want 1", code)
		}
		_ = os.Remove(corruptCfg)
	}

	// Explicit nonexistent -c or SYNCD_CONFIG must still fail loudly instead of falling back.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"init", "-c", filepath.Join(home, "missing.yaml")}, &stdout, &stderr); code != 1 {
		t.Fatalf("init with explicit missing -c got code %d, want 1", code)
	}
	if code := runCLI([]string{"init", "--kind", "relay", "-c", filepath.Join(home, "missing-relay.yaml")}, &stdout, &stderr); code != 1 {
		t.Fatalf("init --kind relay with explicit missing -c got code %d, want 1", code)
	}
	t.Setenv(envConfigPath, filepath.Join(home, "missing-env.yaml"))
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init"}, &stdout, &stderr); code != 1 {
		t.Fatalf("init with explicit missing SYNCD_CONFIG got code %d, want 1", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"id"}, &stdout, &stderr); code != 1 {
		t.Fatalf("id with explicit missing SYNCD_CONFIG got code %d, want 1", code)
	}

	// --dir overrides $SYNCD_CONFIG (even when $SYNCD_CONFIG points to a nonexistent file).
	overrideDir := filepath.Join(home, "dir-override")
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"init", "--dir", overrideDir + "/"}, &stdout, &stderr); code != 0 {
		t.Fatalf("init --dir overriding SYNCD_CONFIG failed (code %d): %s", code, stderr.String())
	}
	overrideID := strings.TrimSpace(stdout.String())
	if !strings.Contains(stderr.String(), overrideDir+"\n") {
		t.Fatalf("init --dir did not print cleaned directory path: %q", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"id", "--dir", overrideDir + "/"}, &stdout, &stderr); code != 0 {
		t.Fatalf("id --dir overriding SYNCD_CONFIG failed (code %d): %s", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != overrideID {
		t.Fatalf("id --dir overriding SYNCD_CONFIG = %q, want %q", got, overrideID)
	}
}

func TestFormatDurationAndFolderSyncEdgeCases(t *testing.T) {
	durationCases := []struct {
		seconds int64
		want    string
	}{
		{-5, "0s"},
		{0, "0s"},
		{45, "45s"},
		{60, "1m 0s"},
		{725, "12m 5s"},
		{3600, "1h 0m"},
		{15120, "4h 12m"},
		{3*86400 + 4*3600 + 12*60 + 5, "3d 4h 12m"},
	}
	for _, tc := range durationCases {
		if got := formatDuration(tc.seconds); got != tc.want {
			t.Fatalf("formatDuration(%d) = %q, want %q", tc.seconds, got, tc.want)
		}
	}

	syncCases := []struct {
		name   string
		folder client.FolderDBStatus
		want   string
	}{
		{
			name:   "paused folder",
			folder: client.FolderDBStatus{State: "paused"},
			want:   "-",
		},
		{
			name:   "empty not-running state",
			folder: client.FolderDBStatus{State: ""},
			want:   "-",
		},
		{
			name:   "unknown state",
			folder: client.FolderDBStatus{State: "unknown"},
			want:   "-",
		},
		{
			name:   "error folder",
			folder: client.FolderDBStatus{State: "error", Error: "missing"},
			want:   "-",
		},
		{
			name:   "empty synced folder",
			folder: client.FolderDBStatus{State: "idle"},
			want:   "100%",
		},
		{
			name:   "pending 0-byte items never report 100%",
			folder: client.FolderDBStatus{State: "syncing", GlobalBytes: 1000, InSyncBytes: 1000, NeedTotalItems: 4},
			want:   "99.9%",
		},
		{
			name:   "99.96% clamps down to 99.9% without rounding up",
			folder: client.FolderDBStatus{State: "syncing", GlobalBytes: 10000, InSyncBytes: 9996, NeedBytes: 4, NeedTotalItems: 1},
			want:   "99.9%",
		},
		{
			name:   "zero-byte folder with item ratio",
			folder: client.FolderDBStatus{State: "syncing", GlobalTotalItems: 10, NeedTotalItems: 3},
			want:   "70.0%",
		},
		{
			name:   "pending deletes when global empty",
			folder: client.FolderDBStatus{State: "syncing", NeedTotalItems: 2},
			want:   "0.0%",
		},
	}
	for _, tc := range syncCases {
		if got := formatFolderSync(tc.folder); got != tc.want {
			t.Fatalf("formatFolderSync(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	if got := formatFolderNeed(client.FolderDBStatus{State: ""}); got != "-" {
		t.Fatalf("formatFolderNeed(empty state) = %q, want \"-\"", got)
	}
	if got := formatFolderNeed(client.FolderDBStatus{State: "unknown"}); got != "-" {
		t.Fatalf("formatFolderNeed(unknown state) = %q, want \"-\"", got)
	}
	if got := clampIncompletePercent(100 * (1 - 81.0/100.0)); got != 19.0 {
		t.Fatalf("clampIncompletePercent(100*(1-81/100)) = %v, want 19.0", got)
	}
	if got := clampIncompletePercent(math.NaN()); got != 0 {
		t.Fatalf("clampIncompletePercent(NaN) = %v, want 0", got)
	}
	if got := clampIncompletePercent(math.Inf(1)); got != 99.9 {
		t.Fatalf("clampIncompletePercent(+Inf) = %v, want 99.9", got)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

type cancelAfterCountWriter struct {
	buf    *bytes.Buffer
	substr string
	target int
	cancel context.CancelFunc
}

func (w *cancelAfterCountWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if strings.Count(w.buf.String(), w.substr) >= w.target {
		w.cancel()
	}
	return n, err
}

func TestStatusRenderColumnsAndWatchMode(t *testing.T) {
	// 1. Verify LOCAL column appears only when ReceiveOnlyTotalItems > 0.
	reportWithoutLocal := client.StatusReport{
		DeviceID:      "SELF-ID",
		Version:       "v2.0.0",
		UptimeSeconds: 3*86400 + 4*3600 + 12*60,
		Folders: []client.FolderDBStatus{
			{ID: "docs", Mode: config.FolderModeSync, State: "idle", GlobalBytes: 4096, InSyncBytes: 4096, GlobalTotalItems: 2},
		},
	}
	var out bytes.Buffer
	renderStatusText(&out, reportWithoutLocal)
	text := out.String()
	if !strings.Contains(text, "Uptime:    3d 4h 12m\n") {
		t.Fatalf("unexpected uptime formatting:\n%s", text)
	}
	if strings.Contains(text, "LOCAL") || !strings.Contains(text, "FOLDER") || !strings.Contains(text, "MODE") || !strings.Contains(text, "SYNC") {
		t.Fatalf("unexpected columns without local changes:\n%s", text)
	}

	reportWithLocal := reportWithoutLocal
	reportWithLocal.Folders = []client.FolderDBStatus{
		{ID: "docs", Mode: config.FolderModeSync, State: "idle", GlobalBytes: 4096, InSyncBytes: 4096, GlobalTotalItems: 2},
		{ID: "mirror", Mode: config.FolderModeReceive, State: "idle", GlobalBytes: 4096, InSyncBytes: 4096, GlobalTotalItems: 2, ReceiveOnlyTotalItems: 3, ReceiveOnlyChangedBytes: 2048},
		{ID: "stopped", Mode: config.FolderModeSync, State: ""},
		{ID: "broken", Mode: config.FolderModeSync, State: "error", Error: "marker missing\ncheck\tmount"},
	}
	out.Reset()
	renderStatusText(&out, reportWithLocal)
	rendered := out.String()
	if !strings.Contains(rendered, "LOCAL") || !strings.Contains(rendered, "3 (2.0 KiB)") {
		t.Fatalf("expected LOCAL column with receive-only drift:\n%s", rendered)
	}
	if !strings.Contains(rendered, "marker missing check mount") {
		t.Fatalf("expected multiline/tabbed folder error sanitized onto one row:\n%s", rendered)
	}
	for line := range strings.SplitSeq(rendered, "\n") {
		if strings.HasPrefix(line, "stopped") && (!strings.Contains(line, "unknown") || strings.Contains(line, "100%")) {
			t.Fatalf("stopped folder should render unknown state and '-' sync, got: %q", line)
		}
	}

	// 2. Verify --interval <= 0 fails with exit code 2.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"status", "--socket", "/tmp/unused.sock", "--watch", "--interval", "0s"}, &stdout, &stderr); code != 2 {
		t.Fatalf("status --interval 0s got code %d, want 2 (stderr=%q)", code, stderr.String())
	}

	// 3. Verify --watch computes live rates, clamps negative deltas on restart, emits NDJSON, and exits 0 on cancel.
	socketPath := shortSocketPath(t)
	const apiKey = "watch-test-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		uptime := int64(100 + n*2)
		if n >= 3 {
			// Simulate Syncthing restart: uptime and counters drop.
			uptime = 2
		}
		_ = json.NewEncoder(w).Encode(client.SystemStatus{MyID: "SELF-ID", Uptime: uptime})
	})
	mux.HandleFunc("/rest/system/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SystemVersion{Version: "v2.0.0"})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Load()
		var rx, tx int64
		switch n {
		case 1:
			rx, tx = 1000, 500
		case 2:
			rx, tx = 5000, 1500
		default:
			// Restarted: byte totals reset lower than previous tick.
			rx, tx = 100, 50
		}
		_ = json.NewEncoder(w).Encode(client.ConnectionsResponse{
			Total: client.ConnectionInfo{InBytesTotal: rx, OutBytesTotal: tx},
		})
	})
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.FolderConfigSummary{})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	c, err := client.New(socketPath, apiKey)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	// Test NDJSON output across 3 ticks (initial, increasing delta, restart clamping to 0).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout.Reset()
	stderr.Reset()
	ndjsonWriter := &cancelAfterCountWriter{buf: &stdout, substr: "\n", target: 3, cancel: cancel}
	if code := runStatusWatch(ctx, c, 15*time.Millisecond, true, ndjsonWriter, &stderr); code != 0 {
		t.Fatalf("runStatusWatch json got code %d, want 0 (stderr=%q)", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 NDJSON frames, got %d:\n%s", len(lines), stdout.String())
	}
	var frames []client.StatusReport
	for _, line := range lines {
		var r client.StatusReport
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode NDJSON line %q: %v", line, err)
		}
		frames = append(frames, r)
	}
	if frames[0].InBytesPerSec != nil || frames[0].OutBytesPerSec != nil {
		t.Fatalf("first watch tick should omit rates, got rx=%v tx=%v", frames[0].InBytesPerSec, frames[0].OutBytesPerSec)
	}
	if frames[1].InBytesPerSec == nil || *frames[1].InBytesPerSec <= 0 || frames[1].OutBytesPerSec == nil || *frames[1].OutBytesPerSec <= 0 {
		t.Fatalf("second watch tick expected positive rates, got rx=%v tx=%v", frames[1].InBytesPerSec, frames[1].OutBytesPerSec)
	}
	if frames[2].InBytesPerSec == nil || *frames[2].InBytesPerSec != 0 || frames[2].OutBytesPerSec == nil || *frames[2].OutBytesPerSec != 0 {
		t.Fatalf("restart tick expected clamped 0 rates, got rx=%v tx=%v", frames[2].InBytesPerSec, frames[2].OutBytesPerSec)
	}

	// Test non-TTY text watch output contains no ANSI escape sequences and prints live rate suffix.
	calls.Store(0)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	stdout.Reset()
	stderr.Reset()
	textWriter := &cancelAfterCountWriter{buf: &stdout, substr: "Transfer:", target: 2, cancel: cancel2}
	if code := runStatusWatch(ctx2, c, 15*time.Millisecond, false, textWriter, &stderr); code != 0 {
		t.Fatalf("runStatusWatch text got code %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b[") {
		t.Fatalf("non-TTY watch output must not contain ANSI escapes:\n%q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "/s)") {
		t.Fatalf("expected live transfer rate suffix on second text frame:\n%s", stdout.String())
	}

	// Test text write failure exits with code 1 cleanly rather than looping forever.
	calls.Store(0)
	stderr.Reset()
	if code := runStatusWatch(context.Background(), c, 15*time.Millisecond, false, failingWriter{}, &stderr); code != 1 {
		t.Fatalf("runStatusWatch on failing writer got code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "broken pipe") {
		t.Fatalf("expected write error diagnostic on stderr, got %q", stderr.String())
	}
}

func TestStatusWatchTransientMidWatchErrorRecovery(t *testing.T) {
	socketPath := shortSocketPath(t)
	const apiKey = "watch-recovery-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 2 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(client.SystemStatus{MyID: "SELF-ID", Uptime: int64(100 + n)})
	})
	mux.HandleFunc("/rest/system/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SystemVersion{Version: "v2.0.0"})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Load()
		_ = json.NewEncoder(w).Encode(client.ConnectionsResponse{
			Total: client.ConnectionInfo{
				InBytesTotal:  int64(n) * 4096,
				OutBytesTotal: int64(n) * 2048,
			},
		})
	})
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.FolderConfigSummary{})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	c, err := client.New(socketPath, apiKey)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	w := &cancelAfterCountWriter{buf: &stdout, substr: "\n", target: 3, cancel: cancel}
	if code := runStatusWatch(ctx, c, 15*time.Millisecond, true, w, &stderr); code != 0 {
		t.Fatalf("runStatusWatch recovery got code %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: query status:") {
		t.Fatalf("expected mid-watch warning on stderr, got %q", stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 rendered frames around transient error, got %d:\n%s", len(lines), stdout.String())
	}
	var frames []client.StatusReport
	for _, line := range lines {
		var r client.StatusReport
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode NDJSON frame: %v", err)
		}
		frames = append(frames, r)
	}
	// Frame 0: initial (no rate). Tick 2 errored and reset hasPrev.
	// Frame 1 (tick 3): first frame after recovery MUST omit rate instead of using stale delta.
	// Frame 2 (tick 4): resumes computing live positive rates.
	if frames[0].InBytesPerSec != nil || frames[0].OutBytesPerSec != nil {
		t.Fatalf("initial frame should omit rates, got %+v", frames[0])
	}
	if frames[1].InBytesPerSec != nil || frames[1].OutBytesPerSec != nil {
		t.Fatalf("post-recovery frame should reset baseline and omit rates, got rx=%v tx=%v", frames[1].InBytesPerSec, frames[1].OutBytesPerSec)
	}
	if frames[2].InBytesPerSec == nil || *frames[2].InBytesPerSec <= 0 || frames[2].OutBytesPerSec == nil || *frames[2].OutBytesPerSec <= 0 {
		t.Fatalf("frame after recovery should resume positive rates, got rx=%v tx=%v", frames[2].InBytesPerSec, frames[2].OutBytesPerSec)
	}
}

func TestFormatPeerSyncAndPeersCLIOutput(t *testing.T) {
	cases := []struct {
		name string
		peer client.PeerStatus
		want string
	}{
		{
			name: "paused peer",
			peer: client.PeerStatus{Paused: true, Completion: 100},
			want: "-",
		},
		{
			name: "remote paused",
			peer: client.PeerStatus{RemoteState: "paused", Completion: 100},
			want: "-",
		},
		{
			name: "not sharing",
			peer: client.PeerStatus{RemoteState: "notSharing", Completion: 100},
			want: "-",
		},
		{
			name: "aggregate no shared folders (all zeros)",
			peer: client.PeerStatus{RemoteState: "unknown"},
			want: "-",
		},
		{
			name: "aggregate synced 100% with Syncthing unknown remoteState",
			peer: client.PeerStatus{Completion: 100, GlobalBytes: 4096, GlobalItems: 3, RemoteState: "unknown"},
			want: "100%",
		},
		{
			name: "in progress with bytes",
			peer: client.PeerStatus{Completion: 84.3, GlobalBytes: 2000000000, NeedBytes: 310 * 1024 * 1024, NeedItems: 10, RemoteState: "unknown"},
			want: "84.3% (310.0 MiB)",
		},
		{
			name: "0-byte pending items clamp 100 to 99.9%",
			peer: client.PeerStatus{Completion: 100, GlobalBytes: 4096, NeedBytes: 0, NeedItems: 4, RemoteState: "unknown"},
			want: "99.9% (4 items)",
		},
		{
			name: "pending single delete",
			peer: client.PeerStatus{Completion: 95, GlobalBytes: 4096, NeedBytes: 0, NeedDeletes: 1, RemoteState: "unknown"},
			want: "95.0% (1 item)",
		},
		{
			name: "0% synced with pending bytes",
			peer: client.PeerStatus{Completion: 0, GlobalBytes: 1048576, NeedBytes: 1048576, NeedItems: 2, RemoteState: "unknown"},
			want: "0.0% (1.0 MiB)",
		},
	}
	for _, tc := range cases {
		if got := formatPeerSync(tc.peer); got != tc.want {
			t.Fatalf("formatPeerSync(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	socketPath := shortSocketPath(t)
	const apiKey = "peers-cli-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SystemStatus{MyID: "SELF-ID"})
	})
	mux.HandleFunc("/rest/config/devices", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.DeviceConfigSummary{
			{DeviceID: "SELF-ID", Name: "self"},
			{DeviceID: "PEER-1-LONGID", Name: "nas"},
			{DeviceID: "PEER-2-LONGID", Name: "backup"},
		})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.ConnectionsResponse{
			Connections: map[string]client.ConnectionInfo{
				"PEER-1-LONGID": {Connected: true, Address: "10.0.0.2:22000", Type: "tcp-client"},
				"PEER-2-LONGID": {Connected: true, Address: "10.0.0.3:22000", Type: "relay-client"},
			},
		})
	})
	mux.HandleFunc("/rest/db/completion", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("device") == "PEER-1-LONGID" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"completion":  100,
				"globalBytes": 4096,
				"globalItems": 2,
				"needBytes":   0,
				"needItems":   0,
				"needDeletes": 0,
				"remoteState": "unknown",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"completion":  84.3,
			"globalBytes": 2000000000,
			"globalItems": 100,
			"needBytes":   310 * 1024 * 1024,
			"needItems":   4,
			"needDeletes": 1,
			"remoteState": "valid",
		})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"peers", "--socket", socketPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("peers failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "SYNC") ||
		!strings.Contains(stdout.String(), "100%") ||
		!strings.Contains(stdout.String(), "84.3% (310.0 MiB)") {
		t.Fatalf("peers text output missing SYNC completion details:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"peers", "--socket", socketPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("peers --json failed (code %d): %s", code, stderr.String())
	}
	var gotPeers []client.PeerStatus
	if err := json.Unmarshal(stdout.Bytes(), &gotPeers); err != nil {
		t.Fatalf("decode peers json: %v", err)
	}
	if len(gotPeers) != 2 || gotPeers[0].Name != "backup" || gotPeers[0].NeedDeletes != 1 || gotPeers[1].Completion != 100 {
		t.Fatalf("unexpected peers json: %+v", gotPeers)
	}
}

func TestCLIInspectSubcommand(t *testing.T) {
	socketPath := shortSocketPath(t)
	const apiKey = "inspect-cli-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.FolderConfigSummary{
			{ID: "clean", Path: "/srv/clean", Type: "sendreceive"},
			{ID: "mirror", Path: "/srv/mirror", Type: "receiveonly"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("folder") == "clean" {
			_ = json.NewEncoder(w).Encode(client.FolderDBStatus{State: "idle"})
			return
		}
		_ = json.NewEncoder(w).Encode(client.FolderDBStatus{
			State:                   "syncing",
			NeedTotalItems:          4,
			NeedBytes:               4096,
			Errors:                  2,
			ReceiveOnlyTotalItems:   3,
			ReceiveOnlyChangedBytes: 512,
		})
	})
	mux.HandleFunc("/rest/db/need", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"progress": []client.NeedItem{{Name: "video.mp4", Type: "FILE_INFO_TYPE_FILE", Size: 2048}},
			"queued":   []client.NeedItem{{Name: "subdir", Type: "FILE_INFO_TYPE_DIRECTORY"}},
			"rest":     []client.NeedItem{{Name: "gone.txt", Type: "FILE", Deleted: true}},
		})
	})
	mux.HandleFunc("/rest/folder/errors", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folder": "mirror",
			"errors": []client.FolderFileError{{Path: "ro.dat", Error: "read-only file system"}},
		})
	})
	mux.HandleFunc("/rest/db/localchanged", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": []client.NeedItem{
				{Name: "drift.txt", Type: "FILE", Size: 512},
				{Name: "link", Type: "FILE_INFO_TYPE_SYMLINK"},
				{Name: "deleted.txt", Type: "FILE", Deleted: true},
			},
		})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	// 1. Default text output shows findings and truncation notices.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"inspect", "--socket", socketPath, "--limit", "10"}, &stdout, &stderr); code != 0 {
		t.Fatalf("inspect failed (code %d): %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Folder mirror (receive, syncing)",
		"[syncing]", "video.mp4",
		"[queued]", "dir", "subdir",
		"[pending]", "delete", "gone.txt",
		"... and 1 more (use --limit to show more)",
		"ro.dat: read-only file system",
		"[changed]", "drift.txt", "symlink", "link",
		"[deleted]", "deleted.txt",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("inspect output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Folder clean") {
		t.Fatalf("default inspect should omit healthy folders:\n%s", out)
	}

	// 2. Scoped --folder clean shows clean folder summary.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"inspect", "--socket", socketPath, "--folder", "clean"}, &stdout, &stderr); code != 0 {
		t.Fatalf("inspect --folder clean failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Folder clean (sync, idle)") || !strings.Contains(stdout.String(), "No needed items, errors, or local changes.") {
		t.Fatalf("unexpected inspect --folder clean output:\n%s", stdout.String())
	}

	// 3. JSON output contains full structured report.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"inspect", "--socket", socketPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("inspect --json failed (code %d): %s", code, stderr.String())
	}
	var report client.InspectReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode inspect json: %v", err)
	}
	if report.Limit != client.DefaultInspectLimit || len(report.Folders) != 2 || len(report.Folders[1].FileErrors) != 1 {
		t.Fatalf("unexpected inspect json report: %+v", report)
	}

	// 4. Invalid --limit and unexpected positional args return exit 2.
	for _, bad := range [][]string{
		{"inspect", "--socket", socketPath, "--limit", "0"},
		{"inspect", "--socket", socketPath, "--limit", "-5"},
		{"inspect", "--socket", socketPath, "extra-arg"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runCLI(bad, &stdout, &stderr); code != 2 {
			t.Fatalf("inspect %v got code %d, want 2 (stderr=%q)", bad, code, stderr.String())
		}
	}

	// 5. Unpaused folders in inactive states ("unknown", "", detail-less "error", raced "paused")
	// must surface in default inspect rather than claiming all folders are healthy, while
	// intentionally paused folders remain omitted in default inspect.
	inactiveReport := client.InspectReport{
		Limit: client.DefaultInspectLimit,
		Folders: []client.FolderInspect{
			{ID: "paused-ok", Mode: config.FolderModeSync, State: "paused", Paused: true},
			{ID: "stopped-unknown", Mode: config.FolderModeSync, State: "unknown"},
			{ID: "errored-no-detail", Mode: config.FolderModeSend, State: "error"},
			{ID: "raced-paused", Mode: config.FolderModeReceive, State: "paused"},
		},
	}
	stdout.Reset()
	renderInspectText(&stdout, inactiveReport, false)
	inactiveOut := stdout.String()
	if strings.Contains(inactiveOut, "All folders healthy") {
		t.Fatalf("default inspect falsely reported healthy when inactive unpaused folders exist:\n%s", inactiveOut)
	}
	if strings.Contains(inactiveOut, "Folder paused-ok") {
		t.Fatalf("default inspect should omit intentionally paused folder:\n%s", inactiveOut)
	}
	for _, want := range []string{
		"Folder stopped-unknown (sync, unknown)\n  Folder is not running.\n",
		"Folder errored-no-detail (send, error)\n  Folder is in error state.\n",
		"Folder raced-paused (receive, paused)\n  Folder is paused.\n",
	} {
		if !strings.Contains(inactiveOut, want) {
			t.Fatalf("default inspect missing %q:\n%s", want, inactiveOut)
		}
	}

	stdout.Reset()
	renderInspectText(&stdout, client.InspectReport{
		Limit:   client.DefaultInspectLimit,
		Folders: []client.FolderInspect{{ID: "stopped-unknown", Mode: config.FolderModeSync, State: "unknown"}},
	}, true)
	if !strings.Contains(stdout.String(), "Folder is not running.") || strings.Contains(stdout.String(), "No needed items") {
		t.Fatalf("scoped inspect on stopped folder unexpected output:\n%s", stdout.String())
	}
}

func TestCLIRevertAndOverrideSubcommands(t *testing.T) {
	socketPath := shortSocketPath(t)
	const apiKey = "recovery-cli-key"
	if err := os.WriteFile(config.APIKeyPath(socketPath), []byte(apiKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	var posted []string
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.FolderConfigSummary{
			{ID: "send-only", Path: "/srv/send", Type: "sendonly"},
			{ID: "recv-dirty", Path: "/srv/recv-dirty", Type: "receiveonly"},
			{ID: "recv-clean", Path: "/srv/recv-clean", Type: "receiveonly"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("folder") == "recv-dirty" {
			_ = json.NewEncoder(w).Encode(client.FolderDBStatus{State: "idle", ReceiveOnlyTotalItems: 1})
			return
		}
		_ = json.NewEncoder(w).Encode(client.FolderDBStatus{State: "idle", ReceiveOnlyTotalItems: 0})
	})
	mux.HandleFunc("/rest/db/revert", func(w http.ResponseWriter, r *http.Request) {
		posted = append(posted, "revert:"+r.URL.Query().Get("folder"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/rest/db/override", func(w http.ResponseWriter, r *http.Request) {
		posted = append(posted, "override:"+r.URL.Query().Get("folder"))
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	// Missing --folder and unexpected positional args return exit 2.
	for _, bad := range [][]string{
		{"revert", "--socket", socketPath},
		{"override", "--socket", socketPath},
		{"revert", "--socket", socketPath, "--folder", "recv-dirty", "extra"},
		{"override", "--socket", socketPath, "--folder", "send-only", "extra"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runCLI(bad, &stdout, &stderr); code != 2 {
			t.Fatalf("%v got code %d, want 2 (stderr=%q)", bad, code, stderr.String())
		}
	}

	// Clean receive folder exits 0 with no-op message and does NOT post.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"revert", "--socket", socketPath, "--folder", "recv-clean"}, &stdout, &stderr); code != 0 {
		t.Fatalf("revert recv-clean failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no local changes to revert") {
		t.Fatalf("expected no-op message for clean revert, got %q", stdout.String())
	}

	// Wrong mode fails with exit 1 and does NOT post.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"revert", "--socket", socketPath, "--folder", "send-only"}, &stdout, &stderr); code != 1 {
		t.Fatalf("revert send-only got code %d, want 1", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"override", "--socket", socketPath, "--folder", "recv-dirty"}, &stdout, &stderr); code != 1 {
		t.Fatalf("override recv-dirty got code %d, want 1", code)
	}

	// Valid revert and override succeed and post expected endpoints.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"revert", "--socket", socketPath, "--folder", "recv-dirty"}, &stdout, &stderr); code != 0 {
		t.Fatalf("revert recv-dirty failed (code %d): %s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"override", "--socket", socketPath, "--folder", "send-only"}, &stdout, &stderr); code != 0 {
		t.Fatalf("override send-only failed (code %d): %s", code, stderr.String())
	}

	wantPosted := []string{"revert:recv-dirty", "override:send-only"}
	if strings.Join(posted, ",") != strings.Join(wantPosted, ",") {
		t.Fatalf("posted mutations = %v, want %v", posted, wantPosted)
	}
}

func TestHelperInitSubprocess(t *testing.T) {
	dir := os.Getenv("SYNCD_TEST_INIT_DIR")
	if dir == "" {
		return
	}
	os.Exit(runCLI([]string{"init", "--dir", dir}, os.Stdout, os.Stderr))
}

func TestCLIConcurrentInitSubprocessesAgree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cross-process flock test requires Unix")
	}

	const (
		rounds = 4
		procs  = 4
	)

	for round := range rounds {
		dir := filepath.Join(t.TempDir(), "identity")
		start := make(chan struct{})

		type procResult struct {
			id     string
			stderr string
			err    error
		}
		results := make([]procResult, procs)

		var wg sync.WaitGroup
		wg.Add(procs)
		for i := range procs {
			go func(idx int) {
				defer wg.Done()
				<-start
				cmd := exec.Command(os.Args[0], "-test.run=^TestHelperInitSubprocess$")
				cmd.Env = append(os.Environ(), "SYNCD_TEST_INIT_DIR="+dir)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				err := cmd.Run()
				results[idx] = procResult{
					id:     strings.TrimSpace(stdout.String()),
					stderr: stderr.String(),
					err:    err,
				}
			}(i)
		}
		close(start)
		wg.Wait()

		onDiskID, err := identity.LoadKeyPairDeviceID(dir)
		if err != nil {
			t.Fatalf("round %d: on-disk keypair invalid after concurrent subprocess init: %v", round, err)
		}

		createdMsgs := 0
		for i, res := range results {
			if res.err != nil {
				t.Fatalf("round %d proc %d failed: %v (stderr=%q)", round, i, res.err, res.stderr)
			}
			if res.id != onDiskID.String() {
				t.Fatalf("round %d proc %d returned %q, want on-disk ID %q", round, i, res.id, onDiskID.String())
			}
			if strings.Contains(res.stderr, "generated node identity") {
				createdMsgs++
			}
		}
		if createdMsgs != 1 {
			t.Fatalf("round %d: expected exactly 1 subprocess to report identity generation, got %d", round, createdMsgs)
		}
	}
}

func TestCLIConflictsUnreadableSubdirAndTruncatedSkipped(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 conflict scan test requires non-root Unix")
	}

	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	folderRoot := filepath.Join(base, "mixed")
	readableSubdir := filepath.Join(folderRoot, "z-readable")
	if err := os.MkdirAll(filepath.Join(folderRoot, ".stfolder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(readableSubdir, 0o755); err != nil {
		t.Fatal(err)
	}

	conflictFile := filepath.Join(readableSubdir, "doc.sync-conflict-20261214-120000-ABCDEFG.txt")
	if err := os.WriteFile(conflictFile, []byte("conflict"), 0o644); err != nil {
		t.Fatal(err)
	}

	const lockedCount = client.MaxSkippedEntries + 3
	lockedDirs := make([]string, 0, lockedCount)
	for i := range lockedCount {
		d := filepath.Join(folderRoot, fmt.Sprintf("a-locked-%03d", i))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o000); err != nil {
			t.Fatal(err)
		}
		lockedDirs = append(lockedDirs, d)
	}
	t.Cleanup(func() {
		for _, d := range lockedDirs {
			_ = os.Chmod(d, 0o755)
		}
	})

	cfgPath := filepath.Join(base, "config.yaml")
	cfgYAML := "kind: node\nidentity: " + identDir + "\ndata_dir: " + dataDir + "\nfolders:\n  mixed:\n    path: " + folderRoot + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Text mode: exits 0, prints discovered conflict to stdout, prints bounded skipped warnings
	// and truncation notice to stderr.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"conflicts", "-c", cfgPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("conflicts text mode failed (code %d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "z-readable/doc.sync-conflict-20261214-120000-ABCDEFG.txt") {
		t.Fatalf("stdout missing discovered conflict: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning: skipped \"mixed\"") {
		t.Fatalf("stderr missing skipped warning: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: 3 additional skipped path(s) omitted") {
		t.Fatalf("stderr missing truncation warning: %q", stderr.String())
	}

	// JSON mode: includes discovered conflict, capped skipped slice, and skipped_truncated count.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"conflicts", "-c", cfgPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("conflicts --json failed (code %d): %s", code, stderr.String())
	}
	var report client.ConflictReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode conflicts --json: %v (raw=%q)", err, stdout.String())
	}
	if len(report.Conflicts) != 1 || report.Conflicts[0].RelPath != "z-readable/doc.sync-conflict-20261214-120000-ABCDEFG.txt" {
		t.Fatalf("JSON conflicts got %+v", report.Conflicts)
	}
	if len(report.Skipped) != client.MaxSkippedEntries || report.SkippedTruncated != 3 {
		t.Fatalf("JSON skipped got len=%d truncated=%d, want len=%d truncated=3",
			len(report.Skipped), report.SkippedTruncated, client.MaxSkippedEntries)
	}
}
