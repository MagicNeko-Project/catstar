package strategies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

// Restic exits 3 when some source files could not be read, but the snapshot
// was still created and is valid.
const resticExitCodeIncomplete = 3

// ExitCodeError represents a failure carrying an explicit process exit code.
type ExitCodeError struct {
	Code    int
	Message string
}

func (e *ExitCodeError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitCodeError) ExitCode() int { return e.Code }

// PartialSuccessError indicates a backup completed with warnings (such as
// restic exit 3 where some files were unreadable but a valid snapshot was saved).
type PartialSuccessError struct {
	Code    int
	Message string
	Err     error
}

func (e *PartialSuccessError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

func (e *PartialSuccessError) Unwrap() error          { return e.Err }
func (e *PartialSuccessError) ExitCode() int          { return e.Code }
func (e *PartialSuccessError) IsPartialSuccess() bool { return true }

func isResticIncompleteSnapshot(err error) bool {
	var exitStatus interface{ ExitCode() int }
	return errors.As(err, &exitStatus) && exitStatus.ExitCode() == resticExitCodeIncomplete
}

// ----------------------------------------------------------------------------
// Test Engine
// ----------------------------------------------------------------------------

type TestEngine struct {
	jobName  string
	exitCode int
	logger   *slog.Logger
}

func NewTestEngine(
	jobName string,
	exitCode int,
	logger *slog.Logger,
) *TestEngine {
	return &TestEngine{
		jobName:  jobName,
		exitCode: exitCode,
		logger:   logger.With("job", jobName),
	}
}

func (engine *TestEngine) Name() string { return engine.jobName }

func (engine *TestEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Test Backup Engine")

	for stepIndex := 1; stepIndex <= 2; stepIndex++ {
		engine.logger.Info(fmt.Sprintf("测试备份消息：123*%d", stepIndex))
	}

	if engine.exitCode != 0 {
		return &ExitCodeError{
			Code:    engine.exitCode,
			Message: fmt.Sprintf("test engine simulated failure with exit code %d", engine.exitCode),
		}
	}

	return nil
}

// ----------------------------------------------------------------------------
// Restic Engine
// ----------------------------------------------------------------------------

type ResticEngine struct {
	jobName        string
	config         *config.ResticConfig
	logger         *slog.Logger
	commandFactory CommandFactory
}

func NewResticEngine(
	jobName string,
	resticConfig *config.ResticConfig,
	logger *slog.Logger,
	commandFactory CommandFactory,
) *ResticEngine {
	return &ResticEngine{
		jobName:        jobName,
		config:         resticConfig,
		logger:         logger.With("job", jobName),
		commandFactory: commandFactory,
	}
}

func (engine *ResticEngine) Name() string { return engine.jobName }

func buildResticEnvironment(repository, password string, packSize int, cacheDirectory string) []string {
	var overrides []string
	if repository != "" {
		overrides = append(overrides, "RESTIC_REPOSITORY="+repository)
	}
	if password != "" {
		overrides = append(overrides, "RESTIC_PASSWORD="+password)
	}
	if packSize > 0 {
		overrides = append(overrides, fmt.Sprintf("RESTIC_PACK_SIZE=%d", packSize))
	}
	if cacheDirectory != "" {
		overrides = append(overrides, "RESTIC_CACHE_DIR="+cacheDirectory)
	}
	if len(overrides) == 0 {
		return nil
	}
	return append(os.Environ(), overrides...)
}

func (engine *ResticEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Restic Backup Engine")

	resticEnvironment := buildResticEnvironment(
		engine.config.Repository,
		engine.config.Password,
		engine.config.PackSize,
		engine.config.CacheDir,
	)

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", "version"); err != nil {
		return fmt.Errorf("restic version check failed: %w", err)
	}

	backupArgs := []string{"backup", "--exclude-caches"}
	if engine.config.UseOneFileSystem() {
		backupArgs = append(backupArgs, "--one-file-system")
	}
	backupArgs = append(backupArgs, "--", engine.config.Root)

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", backupArgs...); err != nil {
		if isResticIncompleteSnapshot(err) {
			engine.logger.Warn("Restic completed with unreadable files (exit 3); snapshot was saved and is valid", "error", err)
			return &PartialSuccessError{
				Code:    resticExitCodeIncomplete,
				Message: "restic completed with unreadable files; snapshot saved",
				Err:     err,
			}
		}
		return fmt.Errorf("restic backup failed: %w", err)
	}

	return nil
}

// ----------------------------------------------------------------------------
// BTRFS Restic Engine
// ----------------------------------------------------------------------------

type BtrfsResticEngine struct {
	jobName        string
	config         *config.BtrfsResticConfig
	logger         *slog.Logger
	commandFactory CommandFactory
}

func NewBtrfsResticEngine(
	jobName string,
	btrfsResticConfig *config.BtrfsResticConfig,
	logger *slog.Logger,
	commandFactory CommandFactory,
) *BtrfsResticEngine {
	return &BtrfsResticEngine{
		jobName:        jobName,
		config:         btrfsResticConfig,
		logger:         logger.With("job", jobName),
		commandFactory: commandFactory,
	}
}

func (engine *BtrfsResticEngine) Name() string { return engine.jobName }

const defaultCleanupTimeout = 2 * time.Minute

