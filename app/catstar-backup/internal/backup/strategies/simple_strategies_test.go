package strategies

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

func TestTestEngine_Success(t *testing.T) {
	testEngine := NewTestEngine("test_job", 0, discardLogger())

	if testEngine.Name() != "test_job" {
		t.Fatalf("expected job name 'test_job', got %q", testEngine.Name())
	}

	if err := testEngine.Execute(context.Background()); err != nil {
		t.Fatalf("expected test engine execution to succeed, got %v", err)
	}
}

func TestTestEngine_FailureInjection(t *testing.T) {
	testEngine := NewTestEngine("test_fail_job", 42, discardLogger())

	err := testEngine.Execute(context.Background())
	if err == nil {
		t.Fatal("expected error for non-zero test exit_code")
	}
	var exitStatus interface{ ExitCode() int }
	if !errors.As(err, &exitStatus) || exitStatus.ExitCode() != 42 {
		t.Fatalf("expected exit code 42, got %v", err)
	}
}

func TestResticEngine_PartialSuccessExit3(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	callCount := 0
	mockFactory.CustomHandlers["restic"] = func(process *MockProcess) error {
		callCount++
		if callCount == 1 {
			return nil // restic version
		}
		return processExitError{code: 3}
	}

	engine := NewResticEngine("restic_partial", &config.ResticConfig{Root: "/data"}, discardLogger(), mockFactory)
	err := engine.Execute(context.Background())
	if err == nil {
		t.Fatal("expected PartialSuccessError for restic exit 3")
	}
	var partial interface {
		ExitCode() int
		IsPartialSuccess() bool
	}
	if !errors.As(err, &partial) || !partial.IsPartialSuccess() || partial.ExitCode() != 3 {
		t.Fatalf("expected PartialSuccessError with exit code 3, got %v", err)
	}
}

func TestResticEngine_Success(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	resticConfig := &config.ResticConfig{
		Root: "/data",
	}
	engine := NewResticEngine("restic_job", resticConfig, discardLogger(), mockFactory)

	err := engine.Execute(context.Background())
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	if len(mockFactory.Processes) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(mockFactory.Processes))
	}
	if !strings.Contains(mockFactory.Processes[1].FullCommand, "restic backup") {
		t.Errorf("expected restic backup command, got %s", mockFactory.Processes[1].FullCommand)
	}
	if !slices.Contains(mockFactory.Processes[1].Args, "--one-file-system") {
		t.Errorf("expected --one-file-system by default, got %v", mockFactory.Processes[1].Args)
	}
}

func TestResticEngine_OneFileSystemFalse(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	disableOFS := false
	resticConfig := &config.ResticConfig{
		Root:          "/data",
		OneFileSystem: &disableOFS,
	}
	engine := NewResticEngine("restic_subvols", resticConfig, discardLogger(), mockFactory)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if slices.Contains(mockFactory.Processes[1].Args, "--one-file-system") {
		t.Errorf("expected --one-file-system to be omitted when disabled, got %v", mockFactory.Processes[1].Args)
	}
}

func TestBtrfsResticEngine_Success(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	snapshotsRoot := t.TempDir()
	staleSnapshot := filepath.Join(snapshotsRoot, "stale")
	if err := os.Mkdir(staleSnapshot, 0755); err != nil {
		t.Fatalf("failed creating stale snapshot dir: %v", err)
	}

	btrfsResticConfig := &config.BtrfsResticConfig{
		SnapshotsRoot: snapshotsRoot,
		Subvolumes: map[string]string{
			"root": "/",
		},
	}
	engine := NewBtrfsResticEngine("btrfs_job", btrfsResticConfig, discardLogger(), mockFactory)

	err := engine.Execute(context.Background())
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	for _, proc := range mockFactory.Processes {
		if proc.Name == "bash" || proc.Name == "sh" {
			t.Fatalf("btrfs engine must never invoke a shell, got: %s", proc.FullCommand)
		}
	}

	// Pre-run delete of stale, snapshot creation, restic version, restic backup, post-run delete of stale
	if len(mockFactory.Processes) != 5 {
		t.Fatalf("expected 5 commands, got %d", len(mockFactory.Processes))
	}
	if mockFactory.Processes[0].Name != "btrfs" || !slices.Equal(mockFactory.Processes[0].Args, []string{"subvolume", "delete", "--", staleSnapshot}) {
		t.Errorf("expected direct btrfs delete argv, got %s %v", mockFactory.Processes[0].Name, mockFactory.Processes[0].Args)
	}
}

