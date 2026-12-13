package strategies

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

// ----------------------------------------------------------------------------
// Restic Forget Engine
// ----------------------------------------------------------------------------

// ResticForgetEngine executes `restic forget` snapshot retention policies.
type ResticForgetEngine struct {
	jobName        string
	config         *config.ResticForgetConfig
	logger         *slog.Logger
	commandFactory CommandFactory
}

func NewResticForgetEngine(
	jobName string,
	forgetConfig *config.ResticForgetConfig,
	logger *slog.Logger,
	commandFactory CommandFactory,
) *ResticForgetEngine {
	return &ResticForgetEngine{
		jobName:        jobName,
		config:         forgetConfig,
		logger:         logger.With("job", jobName),
		commandFactory: commandFactory,
	}
}

func (engine *ResticForgetEngine) Name() string { return engine.jobName }

func buildForgetArgs(cfg *config.ResticForgetConfig) ([]string, error) {
	if err := config.ValidateResticForget(cfg); err != nil {
		return nil, err
	}

	args := []string{"forget"}
	keepCounts := []struct {
		flag string
		val  *int
	}{
		{"--keep-last", cfg.KeepLast},
		{"--keep-hourly", cfg.KeepHourly},
		{"--keep-daily", cfg.KeepDaily},
		{"--keep-weekly", cfg.KeepWeekly},
		{"--keep-monthly", cfg.KeepMonthly},
		{"--keep-yearly", cfg.KeepYearly},
	}
	for _, k := range keepCounts {
		if k.val != nil {
			args = append(args, k.flag+"="+strconv.Itoa(*k.val))
		}
	}

	if cfg.KeepWithin != "" {
		args = append(args, "--keep-within="+cfg.KeepWithin)
	}

	for _, host := range cfg.Hosts {
		args = append(args, "--host="+host)
	}
	for _, tag := range cfg.Tags {
		args = append(args, "--tag="+tag)
	}
	for _, p := range cfg.Paths {
		args = append(args, "--path="+p)
	}

	if cfg.GroupBy != nil {
		args = append(args, "--group-by="+*cfg.GroupBy)
	}

	if cfg.Prune {
		args = append(args, "--prune")
	}
	if cfg.DryRun {
		args = append(args, "--dry-run")
	}
	return args, nil
}

func (engine *ResticForgetEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Restic Forget Engine")

	forgetArgs, err := buildForgetArgs(engine.config)
	if err != nil {
		return err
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

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", forgetArgs...); err != nil {
		return fmt.Errorf("restic forget failed: %w", err)
	}

	return nil
}

// ----------------------------------------------------------------------------
// Restic Prune Engine
// ----------------------------------------------------------------------------

// ResticPruneEngine executes a standalone `restic prune` maintenance job.
type ResticPruneEngine struct {
	jobName        string
	config         *config.ResticPruneConfig
	logger         *slog.Logger
	commandFactory CommandFactory
}

func NewResticPruneEngine(
	jobName string,
	pruneConfig *config.ResticPruneConfig,
	logger *slog.Logger,
	commandFactory CommandFactory,
) *ResticPruneEngine {
	return &ResticPruneEngine{
		jobName:        jobName,
		config:         pruneConfig,
		logger:         logger.With("job", jobName),
		commandFactory: commandFactory,
	}
}

func (engine *ResticPruneEngine) Name() string { return engine.jobName }

func (engine *ResticPruneEngine) Execute(ctx context.Context) error {
	engine.logger.Info("Executing Restic Prune Engine")

	if engine.config == nil {
		return fmt.Errorf("restic_prune configuration is nil")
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

	pruneArgs := []string{"prune"}
	if engine.config.DryRun {
		pruneArgs = append(pruneArgs, "--dry-run")
	}

	if err := runSimpleCommand(ctx, engine.commandFactory, engine.logger, resticEnvironment, "restic", pruneArgs...); err != nil {
		return fmt.Errorf("restic prune failed: %w", err)
	}

	return nil
}
