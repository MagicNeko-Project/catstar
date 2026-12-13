package strategies

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestResticForgetEngine_ArgsAndEnvironment(t *testing.T) {
	mockFactory := NewMockCommandFactory()
	cfg := &config.ResticForgetConfig{
		Repository:  "rest:https://backup.example.com/repo",
		Password:    "super-secret",
		PackSize:    64,
		CacheDir:    "/var/cache/restic",
		KeepLast:    intPtr(3),
		KeepHourly:  intPtr(12),
		KeepDaily:   intPtr(7),
		KeepWeekly:  intPtr(4),
		KeepMonthly: intPtr(6),
		KeepYearly:  intPtr(2),
		KeepWithin:  "14d",
		Hosts:       []string{"node-1", "-tricky-host"},
		Tags:        []string{"daily"},
		Paths:       []string{"/srv/data"},
		GroupBy:     strPtr("host,paths"),
		Prune:       true,
		DryRun:      true,
	}

	engine := NewResticForgetEngine("forget-job", cfg, discardLogger(), mockFactory)
	if engine.Name() != "forget-job" {
		t.Fatalf("Name() = %q, want forget-job", engine.Name())
	}
	if err := engine.Execute(context.Background()); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if len(mockFactory.Processes) != 2 {
		t.Fatalf("expected 2 commands (version + forget), got %d", len(mockFactory.Processes))
	}

	versionCmd := mockFactory.Processes[0]
	if versionCmd.Name != "restic" || !reflect.DeepEqual(versionCmd.Args, []string{"version"}) {
		t.Fatalf("unexpected version command: %s %v", versionCmd.Name, versionCmd.Args)
	}

	forgetCmd := mockFactory.Processes[1]
	wantArgs := []string{
		"forget",
		"--keep-last=3",
		"--keep-hourly=12",
		"--keep-daily=7",
		"--keep-weekly=4",
		"--keep-monthly=6",
		"--keep-yearly=2",
		"--keep-within=14d",
		"--host=node-1",
		"--host=-tricky-host",
		"--tag=daily",
		"--path=/srv/data",
		"--group-by=host,paths",
		"--prune",
		"--dry-run",
	}
	if forgetCmd.Name != "restic" || !reflect.DeepEqual(forgetCmd.Args, wantArgs) {
		t.Fatalf("forget args = %v, want %v", forgetCmd.Args, wantArgs)
	}

	for _, wantEnv := range []string{
		"RESTIC_REPOSITORY=rest:https://backup.example.com/repo",
		"RESTIC_PASSWORD=super-secret",
		"RESTIC_PACK_SIZE=64",
		"RESTIC_CACHE_DIR=/var/cache/restic",
	} {
		if !slices.Contains(forgetCmd.Environment, wantEnv) {
			t.Errorf("missing env %q in forget command", wantEnv)
		}
	}
}

func TestResticForgetEngine_GroupByEmptyAndMinimalDefaults(t *testing.T) {
	t.Run("omitted group_by leaves restic default", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		cfg := &config.ResticForgetConfig{
			Repository: "/tmp/repo",
			Password:   "pw",
			KeepDaily:  intPtr(7),
		}

		engine := NewResticForgetEngine("forget-default", cfg, discardLogger(), mockFactory)
		if err := engine.Execute(context.Background()); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}

		forgetCmd := mockFactory.Processes[1]
		wantArgs := []string{"forget", "--keep-daily=7"}
		if !reflect.DeepEqual(forgetCmd.Args, wantArgs) {
			t.Fatalf("forget args = %v, want %v", forgetCmd.Args, wantArgs)
		}
	})

	t.Run("empty group_by emits --group-by=", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		cfg := &config.ResticForgetConfig{
			Repository: "/tmp/repo",
			Password:   "pw",
			KeepDaily:  intPtr(7),
			GroupBy:    strPtr(""),
		}

		engine := NewResticForgetEngine("forget-nogroup", cfg, discardLogger(), mockFactory)
		if err := engine.Execute(context.Background()); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}

		forgetCmd := mockFactory.Processes[1]
		wantArgs := []string{"forget", "--keep-daily=7", "--group-by="}
		if !reflect.DeepEqual(forgetCmd.Args, wantArgs) {
			t.Fatalf("forget args = %v, want %v", forgetCmd.Args, wantArgs)
		}
	})
}

