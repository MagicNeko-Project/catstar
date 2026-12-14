package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
		{"conflicts", "-c", relayCfgPath},
		{"rescan", "-c", relayCfgPath},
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
