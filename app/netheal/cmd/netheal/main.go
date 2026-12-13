package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/action"
	"github.com/MagicNeko-Project/netheal/internal/config"
	"github.com/MagicNeko-Project/netheal/internal/heal"
	"github.com/MagicNeko-Project/netheal/internal/notify"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

const defaultConfigPath = "/etc/netheal/config.yaml"

var (
	version   = "dev"
	gitCommit = ""
	buildDate = ""
)

func resolveVersionInfo() (resolvedVersion, resolvedCommit, resolvedDate string) {
	resolvedVersion, resolvedCommit, resolvedDate = version, gitCommit, buildDate
	if bi, ok := debug.ReadBuildInfo(); ok {
		if resolvedVersion == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			resolvedVersion = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if resolvedCommit == "" {
					resolvedCommit = s.Value
				}
			case "vcs.time":
				if resolvedDate == "" {
					resolvedDate = s.Value
				}
			}
		}
	}
	if resolvedVersion == "" {
		resolvedVersion = "dev"
	}
	if resolvedCommit == "" {
		resolvedCommit = "none"
	}
	if resolvedDate == "" {
		resolvedDate = "unknown"
	}
	return resolvedVersion, resolvedCommit, resolvedDate
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "run":
		return cmdRun(args[1:], stderr)
	case "check":
		return cmdCheck(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "validate":
		return cmdValidate(args[1:], stdout, stderr)
	case "version", "--version", "-version":
		v, c, d := resolveVersionInfo()
		fmt.Fprintf(stdout, "%s %s (commit: %s, built: %s)\n", filepath.Base(os.Args[0]), v, c, d)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: netheal <subcommand> [flags]

Subcommands:
  run        Run the connectivity monitor and self-healing daemon
  check      Execute one probe cycle immediately and exit 0 (online) or 1 (offline)
  status     Inspect persisted healing state and reboot budget usage
  validate   Parse and strictly validate a YAML configuration file
  version    Print version and build metadata`)
}

func cmdRun(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDaemon(ctx, args, stderr)
}

func runDaemon(ctx context.Context, args []string, stderr io.Writer) int {
	var (
		configPath string
		stateFlag  string
		dryRun     bool
		logLevel   string
		logFormat  string
	)
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfigPath, "Path to YAML configuration file")
	fs.StringVar(&stateFlag, "state", "", "Override state JSON file path")
	fs.BoolVar(&dryRun, "dry-run", false, "Evaluate probes and state machine without executing actions or writing state")
	fs.StringVar(&logLevel, "log-level", "info", "Log level: debug, info, warn, error")
	fs.StringVar(&logFormat, "log-format", "text", "Log format: text, json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	logger, err := buildLogger(stderr, logLevel, logFormat)
	if err != nil {
		fmt.Fprintf(stderr, "invalid logging flags: %v\n", err)
		return 2
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		logger.Error("failed to load configuration", "path", configPath, "error", err)
		return 1
	}

	statePath := config.ResolveStateFile(stateFlag, cfg.StateFile, os.Getenv("STATE_DIRECTORY"))

	daemon := heal.NewDaemon(heal.DaemonOptions{
		Config:           cfg,
		StatePath:        statePath,
		DryRun:           dryRun,
		Checker:          probe.NewRunner(cfg.Probes, cfg.Monitor.Quorum),
		ActionRunner:     action.NewExecutor(dryRun, logger),
		Notifier:         notify.NewDispatcher(cfg.Notifications),
		Host:             heal.RealHost{},
		SDNotifier:       heal.NewSystemdNotifier(os.Getenv("NOTIFY_SOCKET")),
		WatchdogInterval: heal.WatchdogIntervalFromEnv(),
		Logger:           logger,
	})

	if err := daemon.Run(ctx); err != nil {
		logger.Error("daemon exited with error", "error", err)
		return 1
	}
	return 0
}

func cmdCheck(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		asJSON     bool
	)
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfigPath, "Path to YAML configuration file")
	fs.BoolVar(&asJSON, "json", false, "Output probe results as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "failed to load configuration: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cycle := probe.NewRunner(cfg.Probes, cfg.Monitor.Quorum).Check(ctx)
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(cycle)
	} else {
		verdict := "OFFLINE"
		if cycle.Online {
			verdict = "ONLINE"
		}
		fmt.Fprintf(stdout, "Status: %s (%d/%d probes passed, quorum %d) in %s\n",
			verdict, cycle.Passed, cycle.Total, cycle.Required, cycle.Duration.Round(time.Millisecond))
		for _, r := range cycle.Results {
			mark := "FAIL"
			if r.OK {
				mark = "OK"
			}
			if r.Error != "" {
				fmt.Fprintf(stdout, "  [%s] %s (%s %s) %.2fms - %s\n", mark, r.Name, r.Type, r.Target, r.LatencyMs, r.Error)
			} else {
				fmt.Fprintf(stdout, "  [%s] %s (%s %s) %.2fms\n", mark, r.Name, r.Type, r.Target, r.LatencyMs)
			}
		}
	}

	if !cycle.Online {
		return 1
	}
	return 0
}

type statusReport struct {
	StateFile       string                   `json:"state_file"`
	StateFileExists bool                     `json:"state_file_exists"`
	CurrentBootID   string                   `json:"current_boot_id,omitempty"`
	StaleBoot       bool                     `json:"stale_boot,omitempty"`
	State           heal.State               `json:"state"`
	RebootBudget    *heal.RebootBudgetStatus `json:"reboot_budget,omitempty"`
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		stateFlag  string
		asJSON     bool
	)
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", "", "Optional path to YAML configuration file")
	fs.StringVar(&stateFlag, "state", "", "Path to state JSON file (overrides config state_file)")
	fs.BoolVar(&asJSON, "json", false, "Output status as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	var (
		cfg       config.Config
		hasConfig bool
	)
	if configPath != "" {
		loaded, err := config.Load(configPath)
		if err != nil {
			fmt.Fprintf(stderr, "failed to load configuration: %v\n", err)
			return 1
		}
		cfg = loaded
		hasConfig = true
	} else if stateFlag == "" {
		if loaded, err := config.Load(defaultConfigPath); err == nil {
			cfg = loaded
			hasConfig = true
		}
	}

	statePath := config.ResolveStateFile(stateFlag, cfg.StateFile, os.Getenv("STATE_DIRECTORY"))
	st, existed, err := heal.LoadState(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "failed to read state file: %v\n", err)
		return 1
	}

	host := heal.RealHost{}
	bootID, _ := host.BootID()

	report := statusReport{
		StateFile:       statePath,
		StateFileExists: existed,
		CurrentBootID:   bootID,
		StaleBoot:       existed && st.BootID != "" && bootID != "" && st.BootID != bootID,
		State:           st,
	}

	if hasConfig {
		uptime, _ := host.Uptime()
		budget := heal.EvaluateRebootBudget(st.RebootHistory, cfg.RebootBudget, host.Now(), uptime, bootID)
		report.RebootBudget = &budget
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return 0
	}

	fmt.Fprintf(stdout, "State File:           %s (exists: %v)\n", report.StateFile, report.StateFileExists)
	if report.State.BootID != "" {
		if report.StaleBoot {
			fmt.Fprintf(stdout, "Boot ID:              %s (previous boot; current: %s)\n", report.State.BootID, report.CurrentBootID)
		} else {
			fmt.Fprintf(stdout, "Boot ID:              %s\n", report.State.BootID)
		}
	}
	fmt.Fprintf(stdout, "Phase:                %s\n", report.State.Phase)
	fmt.Fprintf(stdout, "Consecutive Failures: %d\n", report.State.ConsecutiveFailures)
	if report.State.CircuitReason != "" {
		fmt.Fprintf(stdout, "Circuit Reason:       %s\n", report.State.CircuitReason)
	}
	if !report.State.LastCheckAt.IsZero() {
		fmt.Fprintf(stdout, "Last Check:           %s\n", report.State.LastCheckAt.UTC().Format(time.RFC3339))
	}
	if !report.State.LastHealthyAt.IsZero() {
		fmt.Fprintf(stdout, "Last Healthy:         %s\n", report.State.LastHealthyAt.UTC().Format(time.RFC3339))
	}
	if report.State.ActiveIncident != nil {
		inc := report.State.ActiveIncident
		fmt.Fprintf(stdout, "Active Incident:      started %s (failures: %d, reboots: %d, actions: %d)\n",
			inc.StartedAt.UTC().Format(time.RFC3339), inc.TotalFailures, inc.Reboots, len(inc.Actions))
	}
	if report.RebootBudget != nil {
		rb := report.RebootBudget
		fmt.Fprintf(stdout, "Reboot Budget:        %d/%d in %s (allowed: %v",
			rb.Used, rb.Max, rb.Window.Std(), rb.Allowed)
		if rb.WaitForMinGap.Std() > 0 {
			fmt.Fprintf(stdout, ", min_gap remaining: %s", rb.WaitForMinGap.Std().Round(time.Second))
		}
		fmt.Fprintln(stdout, ")")
	}
	fmt.Fprintf(stdout, "Pending Alerts:       %d\n", len(report.State.PendingNotifications))
	return 0
}

func cmdValidate(args []string, stdout, stderr io.Writer) int {
	var configPath string
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfigPath, "Path to YAML configuration file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "configuration invalid: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Configuration valid: %d probe(s) (quorum: %s), %d action(s), %d notification target(s)\n",
		len(cfg.Probes), cfg.Monitor.Quorum.String(), len(cfg.Actions), len(cfg.Notifications))
	return 0
}

func buildLogger(w io.Writer, levelStr, formatStr string) (*slog.Logger, error) {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return nil, fmt.Errorf("unknown log level %q", levelStr)
	}

	opts := &slog.HandlerOptions{Level: level}
	switch strings.ToLower(strings.TrimSpace(formatStr)) {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("unknown log format %q", formatStr)
	}
}
