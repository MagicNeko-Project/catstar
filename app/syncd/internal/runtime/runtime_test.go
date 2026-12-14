package runtime

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

func createStubExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("create stub executable %s: %v", name, err)
	}
	return p
}

func TestPrepareRuntimeMountSafetyAndIdempotentStignore(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	sockDir, err := os.MkdirTemp("", "sd-*")
	if err != nil {
		t.Fatalf("create short socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socketPath := filepath.Join(sockDir, "a.sock")

	mountedFolder := filepath.Join(base, "mounted")
	unmountedFolder := filepath.Join(base, "unmounted")
	missingMarkerFolder := filepath.Join(base, "no-marker")
	unmanagedFolder := filepath.Join(base, "unmanaged")

	localID, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName)
	if err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}

	// Set up mounted folder with .stfolder
	if err := os.MkdirAll(filepath.Join(mountedFolder, stfolderMarker), 0o755); err != nil {
		t.Fatal(err)
	}
	// Set up missingMarkerFolder WITHOUT .stfolder
	if err := os.MkdirAll(missingMarkerFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	// Set up unmanagedFolder WITH .stfolder and a user-authored .stignore
	if err := os.MkdirAll(filepath.Join(unmanagedFolder, stfolderMarker), 0o755); err != nil {
		t.Fatal(err)
	}
	userIgnoreContent := []byte("// user custom ignore\n*.bak\n")
	if err := os.WriteFile(filepath.Join(unmanagedFolder, stignoreFilename), userIgnoreContent, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
control:
  socket: ` + socketPath + `
folders:
  mounted:
    path: ` + mountedFolder + `
    ignore:
      - ".DS_Store"
      - "*.tmp"
  unmounted:
    path: ` + unmountedFolder + `
    ignore:
      - "*.tmp"
  nomarker:
    path: ` + missingMarkerFolder + `
    ignore:
      - "*.tmp"
  unmanaged:
    path: ` + unmanagedFolder + `
`))
	if err != nil {
		t.Fatalf("Parse config: %v", err)
	}

	var warnBuf bytes.Buffer
	prepared, err := PrepareRuntime(cfg, runtimeDir, &warnBuf)
	if err != nil {
		t.Fatalf("PrepareRuntime failed: %v", err)
	}
	if prepared.LocalDeviceID != localID {
		t.Fatalf("LocalDeviceID got %s, want %s", prepared.LocalDeviceID, localID)
	}

	// Verify symlinks in runtime dir
	for _, fn := range []string{identity.CertFilename, identity.KeyFilename} {
		target, err := os.Readlink(filepath.Join(runtimeDir, fn))
		if err != nil {
			t.Fatalf("Readlink %s: %v", fn, err)
		}
		want := filepath.Join(identDir, fn)
		if target != want {
			t.Fatalf("symlink %s -> %q, want %q", fn, target, want)
		}
	}

	// Verify config.xml mode 0600 and API key file mode 0600
	cfgInfo, err := os.Stat(prepared.ConfigXMLPath)
	if err != nil || cfgInfo.Mode().Perm() != 0o600 {
		t.Fatalf("config.xml stat/perm error: info=%v err=%v", cfgInfo, err)
	}
	keyInfo, err := os.Stat(prepared.APIKeyPath)
	if err != nil || keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("api.key stat/perm error: info=%v err=%v", keyInfo, err)
	}
	keyBytes, err := os.ReadFile(prepared.APIKeyPath)
	if err != nil || strings.TrimSpace(string(keyBytes)) != prepared.APIKey || len(prepared.APIKey) != 64 {
		t.Fatalf("unexpected api key file contents: %q vs %q", string(keyBytes), prepared.APIKey)
	}

	// Verify mount safety: unmounted folder was NOT created, nomarker got NO .stignore
	if _, err := os.Stat(unmountedFolder); !os.IsNotExist(err) {
		t.Fatal("PrepareRuntime must never create missing folder directories")
	}
	if _, err := os.Stat(filepath.Join(missingMarkerFolder, stignoreFilename)); !os.IsNotExist(err) {
		t.Fatal("PrepareRuntime must never write .stignore when .stfolder is absent")
	}
	if !strings.Contains(warnBuf.String(), "unmounted") || !strings.Contains(warnBuf.String(), "nomarker") {
		t.Fatalf("expected warnings for skipped folders, got %q", warnBuf.String())
	}

	// Verify user-authored .stignore untouched when ignore list is empty
	gotUserIgnore, err := os.ReadFile(filepath.Join(unmanagedFolder, stignoreFilename))
	if err != nil || !bytes.Equal(gotUserIgnore, userIgnoreContent) {
		t.Fatalf("unmanaged .stignore was modified: got %q", string(gotUserIgnore))
	}

	// Verify managed .stignore uses Syncthing '//' comment syntax and is idempotent (preserves mtime)
	mountedIgnorePath := filepath.Join(mountedFolder, stignoreFilename)
	gotManaged, err := os.ReadFile(mountedIgnorePath)
	if err != nil {
		t.Fatalf("read managed .stignore: %v", err)
	}
	wantManaged := managedIgnoreHeader + ".DS_Store\n*.tmp\n"
	if string(gotManaged) != wantManaged {
		t.Fatalf("managed .stignore got %q, want %q", string(gotManaged), wantManaged)
	}

	pastTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(mountedIgnorePath, pastTime, pastTime); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntime(cfg, runtimeDir, nil); err != nil {
		t.Fatalf("second PrepareRuntime failed: %v", err)
	}
	afterInfo, err := os.Stat(mountedIgnorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(pastTime) {
		t.Fatalf("unchanged .stignore was rewritten unnecessarily (mtime %v != %v)", afterInfo.ModTime(), pastTime)
	}

	// Removing all ignores from YAML should clean up previously managed .stignore
	f := cfg.Folders["mounted"]
	f.Ignore = nil
	cfg.Folders["mounted"] = f
	if _, err := PrepareRuntime(cfg, runtimeDir, nil); err != nil {
		t.Fatalf("PrepareRuntime after clearing ignores failed: %v", err)
	}
	if _, err := os.Stat(mountedIgnorePath); !os.IsNotExist(err) {
		t.Fatal("expected managed .stignore to be removed when ignore list becomes empty")
	}
}

func TestPrepareRuntimeRejectsRuntimeEqualIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")
	dataDir := filepath.Join(t.TempDir(), "data")
	if _, _, err := identity.EnsureIdentity(dir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + dir + `
data_dir: ` + dataDir + `
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntime(cfg, dir, nil); err == nil {
		t.Fatal("expected error when runtime_dir equals identity directory")
	}
	if _, err := PrepareRuntime(cfg, dataDir, nil); err == nil {
		t.Fatal("expected error when runtime_dir equals data_dir")
	}

	// Plan-level containment check rejects env-resolved runtime_dir overlapping folders,
	// identity, data_dir, versioning.path, or filesystem root before any files are written.
	folderRoot := filepath.Join(t.TempDir(), "notes")
	versionRoot := filepath.Join(t.TempDir(), "versions")
	cfgWithFolder, err := config.ParseNode([]byte(`
kind: node
identity: ` + dir + `
data_dir: ` + dataDir + `
folders:
  notes:
    path: ` + folderRoot + `
    versioning:
      type: simple
      path: ` + versionRoot + `
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, badRuntime := range []string{
		filepath.Join(folderRoot, ".runtime"),
		filepath.Dir(folderRoot),
		filepath.Join(dir, "runtime"),
		filepath.Dir(dataDir),
		filepath.Join(versionRoot, "rt"),
		"/",
	} {
		if _, err := PlanRuntime(cfgWithFolder, badRuntime, nil); err == nil {
			t.Fatalf("PlanRuntime unexpectedly accepted overlapping/root runtime_dir %q", badRuntime)
		}
		if _, err := PrepareRuntime(cfgWithFolder, badRuntime, nil); err == nil {
			t.Fatalf("PrepareRuntime unexpectedly accepted overlapping/root runtime_dir %q", badRuntime)
		}
	}

	// Pre-existing runtime_dir with loose 0755 mode must be hardened to 0700.
	looseRuntime := filepath.Join(t.TempDir(), "loose-runtime")
	if err := os.MkdirAll(looseRuntime, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntime(cfg, looseRuntime, nil); err != nil {
		t.Fatalf("PrepareRuntime on pre-existing runtime_dir failed: %v", err)
	}
	info, err := os.Stat(looseRuntime)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("runtime_dir mode got %#o, want 0700", perm)
	}
}

func TestInitFoldersCreatesMarkersAndStignore(t *testing.T) {
	base := t.TempDir()
	folderA := filepath.Join(base, "a")
	folderB := filepath.Join(base, "b")
	if err := os.MkdirAll(folderB, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + filepath.Join(base, "id") + `
data_dir: ` + filepath.Join(base, "data") + `
folders:
  alpha:
    path: ` + folderA + `
    ignore: ["*.tmp"]
  beta:
    path: ` + folderB + `
`))
	if err != nil {
		t.Fatal(err)
	}

	results, err := InitFolders(cfg)
	if err != nil {
		t.Fatalf("InitFolders failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if !results[0].CreatedDir || !results[0].CreatedMarker || !results[0].UpdatedIgnore {
		t.Fatalf("unexpected alpha result: %+v", results[0])
	}
	if results[1].CreatedDir || !results[1].CreatedMarker || results[1].UpdatedIgnore {
		t.Fatalf("unexpected beta result: %+v", results[1])
	}

	// Second run is a complete no-op
	results2, err := InitFolders(cfg)
	if err != nil {
		t.Fatalf("second InitFolders failed: %v", err)
	}
	for _, r := range results2 {
		if r.CreatedDir || r.CreatedMarker || r.UpdatedIgnore {
			t.Fatalf("expected idempotent second run, got %+v", r)
		}
	}
}

func TestBuildSyncthingExecAndRelayExec(t *testing.T) {
	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeSyncthing := createStubExecutable(t, binDir, "syncthing")
	fakeRelay := createStubExecutable(t, binDir, "strelaysrv")

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + filepath.Join(base, "id") + `
data_dir: ` + filepath.Join(base, "data") + `
binary: ` + fakeSyncthing + `
`))
	if err != nil {
		t.Fatal(err)
	}

	prepared := PreparedRuntime{
		RuntimeDir: filepath.Join(base, "runtime"),
		APIKey:     "deadbeef",
	}
	spec, err := BuildSyncthingExec(cfg, prepared, []string{
		"PATH=/usr/bin",
		"STCONFDIR=/hijack",
		"STGUIAPIKEY=stale",
		"STNOUPGRADE=0",
		"STPAUSED=1",
		"STPROFILER=0.0.0.0:6060",
		"STMONITORED=yes",
		"STAUDIT=1",
		"STAUDITFILE=/tmp/audit.log",
		"STGUIASSETS=/tmp/gui-assets",
		"STTRACE=connections",
	})
	if err != nil {
		t.Fatalf("BuildSyncthingExec: %v", err)
	}
	wantArgv := []string{
		fakeSyncthing,
		"serve",
		"--config=" + prepared.RuntimeDir,
		"--data=" + cfg.DataDir,
		"--no-browser",
		"--no-restart",
		"--no-upgrade",
		"--logfile=-",
	}
	if !slices.Equal(spec.Argv, wantArgv) {
		t.Fatalf("syncthing argv got %v, want %v", spec.Argv, wantArgv)
	}
	if slices.Contains(spec.Argv, "--no-port-probing") {
		t.Fatalf("v2-only --no-port-probing flag must not be in argv: %v", spec.Argv)
	}
	for _, stripped := range []string{
		"STCONFDIR=/hijack",
		"STGUIAPIKEY=stale",
		"STPAUSED=1",
		"STPROFILER=0.0.0.0:6060",
		"STMONITORED=yes",
		"STAUDIT=1",
		"STAUDITFILE=/tmp/audit.log",
		"STGUIASSETS=/tmp/gui-assets",
	} {
		if slices.Contains(spec.Env, stripped) {
			t.Fatalf("ambient %s was not stripped: %v", stripped, spec.Env)
		}
	}
	for _, wantEnv := range []string{"STNOUPGRADE=1", "STLOGFILE=-", "STNOPORTPROBING=1", "STGUIAPIKEY=deadbeef", "STTRACE=connections"} {
		if !slices.Contains(spec.Env, wantEnv) {
			t.Fatalf("expected %s in env: %v", wantEnv, spec.Env)
		}
	}

	// Missing relay identity error must recommend `syncd init --kind relay --dir`.
	missingRelayCfg, err := config.ParseRelay([]byte(`
kind: relay
identity: ` + filepath.Join(base, "missing-relay-identity") + `
binary: ` + fakeRelay + `
`))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = BuildRelayExec(missingRelayCfg, []string{"PATH=/usr/bin"})
	if err == nil || !strings.Contains(err.Error(), "syncd init --kind relay --dir") || strings.Contains(err.Error(), "--cn") || strings.Contains(err.Error(), "--relay") {
		t.Fatalf("unexpected missing relay identity error: %v", err)
	}

	// Relay exec verification
	relayIdentityDir := filepath.Join(base, "relay-identity")
	wantRelayID, _, err := identity.EnsureIdentity(relayIdentityDir, identity.RelayCommonName)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(base, "relay.token")
	if err := os.WriteFile(tokenFile, []byte("private-relay-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relayCfg, err := config.ParseRelay([]byte(`
kind: relay
identity: ` + relayIdentityDir + `/
listen: 0.0.0.0:22067
ext_address: relay.example.com:22067
protocol: tcp4
token_file: ` + tokenFile + `
limits:
  per_session: 10MB/s
  global: 50MB/s
binary: ` + fakeRelay + `
`))
	if err != nil {
		t.Fatal(err)
	}
	relaySpec, gotRelayID, err := BuildRelayExec(relayCfg, []string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatalf("BuildRelayExec: %v", err)
	}
	if gotRelayID != wantRelayID {
		t.Fatalf("BuildRelayExec relay ID = %s, want %s", gotRelayID, wantRelayID)
	}
	for _, mustHave := range []string{
		"-keys=" + relayIdentityDir,
		"-pools=",
		"-status-srv=",
		"-nat=false",
		"-token=private-relay-secret",
		"-per-session-rate=10000000",
		"-global-rate=50000000",
		"-ext-address=relay.example.com:22067",
	} {
		if !slices.Contains(relaySpec.Argv, mustHave) {
			t.Fatalf("relay argv missing %q: %v", mustHave, relaySpec.Argv)
		}
	}
	redacted := RedactedArgv(relaySpec.Argv)
	if slices.Contains(redacted, "-token=private-relay-secret") || !slices.Contains(redacted, "-token=REDACTED") {
		t.Fatalf("RedactedArgv did not redact relay token: %v", redacted)
	}
}

func TestPlanRuntimeHasZeroSideEffects(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	sockDir, err := os.MkdirTemp("", "sd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socketPath := filepath.Join(sockDir, "a.sock")
	folderPath := filepath.Join(base, "notes")

	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(folderPath, stfolderMarker), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
control:
  socket: ` + socketPath + `
folders:
  notes:
    path: ` + folderPath + `
    ignore:
      - "*.tmp"
`))
	if err != nil {
		t.Fatal(err)
	}

	var warnBuf bytes.Buffer
	planned, err := PlanRuntime(cfg, runtimeDir, &warnBuf)
	if err != nil {
		t.Fatalf("PlanRuntime failed: %v", err)
	}
	if planned.RuntimeDir != runtimeDir || planned.ConfigXMLPath != filepath.Join(runtimeDir, configXMLFilename) {
		t.Fatalf("unexpected planned paths: %+v", planned)
	}
	if planned.APIKeyPath != config.APIKeyPath(socketPath) || planned.APIKey != "" {
		t.Fatalf("unexpected planned API key state: %+v", planned)
	}

	for _, mustNotExist := range []string{
		runtimeDir,
		dataDir,
		config.APIKeyPath(socketPath),
		filepath.Join(folderPath, stignoreFilename),
	} {
		if _, err := os.Stat(mustNotExist); !os.IsNotExist(err) {
			t.Fatalf("PlanRuntime unexpectedly created %q (stat err=%v)", mustNotExist, err)
		}
	}
}

func TestUnmanagedStignoreRefusesOverwriteWhenPatternsSet(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	folderPath := filepath.Join(base, "notes")

	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(folderPath, stfolderMarker), 0o755); err != nil {
		t.Fatal(err)
	}

	ignorePath := filepath.Join(folderPath, stignoreFilename)
	handAuthored := []byte("// hand-authored exclusions\nsecrets/\n*.bak\n")
	if err := os.WriteFile(ignorePath, handAuthored, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
folders:
  notes:
    path: ` + folderPath + `
    ignore:
      - "*.tmp"
`))
	if err != nil {
		t.Fatal(err)
	}

	// PlanRuntime, PrepareRuntime, and InitFolders must all fail closed and leave .stignore untouched.
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"PlanRuntime", func() error { _, err := PlanRuntime(cfg, runtimeDir, nil); return err }},
		{"PrepareRuntime", func() error { _, err := PrepareRuntime(cfg, runtimeDir, nil); return err }},
		{"InitFolders", func() error { _, err := InitFolders(cfg); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded on unmanaged .stignore with YAML patterns", tc.name)
			}
			if !strings.Contains(err.Error(), "unmanaged") || !strings.Contains(err.Error(), "merge") {
				t.Fatalf("%s error missing merge guidance: %v", tc.name, err)
			}
			got, readErr := os.ReadFile(ignorePath)
			if readErr != nil || !bytes.Equal(got, handAuthored) {
				t.Fatalf("%s modified unmanaged .stignore: got %q (err=%v)", tc.name, string(got), readErr)
			}
		})
	}

	// PrepareRuntime must fail before creating runtime_dir when unmanaged .stignore is detected.
	if _, err := os.Stat(runtimeDir); !os.IsNotExist(err) {
		t.Fatalf("PrepareRuntime created %q despite unmanaged .stignore failure", runtimeDir)
	}

	// An empty/whitespace-only .stignore has no rules to lose and can be adopted cleanly.
	if err := os.WriteFile(ignorePath, []byte("  \n\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntime(cfg, runtimeDir, nil); err != nil {
		t.Fatalf("PrepareRuntime failed to adopt whitespace-only .stignore: %v", err)
	}
	gotAdopted, err := os.ReadFile(ignorePath)
	if err != nil {
		t.Fatal(err)
	}
	wantAdopted := managedIgnoreHeader + "*.tmp\n"
	if string(gotAdopted) != wantAdopted {
		t.Fatalf("adopted .stignore got %q, want %q", string(gotAdopted), wantAdopted)
	}
}

func TestInitFoldersPreflightsUnmanagedStignoreWithoutPartialWrites(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	alphaPath := filepath.Join(base, "alpha")
	betaPath := filepath.Join(base, "beta")

	if err := os.MkdirAll(betaPath, 0o755); err != nil {
		t.Fatal(err)
	}
	betaIgnore := filepath.Join(betaPath, stignoreFilename)
	handAuthored := []byte("secrets/\n")
	if err := os.WriteFile(betaIgnore, handAuthored, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
folders:
  alpha:
    path: ` + alphaPath + `
    ignore:
      - "*.tmp"
  beta:
    path: ` + betaPath + `
    ignore:
      - "*.bak"
`))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := InitFolders(cfg); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged .stignore error from InitFolders, got %v", err)
	}
	if _, err := os.Stat(alphaPath); !os.IsNotExist(err) {
		t.Fatalf("InitFolders created earlier folder %q despite preflight failure", alphaPath)
	}
	if _, err := os.Stat(filepath.Join(betaPath, stfolderMarker)); !os.IsNotExist(err) {
		t.Fatalf("InitFolders created .stfolder in %q despite unmanaged .stignore failure", betaPath)
	}
	got, err := os.ReadFile(betaIgnore)
	if err != nil || !bytes.Equal(got, handAuthored) {
		t.Fatalf("InitFolders modified unmanaged .stignore: got %q (err=%v)", string(got), err)
	}
}