func TestBtrfsResticEngine_FailureCleanup(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	mockFactory.FailOnCreate = "restic"

	snapshotsRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(snapshotsRoot, "stale"), 0755); err != nil {
		t.Fatalf("failed creating snapshot dir: %v", err)
	}

	btrfsResticConfig := &config.BtrfsResticConfig{
		SnapshotsRoot: snapshotsRoot,
		Subvolumes: map[string]string{
			"root": "/",
		},
	}
	engine := NewBtrfsResticEngine("btrfs_job", btrfsResticConfig, discardLogger(), mockFactory)

	err := engine.Execute(context.Background())
	if err == nil {
		t.Fatalf("expected failure, got nil")
	}

	lastProcess := mockFactory.Processes[len(mockFactory.Processes)-1]
	if lastProcess.Name != "btrfs" || !strings.Contains(lastProcess.FullCommand, "btrfs subvolume delete") {
		t.Errorf("expected final command to be direct btrfs cleanup, got %s", lastProcess.FullCommand)
	}
}

func TestBtrfsResticEngine_SkipsSymlinksAndFailsOnSurvivingDestination(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	externalDir := t.TempDir()
	snapshotsRoot := t.TempDir()
	symlinkPath := filepath.Join(snapshotsRoot, "evil-link")
	if err := os.Symlink(externalDir, symlinkPath); err != nil {
		t.Fatalf("failed creating symlink: %v", err)
	}
	regularFile := filepath.Join(snapshotsRoot, "notes.txt")
	if err := os.WriteFile(regularFile, []byte("hi"), 0644); err != nil {
		t.Fatalf("failed creating file: %v", err)
	}

	btrfsCfg := &config.BtrfsResticConfig{
		SnapshotsRoot: snapshotsRoot,
		Subvolumes:    map[string]string{"root": "/"},
	}
	engine := NewBtrfsResticEngine("btrfs_symlink", btrfsCfg, discardLogger(), mockFactory)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("expected success skipping symlink/file, got %v", err)
	}
	for _, proc := range mockFactory.Processes {
		if proc.Name == "btrfs" && slices.Contains(proc.Args, "delete") {
			t.Fatalf("btrfs subvolume delete must not be called on symlink or regular file, got: %s", proc.FullCommand)
		}
	}

	// If a target snapshot destination still exists after pre-run cleanup, Execute must fail fast.
	if err := os.Mkdir(filepath.Join(snapshotsRoot, "root"), 0755); err != nil {
		t.Fatal(err)
	}
	mockFactory2 := NewMockCommandFactory()
	engine2 := NewBtrfsResticEngine("btrfs_stale", btrfsCfg, discardLogger(), mockFactory2)
	err := engine2.Execute(context.Background())
	if err == nil || !strings.Contains(err.Error(), "still exists after cleanup") {
		t.Fatalf("expected fail-fast error for surviving snapshot destination, got: %v", err)
	}
}

