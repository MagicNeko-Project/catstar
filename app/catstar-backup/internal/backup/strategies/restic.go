package strategies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

// Restic exits 3 when some source files could not be read, but the snapshot
// was still created and is valid.
const resticExitCodeIncomplete = 3

func isResticIncompleteSnapshot(err error) bool {
	var exitStatus interface{ ExitCode() int }
	return errors.As(err, &exitStatus) && exitStatus.ExitCode() == resticExitCodeIncomplete
}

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

// ResticEngine executes direct Restic backups against a configured root path.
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