// acquireDirectoryLock takes a non-blocking exclusive flock on dirPath so
// overlapping btrfs_restic runs fail fast instead of deleting active snapshots.
// Because the lock is held on the open directory fd, no lockfile is created and
// the kernel releases it automatically on process exit or crash.
func acquireDirectoryLock(dirPath string) (func(), error) {
	dirFile, err := os.Open(dirPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open snapshots root %q for locking: %w", dirPath, err)
	}
	info, err := dirFile.Stat()
	if err != nil {
		_ = dirFile.Close()
		return nil, fmt.Errorf("failed to stat snapshots root %q for locking: %w", dirPath, err)
	}
	if !info.IsDir() {
		_ = dirFile.Close()
		return nil, fmt.Errorf("snapshots root %q is not a directory", dirPath)
	}
	for {
		err = syscall.Flock(int(dirFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	runtime.KeepAlive(dirFile)
	if err != nil {
		_ = dirFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("snapshots root %q is locked by another running backup: %w", dirPath, err)
		}
		return nil, fmt.Errorf("failed to lock snapshots root %q: %w", dirPath, err)
	}
	return func() {
		_ = dirFile.Close()
	}, nil
}

func resolveSnapshotDestination(snapshotsRoot, key string) (string, error) {
	if err := config.ValidateSubvolumeKey(key); err != nil {
		return "", err
	}
	cleanRoot := filepath.Clean(snapshotsRoot)
	destination := filepath.Join(cleanRoot, key)
	relative, err := filepath.Rel(cleanRoot, destination)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || strings.ContainsRune(relative, filepath.Separator) {
		return "", fmt.Errorf("btrfs subvolume key %q escapes snapshots root %q", key, snapshotsRoot)
	}
	return destination, nil
}

func (engine *BtrfsResticEngine) cleanSnapshotsDirectory(ctx context.Context) error {
	entries, err := os.ReadDir(engine.config.SnapshotsRoot)
	if err != nil {
		return fmt.Errorf("failed to read snapshots directory %q: %w", engine.config.SnapshotsRoot, err)
	}
	for _, entry := range entries {
		// Never follow symlinks (which could delete an external subvolume) and skip regular files.
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			engine.logger.Warn("Skipping non-directory or symlink entry in snapshots root", "entry", entry.Name())
			continue
		}
		snapshotPath := filepath.Join(engine.config.SnapshotsRoot, entry.Name())
		if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, nil, "btrfs", "subvolume", "delete", "--", snapshotPath); err != nil {
			engine.logger.Warn("Failed to delete btrfs snapshot during cleanup", "path", snapshotPath, "error", err)
		}
	}
	return nil
}

func (engine *BtrfsResticEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing BTRFS Restic Backup Engine")

	sortedSubvolumeKeys := slices.Sorted(maps.Keys(engine.config.Subvolumes))
	snapshotDestinations := make(map[string]string, len(sortedSubvolumeKeys))
	for _, key := range sortedSubvolumeKeys {
		dest, err := resolveSnapshotDestination(engine.config.SnapshotsRoot, key)
		if err != nil {
			return err
		}
		snapshotDestinations[key] = dest
	}

	releaseLock, err := acquireDirectoryLock(engine.config.SnapshotsRoot)
	if err != nil {
		return err
	}
	// Registered before the post-run cleanup defer so LIFO execution keeps the
	// lock held until post-run snapshot cleanup completes.
	defer releaseLock()

	if err := engine.cleanSnapshotsDirectory(ctx); err != nil {
		return err
	}

	for _, key := range sortedSubvolumeKeys {
		dest := snapshotDestinations[key]
		if _, err := os.Lstat(dest); err == nil {
			return fmt.Errorf("snapshot destination %q still exists after cleanup; refusing to create nested snapshot", dest)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("failed to stat snapshot destination %q: %w", dest, err)
		}
	}

	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
		defer cancel()
		if err := engine.cleanSnapshotsDirectory(cleanupCtx); err != nil {
			engine.logger.Warn("Post-run snapshot cleanup failed", "error", err)
		}
	}()

	for _, destinationSubvolumeKey := range sortedSubvolumeKeys {
		sourceSubvolumePath := engine.config.Subvolumes[destinationSubvolumeKey]
		destinationSnapshotPath := snapshotDestinations[destinationSubvolumeKey]

		if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, nil, "btrfs", "subvolume", "snapshot", "-r", "--", sourceSubvolumePath, destinationSnapshotPath); err != nil {
			engine.logger.Error("Failed to create btrfs snapshot", "source", sourceSubvolumePath, "destination", destinationSnapshotPath, "error", err)
			return fmt.Errorf("btrfs snapshot creation failed for %s: %w", destinationSnapshotPath, err)
		}
	}

	resticEnvironment := buildResticEnvironment(
		engine.config.Repository,
		engine.config.Password,
		engine.config.PackSize,
		engine.config.CacheDir,
	)

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", "version"); err != nil {
		return fmt.Errorf("restic version check failed: %w", err)
	}

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", "backup", "--exclude-caches", "--", engine.config.SnapshotsRoot); err != nil {
		if isResticIncompleteSnapshot(err) {
			engine.logger.Warn("Restic backup of btrfs snapshots completed with unreadable files (exit 3); snapshot was saved and is valid", "error", err)
			return &PartialSuccessError{
				Code:    resticExitCodeIncomplete,
				Message: "restic backup of btrfs snapshots completed with unreadable files; snapshot saved",
				Err:     err,
			}
		}
		engine.logger.Error("Restic backup of btrfs snapshots failed", "error", err)
		return fmt.Errorf("restic backup of btrfs snapshots failed: %w", err)
	}

	return nil
}
