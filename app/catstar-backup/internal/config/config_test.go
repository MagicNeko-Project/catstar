package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestLoadAndValidateYAML(t *testing.T) {
	tempDirectory := t.TempDir()
	configPath := filepath.Join(tempDirectory, "config.yaml")

	yamlContent := `
app:
  machine_name: "Test-Node"
  timezone: "UTC"
  log_level: "debug"

notifications:
  send_summary: true
  send_verbose: false
  telegram:
    bot_token: "${TEST_TELEGRAM_TOKEN}"
    chat_id: "98765"

jobs:
  - name: "system_root"
    type: "restic"
    restic:
      root: "/tmp"
      repository: "s3:example.com/bucket"
      password: "${TEST_RESTIC_PASS}"
`
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test config file: %v", err)
	}

	t.Setenv("TEST_TELEGRAM_TOKEN", "123:ABC")
	t.Setenv("TEST_RESTIC_PASS", "supersecret")
	t.Setenv("RESTIC_CACHE_DIR", "")
	t.Setenv("CACHE_DIRECTORY", "")

	parsedConfig, err := Load(configPath)
	if err != nil {
		t.Fatalf("expected valid config, got error: %v", err)
	}

	if parsedConfig.App.MachineName != "Test-Node" {
		t.Errorf("expected machine name 'Test-Node', got %q", parsedConfig.App.MachineName)
	}

	if parsedConfig.Notifications.Telegram.BotToken != "123:ABC" {
		t.Errorf("expected expanded telegram token '123:ABC', got %q", parsedConfig.Notifications.Telegram.BotToken)
	}

	if len(parsedConfig.Jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(parsedConfig.Jobs))
	}

	primaryJob := parsedConfig.Jobs[0]
	if primaryJob.Name != "system_root" {
		t.Errorf("expected job name 'system_root', got %q", primaryJob.Name)
	}
	if primaryJob.Restic.Password != "supersecret" {
		t.Errorf("expected expanded restic password 'supersecret', got %q", primaryJob.Restic.Password)
	}
	if primaryJob.Restic.CacheDir != "" {
		t.Errorf("expected empty cache directory when unset, got %q", primaryJob.Restic.CacheDir)
	}
}