func TestResticForgetEngine_ValidationAndFailurePropagation(t *testing.T) {
	invalidConfigs := []struct {
		name string
		cfg  *config.ResticForgetConfig
	}{
		{"nil config", nil},
		{"empty policy", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw"}},
		{"non-positive keep_daily", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepDaily: intPtr(0)}},
		{"invalid keep_within", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepWithin: "7w"}},
		{"invalid group_by", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepLast: intPtr(1), GroupBy: strPtr("hostname")}},
		{"rejected none group_by", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepLast: intPtr(1), GroupBy: strPtr("none")}},
		{"blank tag", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepLast: intPtr(1), Tags: []string{""}}},
		{"control char host", &config.ResticForgetConfig{Repository: "/tmp/repo", Password: "pw", KeepLast: intPtr(1), Hosts: []string{"bad\x1bhost"}}},
	}
	for _, tc := range invalidConfigs {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			mockFactory := NewMockCommandFactory()
			engine := NewResticForgetEngine("forget-invalid", tc.cfg, discardLogger(), mockFactory)
			if err := engine.Execute(context.Background()); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if len(mockFactory.Processes) != 0 {
				t.Fatalf("expected 0 spawned processes for %s, got %d", tc.name, len(mockFactory.Processes))
			}
		})
	}

	t.Run("version failure short-circuits forget", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["restic"] = func(p *MockProcess) error {
			if len(p.Args) > 0 && p.Args[0] == "version" {
				return &ExitCodeError{Code: 127, Message: "restic not found"}
			}
			return nil
		}
		engine := NewResticForgetEngine("forget-ver-fail", &config.ResticForgetConfig{
			Repository: "/tmp/repo",
			Password:   "pw",
			KeepLast:   intPtr(1),
		}, discardLogger(), mockFactory)
		err := engine.Execute(context.Background())
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 127 {
			t.Fatalf("expected ExitCode 127, got err=%v", err)
		}
		if len(mockFactory.Processes) != 1 {
			t.Fatalf("expected only version command to run, got %d commands", len(mockFactory.Processes))
		}
	})

	t.Run("propagates restic exit code", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["restic"] = func(p *MockProcess) error {
			if len(p.Args) > 0 && p.Args[0] == "forget" {
				return &ExitCodeError{Code: 10, Message: "repository does not exist"}
			}
			return nil
		}
		engine := NewResticForgetEngine("forget-fail", &config.ResticForgetConfig{
			Repository: "/tmp/missing",
			Password:   "pw",
			KeepLast:   intPtr(1),
		}, discardLogger(), mockFactory)
		err := engine.Execute(context.Background())
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 10 {
			t.Fatalf("expected ExitCode 10, got err=%v", err)
		}
	})
}

func TestResticPruneEngine(t *testing.T) {
	t.Run("rejects nil config without panicking", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		engine := NewResticPruneEngine("prune-nil", nil, discardLogger(), mockFactory)
		if err := engine.Execute(context.Background()); err == nil {
			t.Fatal("expected error for nil config")
		}
		if len(mockFactory.Processes) != 0 {
			t.Fatalf("expected 0 spawned processes, got %d", len(mockFactory.Processes))
		}
	})

	t.Run("normal and dry_run", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			mockFactory := NewMockCommandFactory()
			cfg := &config.ResticPruneConfig{
				Repository: "rest:https://backup.example.com/repo",
				Password:   "prune-secret",
				PackSize:   32,
				CacheDir:   "/var/cache/restic",
				DryRun:     dryRun,
			}
			engine := NewResticPruneEngine("prune-job", cfg, discardLogger(), mockFactory)
			if engine.Name() != "prune-job" {
				t.Fatalf("Name() = %q, want prune-job", engine.Name())
			}
			if err := engine.Execute(context.Background()); err != nil {
				t.Fatalf("Execute(dryRun=%v) failed: %v", dryRun, err)
			}
			if len(mockFactory.Processes) != 2 {
				t.Fatalf("expected 2 commands, got %d", len(mockFactory.Processes))
			}
			wantArgs := []string{"prune"}
			if dryRun {
				wantArgs = append(wantArgs, "--dry-run")
			}
			pruneCmd := mockFactory.Processes[1]
			if pruneCmd.Name != "restic" || !reflect.DeepEqual(pruneCmd.Args, wantArgs) {
				t.Fatalf("prune args = %v, want %v", pruneCmd.Args, wantArgs)
			}
			for _, wantEnv := range []string{
				"RESTIC_REPOSITORY=rest:https://backup.example.com/repo",
				"RESTIC_PASSWORD=prune-secret",
				"RESTIC_PACK_SIZE=32",
				"RESTIC_CACHE_DIR=/var/cache/restic",
			} {
				if !slices.Contains(pruneCmd.Environment, wantEnv) {
					t.Errorf("missing env %q in prune command", wantEnv)
				}
			}
		}
	})

	t.Run("version failure short-circuits prune", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["restic"] = func(p *MockProcess) error {
			if len(p.Args) > 0 && p.Args[0] == "version" {
				return &ExitCodeError{Code: 127, Message: "restic not found"}
			}
			return nil
		}
		engine := NewResticPruneEngine("prune-ver-fail", &config.ResticPruneConfig{
			Repository: "/tmp/repo",
			Password:   "pw",
		}, discardLogger(), mockFactory)
		err := engine.Execute(context.Background())
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 127 {
			t.Fatalf("expected ExitCode 127, got err=%v", err)
		}
		if len(mockFactory.Processes) != 1 {
			t.Fatalf("expected only version command to run, got %d commands", len(mockFactory.Processes))
		}
	})

	t.Run("propagates failure exit code", func(t *testing.T) {
		mockFactory := NewMockCommandFactory()
		mockFactory.CustomHandlers["restic"] = func(p *MockProcess) error {
			if len(p.Args) > 0 && p.Args[0] == "prune" {
				return &ExitCodeError{Code: 11, Message: "failed to lock repository"}
			}
			return nil
		}
		engine := NewResticPruneEngine("prune-fail", &config.ResticPruneConfig{
			Repository: "/tmp/repo",
			Password:   "pw",
		}, discardLogger(), mockFactory)
		err := engine.Execute(context.Background())
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 11 {
			t.Fatalf("expected ExitCode 11, got err=%v", err)
		}
	})
}
