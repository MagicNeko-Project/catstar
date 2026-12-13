package strategies

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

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