func TestCacheDirectoryResolution(t *testing.T) {
	sourceDir := t.TempDir()
	snapshotsDir := t.TempDir()
	systemdCacheDir := t.TempDir()
	secondaryCacheDir := t.TempDir()
	autoCreatedCacheDir := filepath.Join(t.TempDir(), "auto-created-by-restic")
	yamlCacheDir := t.TempDir()
	missingCacheDir := filepath.Join(t.TempDir(), "nonexistent")

	baseYAML := fmt.Sprintf(`
app:
  machine_name: "Test-Node"
  timezone: "UTC"
jobs:
  - name: "restic_job"
    type: "restic"
    restic:
      root: %q
      repository: "rest:https://backup.example.com/repo"
      password: "test-password"
  - name: "btrfs_job"
    type: "btrfs_restic"
    btrfs_restic:
      snapshots_root: %q
      repository: "rest:https://backup.example.com/btrfs"
      password: "test-password"
      subvolumes:
        root: "/"
`, sourceDir, snapshotsDir)

	yamlWithExplicitCache := fmt.Sprintf(`
app:
  machine_name: "Test-Node"
  timezone: "UTC"
jobs:
  - name: "restic_job"
    type: "restic"
    restic:
      root: %q
      repository: "rest:https://backup.example.com/repo"
      password: "test-password"
      cache_dir: %q
  - name: "btrfs_job"
    type: "btrfs_restic"
    btrfs_restic:
      snapshots_root: %q
      repository: "rest:https://backup.example.com/btrfs"
      password: "test-password"
      cache_dir: %q
      subvolumes:
        root: "/"
`, sourceDir, yamlCacheDir, snapshotsDir, yamlCacheDir)

	testCases := []struct {
		name            string
		yamlContent     string
		resticCacheEnv  string
		systemdCacheEnv string
		expectedCache   string
		expectError     bool
	}{
		{
			name:            "SystemdSingleCacheDirectory",
			yamlContent:     baseYAML,
			systemdCacheEnv: systemdCacheDir,
			expectedCache:   systemdCacheDir,
		},
		{
			name:            "SystemdColonDelimitedCacheDirectory",
			yamlContent:     baseYAML,
			systemdCacheEnv: systemdCacheDir + ":" + secondaryCacheDir,
			expectedCache:   systemdCacheDir,
		},
		{
			name:            "ExplicitResticCacheDirLeavesCacheDirUnset",
			yamlContent:     baseYAML,
			resticCacheEnv:  autoCreatedCacheDir,
			systemdCacheEnv: systemdCacheDir,
			expectedCache:   "",
		},
		{
			name:            "ExplicitYAMLCacheDirOverridesEnvironment",
			yamlContent:     yamlWithExplicitCache,
			resticCacheEnv:  autoCreatedCacheDir,
			systemdCacheEnv: systemdCacheDir,
			expectedCache:   yamlCacheDir,
		},
		{
			name:            "InvalidSystemdCacheDirectoryFailsValidation",
			yamlContent:     baseYAML,
			systemdCacheEnv: missingCacheDir,
			expectError:     true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(subtest *testing.T) {
			configPath := filepath.Join(subtest.TempDir(), "config.yaml")
			if err := os.WriteFile(configPath, []byte(testCase.yamlContent), 0644); err != nil {
				subtest.Fatalf("failed to write test config file: %v", err)
			}

			subtest.Setenv("RESTIC_CACHE_DIR", testCase.resticCacheEnv)
			subtest.Setenv("CACHE_DIRECTORY", testCase.systemdCacheEnv)

			parsedConfig, err := Load(configPath)
			if testCase.expectError {
				if err == nil {
					subtest.Fatalf("expected validation error, got nil")
				}
				return
			}
			if err != nil {
				subtest.Fatalf("expected valid config, got error: %v", err)
			}

			if parsedConfig.Jobs[0].Restic.CacheDir != testCase.expectedCache {
				subtest.Errorf("expected restic cache_dir %q, got %q", testCase.expectedCache, parsedConfig.Jobs[0].Restic.CacheDir)
			}
			if parsedConfig.Jobs[1].BtrfsRestic.CacheDir != testCase.expectedCache {
				subtest.Errorf("expected btrfs_restic cache_dir %q, got %q", testCase.expectedCache, parsedConfig.Jobs[1].BtrfsRestic.CacheDir)
			}
		})
	}
}

func TestValidationFailures(t *testing.T) {
	testCases := []struct {
		name        string
		yamlContent string
	}{
		{
			name: "MissingMachineNameAndInvalidTimezone",
			yamlContent: `
app:
  timezone: "Invalid/Zone"
jobs:
  - name: "test_job"
    type: "invalid_type"
`,
		},
		{
			name: "InvalidURLInDiscordWebhook",
			yamlContent: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
notifications:
  discord:
    webhook_url: "not-a-valid-url"
    username: "backup-bot"
`,
		},
		{
			name: "InvalidSummaryHoursOutOfRange",
			yamlContent: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
notifications:
  summary_hours: [25]
`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(subtest *testing.T) {
			tempDirectory := subtest.TempDir()
			configPath := filepath.Join(tempDirectory, "config_bad.yaml")

			if err := os.WriteFile(configPath, []byte(testCase.yamlContent), 0644); err != nil {
				subtest.Fatalf("failed to write test config file: %v", err)
			}

			_, err := Load(configPath)
			if err == nil {
				subtest.Fatalf("expected validation error for invalid config, got nil")
			}
		})
	}
}