func TestBtrfsResticEngine_NoShellInjectionInSnapshotsRoot(t *testing.T) {
	mockFactory := NewMockCommandFactory()

	parentDir := t.TempDir()
	maliciousRoot := filepath.Join(parentDir, "snaps; touch $(id) `uname`")
	if err := os.MkdirAll(filepath.Join(maliciousRoot, "existing"), 0755); err != nil {
		t.Fatalf("failed creating malicious root dir: %v", err)
	}

	btrfsResticConfig := &config.BtrfsResticConfig{
		SnapshotsRoot: maliciousRoot,
		Subvolumes: map[string]string{
			"root": "/",
		},
	}
	engine := NewBtrfsResticEngine("btrfs_inject_job", btrfsResticConfig, discardLogger(), mockFactory)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	for _, proc := range mockFactory.Processes {
		if proc.Name == "bash" || proc.Name == "sh" {
			t.Fatalf("unexpected shell invocation: %s", proc.FullCommand)
		}
	}
}

func TestBtrfsResticEngine_RejectsSubvolumeKeyTraversal(t *testing.T) {
	badKeys := []string{"", ".", "..", "../evil", "a/b", "a\\b", "foo\x00bar"}
	for _, key := range badKeys {
		t.Run("key="+key, func(t *testing.T) {
			mockFactory := NewMockCommandFactory()
			btrfsResticConfig := &config.BtrfsResticConfig{
				SnapshotsRoot: t.TempDir(),
				Subvolumes: map[string]string{
					key: "/",
				},
			}
			engine := NewBtrfsResticEngine("btrfs_traversal", btrfsResticConfig, discardLogger(), mockFactory)
			if err := engine.Execute(context.Background()); err == nil {
				t.Fatalf("expected error for traversal key %q, got nil", key)
			}
			if len(mockFactory.Processes) != 0 {
				t.Fatalf("expected zero commands executed on invalid key %q, got %d", key, len(mockFactory.Processes))
			}
		})
	}
}

func TestResticEngine_EnvironmentPropagation(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	cacheDirectory := t.TempDir()
	resticConfig := &config.ResticConfig{
		Root:       "/data",
		Repository: "rest:https://backup.example.com/repo",
		Password:   "test-secret-password",
		PackSize:   64,
		CacheDir:   cacheDirectory,
	}
	engine := NewResticEngine("restic_env_job", resticConfig, discardLogger(), mockFactory)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	if len(mockFactory.Processes) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(mockFactory.Processes))
	}

	expectedEntries := []string{
		"RESTIC_REPOSITORY=rest:https://backup.example.com/repo",
		"RESTIC_PASSWORD=test-secret-password",
		"RESTIC_PACK_SIZE=64",
		"RESTIC_CACHE_DIR=" + cacheDirectory,
	}
	for _, process := range mockFactory.Processes {
		for _, expectedEntry := range expectedEntries {
			if !slices.Contains(process.Environment, expectedEntry) {
				t.Errorf("command %q missing env %q", process.FullCommand, expectedEntry)
			}
		}
	}
}

func TestBtrfsResticEngine_EnvironmentPropagation(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	cacheDirectory := t.TempDir()
	btrfsResticConfig := &config.BtrfsResticConfig{
		SnapshotsRoot: t.TempDir(),
		Repository:    "rest:https://backup.example.com/btrfs",
		Password:      "test-secret-password",
		PackSize:      32,
		CacheDir:      cacheDirectory,
		Subvolumes: map[string]string{
			"root": "/",
		},
	}
	engine := NewBtrfsResticEngine("btrfs_env_job", btrfsResticConfig, discardLogger(), mockFactory)

	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	expectedEntries := []string{
		"RESTIC_REPOSITORY=rest:https://backup.example.com/btrfs",
		"RESTIC_PASSWORD=test-secret-password",
		"RESTIC_PACK_SIZE=32",
		"RESTIC_CACHE_DIR=" + cacheDirectory,
	}
	resticInvocations := 0
	for _, process := range mockFactory.Processes {
		if process.Name != "restic" {
			continue
		}
		resticInvocations++
		for _, expectedEntry := range expectedEntries {
			if !slices.Contains(process.Environment, expectedEntry) {
				t.Errorf("command %q missing env %q", process.FullCommand, expectedEntry)
			}
		}
	}
	if resticInvocations != 2 {
		t.Fatalf("expected 2 restic invocations, got %d", resticInvocations)
	}
}
