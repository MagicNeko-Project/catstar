package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/heal"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

func TestCLIValidateCheckStatusVersion(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "netheal.yaml")
	statePath := filepath.Join(dir, "state.json")

	cfgYAML := "state_file: " + statePath + "\n" +
		"probes:\n" +
		"  - name: local-tcp\n" +
		"    type: tcp\n" +
		"    target: " + ln.Addr().String() + "\n" +
		"    timeout: 2s\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// 1. version
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "commit:") {
		t.Errorf("unexpected version output: %q", out.String())
	}

	// 2. validate (valid)
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"validate", "--config", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("validate exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Configuration valid: 1 probe(s)") {
		t.Errorf("unexpected validate output: %q", out.String())
	}

	// 3. validate (invalid)
	badCfgPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badCfgPath, []byte("unknown_key: true\n"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"validate", "--config", badCfgPath}, &out, &errBuf); code != 1 {
		t.Fatalf("expected invalid config exit 1, got %d", code)
	}

	// 4. check --json (online)
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"check", "--config", cfgPath, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("check exited %d: %s", code, errBuf.String())
	}
	var cycle probe.CycleResult
	if err := json.Unmarshal(out.Bytes(), &cycle); err != nil {
		t.Fatalf("unmarshal check JSON: %v (%s)", err, out.String())
	}
	if !cycle.Online || cycle.Passed != 1 {
		t.Errorf("unexpected check result: %+v", cycle)
	}

	// 5. check (offline -> exit 1)
	_ = ln.Close()
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"check", "--config", cfgPath}, &out, &errBuf); code != 1 {
		t.Fatalf("expected offline check exit 1, got %d (stdout=%s)", code, out.String())
	}
	if !strings.Contains(out.String(), "OFFLINE") {
		t.Errorf("expected OFFLINE summary, got %q", out.String())
	}

	// 6. status --json (missing state file -> clean healthy)
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"status", "--config", cfgPath, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("status exited %d: %s", code, errBuf.String())
	}
	var rep statusReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
	if rep.StateFileExists || rep.State.Phase != heal.PhaseHealthy || rep.RebootBudget == nil || !rep.RebootBudget.Allowed {
		t.Errorf("unexpected initial status report: %+v", rep)
	}
	if !strings.Contains(out.String(), `"window": "1h0m0s"`) {
		t.Errorf("expected human-readable duration string in status JSON, got: %s", out.String())
	}

	// 7. status text with persisted state from a previous boot
	st := heal.NewState()
	st.BootID = "prior-boot-id"
	st.Phase = heal.PhaseCircuitOpen
	st.CircuitReason = "reboot budget exhausted"
	st.ConsecutiveFailures = 4
	st.LastCheckAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := heal.SaveStateAtomic(statePath, st); err != nil {
		t.Fatalf("SaveStateAtomic: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"status", "--state", statePath}, &out, &errBuf); code != 0 {
		t.Fatalf("status --state exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "circuit_open") || !strings.Contains(out.String(), "reboot budget exhausted") || !strings.Contains(out.String(), "previous boot") {
		t.Errorf("unexpected status text output: %q", out.String())
	}

	// 8. unknown subcommand -> exit 2
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for unknown subcommand, got %d", code)
	}

	// 9. shipped example config must always validate cleanly
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"validate", "--config", filepath.Join("..", "..", "netheal.example.yaml")}, &out, &errBuf); code != 0 {
		t.Fatalf("example config failed validation (code %d): %s", code, errBuf.String())
	}
}

func TestRunDaemonDryRunAndValidationErrors(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "netheal.yaml")
	statePath := filepath.Join(dir, "state.json")
	cfgYAML := "state_file: " + statePath + "\n" +
		"monitor:\n" +
		"  interval: 50ms\n" +
		"  boot_grace: 0s\n" +
		"probes:\n" +
		"  - name: local-tcp\n" +
		"    type: tcp\n" +
		"    target: " + ln.Addr().String() + "\n" +
		"    timeout: 1s\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Invalid logging flag -> exit 2.
	var errBuf bytes.Buffer
	if code := runDaemon(context.Background(), []string{"--config", cfgPath, "--log-level", "verbose"}, &errBuf); code != 2 {
		t.Fatalf("invalid log level exited %d, want 2", code)
	}

	// Missing config -> exit 1.
	errBuf.Reset()
	if code := runDaemon(context.Background(), []string{"--config", filepath.Join(dir, "missing.yaml")}, &errBuf); code != 1 {
		t.Fatalf("missing config exited %d, want 1", code)
	}

	// Live --dry-run with JSON logs canceled cleanly after initial probe cycle -> exit 0, no state file created.
	errBuf.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	code := runDaemon(ctx, []string{"--config", cfgPath, "--dry-run", "--log-format", "json", "--log-level", "debug"}, &errBuf)
	if code != 0 {
		t.Fatalf("dry-run exited %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), `"msg":"netheal started"`) {
		t.Errorf("expected JSON startup log, got: %s", errBuf.String())
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("dry-run must not write state file, stat err=%v", err)
	}
}