func TestConfigHardening(t *testing.T) {
	validDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	t.Run("PreservesBareDollarInSecretsAndEscapesDoubleDollar", func(t *testing.T) {
		t.Setenv("HOME", "/home/alice")
		t.Setenv("SECRET_PW", "val: with\nnewline: injected")

		yamlContent := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "r1"
    type: "restic"
    restic:
      root: %q
      repository: "local:/repo"
      password: "pa$$HOMEword-$HOME-$${LITERAL}"
  - name: "r2"
    type: "restic"
    restic:
      root: %q
      repository: "local:/repo2"
      password: "${SECRET_PW}"
`, validDir, validDir)

		p := filepath.Join(t.TempDir(), "cfg.yaml")
		if err := os.WriteFile(p, []byte(yamlContent), 0644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cfg.Jobs[0].Restic.Password; got != "pa$$HOMEword-$HOME-${LITERAL}" {
			t.Errorf("bare dollar password corrupted: got %q", got)
		}
		if got := cfg.Jobs[1].Restic.Password; got != "val: with\nnewline: injected" {
			t.Errorf("multiline env secret corrupted: got %q", got)
		}
	})

	t.Run("RejectsNulBytesInFileAndYAMLEscape", func(t *testing.T) {
		rawWithNul := "app:\n  machine_name: \"bad\x00name\"\n  timezone: \"UTC\"\n"
		p := filepath.Join(t.TempDir(), "nul.yaml")
		if err := os.WriteFile(p, []byte(rawWithNul), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for raw NUL byte in config file")
		}

		yamlWithEscapedNul := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "r"
    type: "restic"
    restic:
      root: %q
      repository: "local:/repo"
      password: "abc\u0000def"
`, validDir)
		p2 := filepath.Join(t.TempDir(), "nul_escape.yaml")
		if err := os.WriteFile(p2, []byte(yamlWithEscapedNul), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p2); err == nil {
			t.Fatal("expected error for YAML-escaped NUL byte in config value")
		}
	})

	t.Run("RejectsBtrfsGhostSubvolumeAndTraversalKey", func(t *testing.T) {
		ghostYAML := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "b"
    type: "btrfs_restic"
    btrfs_restic:
      snapshots_root: %q
      repository: "local:/repo"
      password: "pw"
      subvolumes:
        data: %q
`, validDir, missingDir)
		p := filepath.Join(t.TempDir(), "ghost.yaml")
		_ = os.WriteFile(p, []byte(ghostYAML), 0644)
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for nonexistent btrfs subvolume source path")
		}

		traversalYAML := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "b"
    type: "btrfs_restic"
    btrfs_restic:
      snapshots_root: %q
      repository: "local:/repo"
      password: "pw"
      subvolumes:
        "../evil": %q
`, validDir, validDir)
		p2 := filepath.Join(t.TempDir(), "trav.yaml")
		_ = os.WriteFile(p2, []byte(traversalYAML), 0644)
		if _, err := Load(p2); err == nil {
			t.Fatal("expected error for traversal subvolume key")
		}
	})

	t.Run("RejectsNewlineInTarFileNameAndMissingJobBlock", func(t *testing.T) {
		badFileNameYAML := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "t"
    type: "tar_ssh"
    tar_ssh:
      target: %q
      ssh_server: "user@host"
      openssl_type: "aes-128-cbc"
      openssl_password: "pw"
      file_name: "/data/backup-\n.tar.zst"
`, validDir)
		p := filepath.Join(t.TempDir(), "bad_name.yaml")
		_ = os.WriteFile(p, []byte(badFileNameYAML), 0644)
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for newline in tar_ssh.file_name")
		}

		missingBlockYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "t"
    type: "tar_ssh"
`
		p2 := filepath.Join(t.TempDir(), "missing_block.yaml")
		_ = os.WriteFile(p2, []byte(missingBlockYAML), 0644)
		if _, err := Load(p2); err == nil {
			t.Fatal("expected error for missing tar_ssh block")
		}
	})

	t.Run("ResticOneFileSystemDefaultAndOverride", func(t *testing.T) {
		yamlContent := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "default_ofs"
    type: "restic"
    restic:
      root: %q
      repository: "local:/repo"
      password: "pw"
  - name: "disabled_ofs"
    type: "restic"
    restic:
      root: %q
      repository: "local:/repo"
      password: "pw"
      one_file_system: false
`, validDir, validDir)
		p := filepath.Join(t.TempDir(), "ofs.yaml")
		_ = os.WriteFile(p, []byte(yamlContent), 0644)
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.Jobs[0].Restic.UseOneFileSystem() {
			t.Error("expected one_file_system to default to true")
		}
		if cfg.Jobs[1].Restic.UseOneFileSystem() {
			t.Error("expected one_file_system: false to be honored")
		}
	})

	t.Run("FailsClosedOnUnsetEnvVarAndNonHTTPURL", func(t *testing.T) {
		unsetYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
telemetry:
  ping_start_url: "${DEFINITELY_UNSET_CATSTAR_VAR}"
`
		p := filepath.Join(t.TempDir(), "unset.yaml")
		_ = os.WriteFile(p, []byte(unsetYAML), 0644)
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for unset environment variable reference")
		}

		fileURLYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
telemetry:
  ping_start_url: "file:///etc/passwd"
`
		p2 := filepath.Join(t.TempDir(), "fileurl.yaml")
		_ = os.WriteFile(p2, []byte(fileURLYAML), 0644)
		if _, err := Load(p2); err == nil {
			t.Fatal("expected error for non-HTTP scheme in ping_start_url")
		}
	})

	t.Run("RejectsUnknownFieldsEmptyJobsAndMismatchedBlocks", func(t *testing.T) {
		unknownKeyYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
  log_levl: "debug"
jobs:
  - name: "t"
    type: "test"
`
		p1 := filepath.Join(t.TempDir(), "unknown.yaml")
		_ = os.WriteFile(p1, []byte(unknownKeyYAML), 0644)
		if _, err := Load(p1); err == nil {
			t.Fatal("expected error for unknown YAML field log_levl")
		}

		emptyJobsYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs: []
`
		p2 := filepath.Join(t.TempDir(), "empty_jobs.yaml")
		_ = os.WriteFile(p2, []byte(emptyJobsYAML), 0644)
		if _, err := Load(p2); err == nil {
			t.Fatal("expected error for empty jobs list")
		}

		mismatchedYAML := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "t"
    type: "test"
    restic:
      root: %q
      repository: "local:/repo"
      password: "pw"
`, validDir)
		p3 := filepath.Join(t.TempDir(), "mismatch.yaml")
		_ = os.WriteFile(p3, []byte(mismatchedYAML), 0644)
		if _, err := Load(p3); err == nil {
			t.Fatal("expected error for extraneous restic block on test job")
		}
	})

	t.Run("RejectsDuplicateJobNames", func(t *testing.T) {
		dupYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "daily"
    type: "test"
  - name: "daily"
    type: "test"
`
		p := filepath.Join(t.TempDir(), "dup.yaml")
		_ = os.WriteFile(p, []byte(dupYAML), 0644)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "duplicate job name") {
			t.Fatalf("expected duplicate job name error, got: %v", err)
		}
	})

	t.Run("ValidatesTarSSHFileNameTemplates", func(t *testing.T) {
		validNames := []string{
			"/backups/host-{timestamp}.tar.zst.enc",
			"/backups/host-100%clean.tar.zst.enc",
			"/backups/static-name.tar.zst.enc",
		}
		for _, name := range validNames {
			if err := ValidateTarSSHFileName(name); err != nil {
				t.Errorf("expected %q to be valid, got: %v", name, err)
			}
		}

		invalidNames := []string{
			"/backups/host-{date}.tar.zst.enc",
			"/backups/host-{timestamp}-{host}.tar.zst.enc",
			"/backups/host-{timestamp.tar.zst.enc",
			"/backups/host-{}.tar.zst.enc",
			"/backups/host-%(%F)T.tar.zst.enc",
			"/backups/bad\nname.tar.zst.enc",
		}
		for _, name := range invalidNames {
			if err := ValidateTarSSHFileName(name); err == nil {
				t.Errorf("expected %q to be rejected", name)
			}
		}
	})
}

func TestResticMaintenanceConfigValidation(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("RESTIC_CACHE_DIR", "")
	t.Setenv("CACHE_DIRECTORY", cacheDir)

	validYAML := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-daily"
    type: "restic_forget"
    restic_forget:
      repository: "rest:https://user:pass@backup.example.com/repo"
      password: "secret"
      pack_size: 64
      keep_last: 3
      keep_daily: 7
      keep_weekly: 4
      keep_monthly: 6
      keep_yearly: 1
      keep_within: "1y2m3d4h"
      hosts: ["node-1"]
      tags: ["daily"]
      paths: ["/srv/data"]
      group_by: "host,paths"
      prune: true
      dry_run: true
  - name: "prune-weekly"
    type: "restic_prune"
    restic_prune:
      repository: "rest:https://user:pass@backup.example.com/repo"
      password: "secret"
      pack_size: 32
      dry_run: false
`
	validPath := filepath.Join(t.TempDir(), "valid.yaml")
	if err := os.WriteFile(validPath, []byte(validYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := Load(validPath)
	if err != nil {
		t.Fatalf("Load valid maintenance config failed: %v", err)
	}
	if len(cfg.Jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(cfg.Jobs))
	}
	f := cfg.Jobs[0].ResticForget
	if f == nil || f.CacheDir != cacheDir || *f.KeepLast != 3 || *f.KeepDaily != 7 || !f.Prune || !f.DryRun {
		t.Fatalf("unexpected ResticForget config: %+v", f)
	}
	p := cfg.Jobs[1].ResticPrune
	if p == nil || p.CacheDir != cacheDir || p.PackSize != 32 || p.DryRun {
		t.Fatalf("unexpected ResticPrune config: %+v", p)
	}

	invalidCases := []struct {
		name string
		yaml string
	}{
		{
			name: "missing keep policy",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-empty"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
`,
		},
		{
			name: "explicit zero keep_daily rejected",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-zero"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_daily: 0
`,
		},
		{
			name: "missing restic_forget block",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-nil"
    type: "restic_forget"
`,
		},
		{
			name: "missing restic_prune block",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "prune-nil"
    type: "restic_prune"
`,
		},
		{
			name: "mismatched extra block on restic_prune",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "prune-extra"
    type: "restic_prune"
    restic_prune:
      repository: "/tmp/repo"
      password: "secret"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 1
`,
		},
		{
			name: "negative keep_daily rejected",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-neg"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_daily: -1
`,
		},
		{
			name: "zero keep_daily alongside valid keep_last rejected",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-zero-with-valid"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 3
      keep_daily: 0
`,
		},
		{
			name: "invalid keep_within rejected via Load",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-bad-dur"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_within: "7w"
`,
		},
		{
			name: "invalid group_by rejected via Load",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-bad-group"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 1
      group_by: "hostname"
`,
		},
		{
			name: "control char and blank entry in hosts filter",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-ctrl"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 1
      hosts: ["bad\x1bhost"]
`,
		},
		{
			name: "blank entry in tags filter",
			yaml: `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-blank-tag"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 1
      tags: ["   "]
`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	t.Run("KeepWithinAloneAndGroupBySemantics", func(t *testing.T) {
		yamlText := `
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "forget-within-only"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_within: "14d"
  - name: "forget-no-group"
    type: "restic_forget"
    restic_forget:
      repository: "/tmp/repo"
      password: "secret"
      keep_last: 1
      group_by: ""
`
		path := filepath.Join(t.TempDir(), "within.yaml")
		if err := os.WriteFile(path, []byte(yamlText), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatalf("expected keep_within and empty group_by to pass Load, got: %v", err)
		}
		if loaded.Jobs[0].ResticForget.GroupBy != nil {
			t.Fatalf("expected omitted group_by to be nil, got %q", *loaded.Jobs[0].ResticForget.GroupBy)
		}
		if loaded.Jobs[1].ResticForget.GroupBy == nil || *loaded.Jobs[1].ResticForget.GroupBy != "" {
			t.Fatalf("expected explicit empty group_by to be non-nil empty string, got %v", loaded.Jobs[1].ResticForget.GroupBy)
		}
	})

	t.Run("ValidateResticDuration", func(t *testing.T) {
		for _, ok := range []string{"7d", "24h", "1y6m", "1y2m3d4h", "0y7d", "12h7d"} {
			if err := ValidateResticDuration(ok); err != nil {
				t.Errorf("ValidateResticDuration(%q) unexpected error: %v", ok, err)
			}
		}
		for _, bad := range []string{"", "0d", "0y0m0d0h", "-7d", "7w", "1d1d", "7 d", "d", "10", "99999999999999999999999d"} {
			if err := ValidateResticDuration(bad); err == nil {
				t.Errorf("ValidateResticDuration(%q) expected error", bad)
			}
		}
	})

	t.Run("ValidateResticGroupBy", func(t *testing.T) {
		for _, ok := range []string{"", "host", "hosts", "path", "paths", "tag", "tags", "host,paths", "hosts,path,tag"} {
			if err := ValidateResticGroupBy(ok); err != nil {
				t.Errorf("ValidateResticGroupBy(%q) unexpected error: %v", ok, err)
			}
		}
		for _, bad := range []string{"none", "hostname", "host,host", "host,hosts", "path,paths", "tag,tags", "host,", ",host", "none,host"} {
			if err := ValidateResticGroupBy(bad); err == nil {
				t.Errorf("ValidateResticGroupBy(%q) expected error", bad)
			}
		}
	})
}

func TestLoadTarSSHEncryptionModes(t *testing.T) {
	id1, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("GenerateX25519Identity: %v", err)
	}
	id2, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("GenerateX25519Identity: %v", err)
	}
	recipient1 := id1.Recipient().String()
	recipient2 := id2.Recipient().String()
	targetDir := t.TempDir()

	writeAndLoad := func(t *testing.T, tarBlock string) (*Config, error) {
		t.Helper()
		yamlText := fmt.Sprintf(`
app:
  machine_name: "Node-1"
  timezone: "UTC"
jobs:
  - name: "tar-job"
    type: "tar_ssh"
    tar_ssh:
      target: %q
      ssh_server: "user@backup.example.com"
      file_name: "/data/backup-{timestamp}.tar.zst.age"
%s`, targetDir, tarBlock)
		path := filepath.Join(t.TempDir(), "tar.yaml")
		if err := os.WriteFile(path, []byte(yamlText), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return Load(path)
	}

	t.Run("AgeRecipientsValid", func(t *testing.T) {
		cfg, err := writeAndLoad(t, fmt.Sprintf("      age_recipients:\n        - %q\n        - %q\n", recipient1, recipient2))
		if err != nil {
			t.Fatalf("expected valid age_recipients config, got: %v", err)
		}
		if got := cfg.Jobs[0].TarSSH.EncryptionMode(); got != TarSSHEncryptionAgeRecipients {
			t.Fatalf("EncryptionMode() = %q, want %q", got, TarSSHEncryptionAgeRecipients)
		}
	})

	t.Run("AgePassphraseValid", func(t *testing.T) {
		cfg, err := writeAndLoad(t, "      age_passphrase: \"correct-horse-battery-staple\"\n")
		if err != nil {
			t.Fatalf("expected valid age_passphrase config, got: %v", err)
		}
		if got := cfg.Jobs[0].TarSSH.EncryptionMode(); got != TarSSHEncryptionAgePassphrase {
			t.Fatalf("EncryptionMode() = %q, want %q", got, TarSSHEncryptionAgePassphrase)
		}
	})

	t.Run("OpenSSLValid", func(t *testing.T) {
		cfg, err := writeAndLoad(t, "      openssl_type: \"aes-256-cbc\"\n      openssl_password: \"legacy-secret\"\n")
		if err != nil {
			t.Fatalf("expected valid openssl config, got: %v", err)
		}
		if got := cfg.Jobs[0].TarSSH.EncryptionMode(); got != TarSSHEncryptionOpenSSL {
			t.Fatalf("EncryptionMode() = %q, want %q", got, TarSSHEncryptionOpenSSL)
		}
	})

	invalidCases := []struct {
		name    string
		block   string
		wantErr string
	}{
		{
			name:    "NoEncryptionMode",
			block:   "",
			wantErr: "requires exactly one encryption mode",
		},
		{
			name:    "OpenSSLTypeWithoutPassword",
			block:   "      openssl_type: \"aes-256-cbc\"\n",
			wantErr: "openssl_password is required",
		},
		{
			name:    "OpenSSLPasswordWithoutType",
			block:   "      openssl_password: \"secret\"\n",
			wantErr: "openssl_type is required",
		},
		{
			name:    "MixAgeRecipientsAndPassphrase",
			block:   fmt.Sprintf("      age_recipients: [%q]\n      age_passphrase: \"secret\"\n", recipient1),
			wantErr: "mutually exclusive",
		},
		{
			name:    "MixAgeRecipientsAndOpenSSL",
			block:   fmt.Sprintf("      age_recipients: [%q]\n      openssl_type: \"aes-256-cbc\"\n      openssl_password: \"secret\"\n", recipient1),
			wantErr: "mutually exclusive",
		},
		{
			name:    "MixAgePassphraseAndOpenSSL",
			block:   "      age_passphrase: \"secret\"\n      openssl_type: \"aes-256-cbc\"\n      openssl_password: \"secret\"\n",
			wantErr: "mutually exclusive",
		},
		{
			name:    "InvalidAgeRecipient",
			block:   "      age_recipients: [\"not-a-valid-age-key\"]\n",
			wantErr: "invalid tar_ssh.age_recipients",
		},
		{
			name:    "DuplicateAgeRecipient",
			block:   fmt.Sprintf("      age_recipients: [%q, %q]\n", recipient1, recipient1),
			wantErr: "duplicate tar_ssh.age_recipients",
		},
		{
			name:    "OpenSSLOptionWordOut",
			block:   "      openssl_type: \"out\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
		{
			name:    "OpenSSLOptionWordNone",
			block:   "      openssl_type: \"none\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
		{
			name:    "OpenSSLOptionWordBase64",
			block:   "      openssl_type: \"base64\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
		{
			name:    "OpenSSLLeadingDash",
			block:   "      openssl_type: \"-aes-256-cbc\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
		{
			name:    "OpenSSLECBRejected",
			block:   "      openssl_type: \"aes-256-ecb\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
		{
			name:    "OpenSSLControlChar",
			block:   "      openssl_type: \"aes-256-cbc\\n\"\n      openssl_password: \"secret\"\n",
			wantErr: "unsupported tar_ssh.openssl_type",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeAndLoad(t, tc.block)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateOpenSSLType(t *testing.T) {
	validCiphers := []string{
		"aes-128-cbc",
		"aes-256-cbc",
		"aes-256-ctr",
		"chacha20",
		"camellia-256-cbc",
		"aria-256-cbc",
		"sm4-cbc",
	}
	for _, cipher := range validCiphers {
		t.Run("Valid/"+cipher, func(t *testing.T) {
			if err := ValidateOpenSSLType(cipher); err != nil {
				t.Fatalf("ValidateOpenSSLType(%q) unexpected error: %v", cipher, err)
			}
		})
	}

	invalidCiphers := []string{
		"",
		"out",
		"in",
		"none",
		"e",
		"d",
		"a",
		"base64",
		"list",
		"help",
		"pbkdf2",
		"-aes-256-cbc",
		"AES-256-CBC",
		"aes-256-ecb",
		"aes-256-gcm",
		"aes-256-cbc ",
		"aes-256-cbc\n",
	}
	for _, cipher := range invalidCiphers {
		t.Run("Invalid/"+cipher, func(t *testing.T) {
			if err := ValidateOpenSSLType(cipher); err == nil {
				t.Fatalf("ValidateOpenSSLType(%q) expected error, got nil", cipher)
			}
		})
	}
}
