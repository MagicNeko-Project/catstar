package strategies

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

const defaultCleanupTimeout = 2 * time.Minute

// BtrfsResticEngine snapshots configured Btrfs subvolumes read-only, backs them
// up with Restic, and cleans up the temporary snapshots on exit.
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
	rawConn, err := dirFile.SyscallConn()
	if err != nil {
		_ = dirFile.Close()
		return nil, fmt.Errorf("failed to access snapshots root %q descriptor for locking: %w", dirPath, err)
	}
	var flockErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		for {
			flockErr = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
			if !errors.Is(flockErr, unix.EINTR) {
				break
			}
		}
	}); ctrlErr != nil {
		_ = dirFile.Close()
		return nil, fmt.Errorf("failed to lock snapshots root %q: %w", dirPath, ctrlErr)
	}
	if flockErr != nil {
		_ = dirFile.Close()
		if errors.Is(flockErr, unix.EWOULDBLOCK) || errors.Is(flockErr, unix.EAGAIN) {
			return nil, fmt.Errorf("snapshots root %q is locked by another running backup: %w", dirPath, flockErr)
		}
		return nil, fmt.Errorf("failed to lock snapshots root %q: %w", dirPath, flockErr)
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
		} else if !errors.Is(err, fs.ErrNotExist) {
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