func TestSymlinkStignoreRefusedWhenPatternsSetAndPreservedWhenEmpty(t *testing.T) {
	base := t.TempDir()
	identDir := filepath.Join(base, "identity")
	dataDir := filepath.Join(base, "data")
	runtimeDir := filepath.Join(base, "runtime")
	folderPath := filepath.Join(base, "notes")

	if _, _, err := identity.EnsureIdentity(identDir, identity.DefaultNodeCommonName); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(folderPath, stfolderMarker), 0o755); err != nil {
		t.Fatal(err)
	}

	ignorePath := filepath.Join(folderPath, stignoreFilename)
	danglingTarget := filepath.Join(base, "unmounted-dotfiles-ignore")
	if err := os.Symlink(danglingTarget, ignorePath); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	cfgWithPatterns, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
folders:
  notes:
    path: ` + folderPath + `
    ignore:
      - "*.tmp"
`))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := PrepareRuntime(cfgWithPatterns, runtimeDir, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal error, got %v", err)
	}
	if target, err := os.Readlink(ignorePath); err != nil || target != danglingTarget {
		t.Fatalf("dangling .stignore symlink was altered: target=%q err=%v", target, err)
	}

	// Even when a symlink points to a file containing the managed header, empty YAML ignore
	// must preserve the symlink rather than removing it.
	managedTarget := filepath.Join(base, "external-managed-ignore")
	if err := os.WriteFile(managedTarget, []byte(managedIgnoreHeader+"*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ignorePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(managedTarget, ignorePath); err != nil {
		t.Fatal(err)
	}

	cfgEmptyIgnore, err := config.ParseNode([]byte(`
kind: node
identity: ` + identDir + `
data_dir: ` + dataDir + `
runtime_dir: ` + runtimeDir + `
folders:
  notes:
    path: ` + folderPath + `
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntime(cfgEmptyIgnore, runtimeDir, nil); err != nil {
		t.Fatalf("PrepareRuntime failed with symlink .stignore and empty ignore: %v", err)
	}
	if target, err := os.Readlink(ignorePath); err != nil || target != managedTarget {
		t.Fatalf("symlink .stignore was removed or modified when ignore was empty: target=%q err=%v", target, err)
	}
}
