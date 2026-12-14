package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/pflag"

	"github.com/MagicNeko-Project/syncd/internal/client"
	"github.com/MagicNeko-Project/syncd/internal/compiler"
	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
	"github.com/MagicNeko-Project/syncd/internal/runtime"
)

const (
	defaultConfigFilename = "config.yaml"
	defaultConfigPath     = config.DefaultConfigDir + "/" + defaultConfigFilename
	envConfigPath         = config.AppEnvPrefix + "_CONFIG"
	defaultWatchInterval  = 2 * time.Second
)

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
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "id":
		return cmdID(args[1:], stdout, stderr)
	case "validate":
		return cmdValidate(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "render":
		return cmdRender(args[1:], stdout, stderr)
	case "init-folders":
		return cmdInitFolders(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "peers":
		return cmdPeers(args[1:], stdout, stderr)
	case "inspect":
		return cmdInspect(args[1:], stdout, stderr)
	case "conflicts":
		return cmdConflicts(args[1:], stdout, stderr)
	case "rescan":
		return cmdRescan(args[1:], stdout, stderr)
	case "revert":
		return cmdRevert(args[1:], stdout, stderr)
	case "override":
		return cmdOverride(args[1:], stdout, stderr)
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
	fmt.Fprintf(w, `Usage: %s <subcommand> [flags]

Core Commands (node or relay, dispatched by YAML kind):
  init           Generate persistent ECDSA P-384 cert.pem/key.pem (if absent) and print Device ID
  id             Print Device ID from identity/cert.pem
  validate       Strictly parse and validate a YAML configuration and its secret files
  run            Run the configured service (syncthing serve or private strelaysrv) via execve

Node Commands (kind: node):
  render         Compile and print hardened Syncthing config.xml (secrets redacted by default)
  init-folders   Explicitly create missing folder directories and .stfolder markers
  status         Inspect live node and folder status via control socket
  peers          Inspect peer connection and sync status via control socket
  inspect        Inspect needed files, sync errors, and local receive-only changes
  conflicts      Scan mounted folders for Syncthing conflict copies
  rescan         Trigger a folder rescan via control socket
  revert         Revert local changes on a receive or receive_encrypted folder
  override       Override remote changes from a send folder

Other:
  version        Print version and build metadata
`, config.AppName)
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		dirFlag    string
		kindFlag   string
	)
	fs := pflag.NewFlagSet("init", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to YAML configuration file")
	fs.StringVar(&dirFlag, "dir", "", "Identity directory path (mutually exclusive with --config; overrides $SYNCD_CONFIG)")
	fs.StringVar(&kindFlag, "kind", "", "Expected or bootstrap kind (node or relay; defaults to node when --dir is set or no config exists)")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	targetDir, kind, errCode, err := resolveIdentityTarget(dirFlag, configPath, kindFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return errCode
	}

	id, created, err := identity.EnsureIdentity(targetDir, commonNameForKind(kind))
	if err != nil {
		fmt.Fprintf(stderr, "initialize identity: %v\n", err)
		return 1
	}
	if created {
		fmt.Fprintf(stderr, "generated %s identity in %s\n", kind, targetDir)
	} else {
		fmt.Fprintf(stderr, "using existing %s identity in %s\n", kind, targetDir)
	}
	fmt.Fprintln(stdout, id.String())
	return 0
}

func cmdID(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		dirFlag    string
		kindFlag   string
	)
	fs := pflag.NewFlagSet("id", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to YAML configuration file")
	fs.StringVar(&dirFlag, "dir", "", "Identity directory path (mutually exclusive with --config; overrides $SYNCD_CONFIG)")
	fs.StringVar(&kindFlag, "kind", "", "Expected or default kind (node or relay)")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	targetDir, _, errCode, err := resolveIdentityTarget(dirFlag, configPath, kindFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return errCode
	}

	id, err := identity.LoadDeviceIDFromCert(filepath.Join(targetDir, identity.CertFilename))
	if err != nil {
		fmt.Fprintf(stderr, "read device ID: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, id.String())
	return 0
}

func cmdValidate(args []string, stdout, stderr io.Writer) int {
	var (
		configPath  string
		kindFlag    string
		skipSecrets bool
	)
	fs := pflag.NewFlagSet("validate", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to YAML configuration file")
	fs.StringVar(&kindFlag, "kind", "", "Require configuration kind (node or relay)")
	fs.BoolVar(&skipSecrets, "skip-secrets", false, "Skip checking secret file readability on disk")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	expectedKind, err := parseOptionalKindFlag(kindFlag)
	if err != nil {
		fmt.Fprintf(stderr, "invalid --kind: %v\n", err)
		return 2
	}

	resolvedCfg, err := resolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "resolve config path: %v\n", err)
		return 2
	}

	doc, err := config.LoadExpected(resolvedCfg, expectedKind)
	if err != nil {
		fmt.Fprintf(stderr, "configuration invalid: %v\n", err)
		return 1
	}

	switch doc.Kind {
	case config.KindRelay:
		cfg := *doc.Relay
		if !skipSecrets && cfg.TokenFile != "" {
			if _, err := config.ReadSecretFile(cfg.TokenFile); err != nil {
				fmt.Fprintf(stderr, "configuration invalid: token_file: %v\n", err)
				return 1
			}
		}
		certPath := filepath.Join(cfg.Identity, identity.CertFilename)
		if _, certErr := identity.LoadDeviceIDFromCert(certPath); certErr != nil && !errors.Is(certErr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "configuration invalid: relay identity certificate: %v\n", certErr)
			return 1
		}
		fmt.Fprintf(stdout, "Configuration valid (relay): listen=%s protocol=%s identity=%s\n", cfg.Listen, cfg.Protocol, filepath.Clean(cfg.Identity))
		return 0

	case config.KindNode:
		cfg := *doc.Node
		if !skipSecrets {
			if _, err := cfg.LoadSecrets(); err != nil {
				fmt.Fprintf(stderr, "configuration invalid: %v\n", err)
				return 1
			}
		}

		// If local cert.pem already exists, verify it is valid and no peer duplicates local identity.
		certPath := filepath.Join(cfg.Identity, identity.CertFilename)
		localID, certErr := identity.LoadDeviceIDFromCert(certPath)
		if certErr != nil && !errors.Is(certErr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "configuration invalid: local identity certificate: %v\n", certErr)
			return 1
		}
		if certErr == nil {
			for name, peer := range cfg.Peers {
				if peerID, pErr := identity.ParseDeviceID(peer.ID); pErr == nil && peerID == localID {
					fmt.Fprintf(stderr, "configuration invalid: peers.%s.id matches local identity (%s)\n", name, localID)
					return 1
				}
			}
		}

		fmt.Fprintf(stdout, "Configuration valid (node): %d listener(s), %d relay(s), %d peer(s), %d folder(s)\n",
			len(cfg.Transport.Listen), len(cfg.Transport.Relays), len(cfg.Peers), len(cfg.Folders))
		return 0

	default:
		fmt.Fprintf(stderr, "configuration invalid: unsupported kind %q\n", doc.Kind)
		return 1
	}
}

func cmdRender(args []string, stdout, stderr io.Writer) int {
	var (
		configPath  string
		showSecrets bool
	)
	fs := pflag.NewFlagSet("render", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.BoolVar(&showSecrets, "show-secrets", false, "Emit unredacted relay tokens and folder encryption passwords")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	resolvedCfg, err := resolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "resolve config path: %v\n", err)
		return 2
	}

	cfg, err := loadNodeConfig(resolvedCfg, "render")
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	localID, err := identity.LoadDeviceIDFromCert(filepath.Join(cfg.Identity, identity.CertFilename))
	if err != nil {
		fmt.Fprintf(stderr, "load local identity (run `%s init -c %s` first): %v\n", config.AppName, resolvedCfg, err)
		return 1
	}

	var secrets config.Secrets
	if showSecrets {
		secrets, err = cfg.LoadSecrets()
		if err != nil {
			fmt.Fprintf(stderr, "load secrets: %v\n", err)
			return 1
		}
	} else {
		// Validate that referenced secret files exist and are valid even when redacting output.
		if _, err := cfg.LoadSecrets(); err != nil {
			fmt.Fprintf(stderr, "validate secrets: %v\n", err)
			return 1
		}
	}

	rendered, err := compiler.Render(cfg, compiler.Options{
		LocalDeviceID: localID,
		Secrets:       secrets,
		RedactSecrets: !showSecrets,
	})
	if err != nil {
		fmt.Fprintf(stderr, "render config.xml: %v\n", err)
		return 1
	}

	_, _ = stdout.Write(rendered)
	return 0
}

func cmdInitFolders(args []string, stdout, stderr io.Writer) int {
	var configPath string
	fs := pflag.NewFlagSet("init-folders", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	resolvedCfg, err := resolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "resolve config path: %v\n", err)
		return 2
	}

	cfg, err := loadNodeConfig(resolvedCfg, "init-folders")
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	results, err := runtime.InitFolders(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "initialize folders: %v\n", err)
		return 1
	}

	if len(results) == 0 {
		fmt.Fprintln(stdout, "No folders configured.")
		return 0
	}
	for _, r := range results {
		var actions []string
		if r.CreatedDir {
			actions = append(actions, "created-dir")
		}
		if r.CreatedMarker {
			actions = append(actions, "created-stfolder")
		}
		if r.UpdatedIgnore {
			actions = append(actions, "updated-stignore")
		}
		if len(actions) == 0 {
			actions = append(actions, "ok")
		}
		fmt.Fprintf(stdout, "%s\t%s\t(%s)\n", r.FolderID, r.Path, strings.Join(actions, ", "))
	}
	return 0
}

func cmdRun(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		kindFlag   string
		dryRun     bool
	)
	fs := pflag.NewFlagSet("run", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to YAML configuration file")
	fs.StringVar(&kindFlag, "kind", "", "Require configuration kind before launching (node or relay)")
	fs.BoolVar(&dryRun, "dry-run", false, "Validate config and print redacted exec command without writing files or launching")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	expectedKind, err := parseOptionalKindFlag(kindFlag)
	if err != nil {
		fmt.Fprintf(stderr, "invalid --kind: %v\n", err)
		return 2
	}

	resolvedCfg, err := resolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "resolve config path: %v\n", err)
		return 2
	}

	doc, err := config.LoadExpected(resolvedCfg, expectedKind)
	if err != nil {
		fmt.Fprintf(stderr, "load config: %v\n", err)
		return 1
	}

	switch doc.Kind {
	case config.KindNode:
		return runNode(*doc.Node, dryRun, stdout, stderr)
	case config.KindRelay:
		return runRelay(*doc.Relay, dryRun, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "load config: unsupported kind %q\n", doc.Kind)
		return 1
	}
}

func runNode(cfg config.NodeConfig, dryRun bool, stdout, stderr io.Writer) int {
	runtimeDir := config.ResolveRuntimeDir(cfg.RuntimeDir, os.Getenv("RUNTIME_DIRECTORY"))

	if dryRun {
		planned, err := runtime.PlanRuntime(cfg, runtimeDir, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "validate runtime: %v\n", err)
			return 1
		}
		spec, err := runtime.BuildSyncthingExec(cfg, planned, os.Environ())
		if err != nil {
			fmt.Fprintf(stderr, "build syncthing command: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Kind:        %s\n", config.KindNode)
		fmt.Fprintf(stdout, "Device ID:   %s\n", planned.LocalDeviceID)
		fmt.Fprintf(stdout, "Runtime Dir: %s\n", planned.RuntimeDir)
		fmt.Fprintf(stdout, "Config XML:  %s\n", planned.ConfigXMLPath)
		if planned.APIKeyPath != "" {
			fmt.Fprintf(stdout, "API Key:     %s\n", planned.APIKeyPath)
		}
		fmt.Fprintf(stdout, "Exec:        %s %s\n", spec.Binary, strings.Join(spec.Argv[1:], " "))
		return 0
	}

	if _, err := runtime.PlanRuntime(cfg, runtimeDir, nil); err != nil {
		fmt.Fprintf(stderr, "validate runtime: %v\n", err)
		return 1
	}

	runLock, err := runtime.AcquireRunLock(cfg.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "acquire run lock: %v\n", err)
		return 1
	}
	defer func() { _ = runLock.Close() }()

	prepared, err := runtime.PrepareRuntime(cfg, runtimeDir, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "prepare runtime: %v\n", err)
		return 1
	}

	spec, err := runtime.BuildSyncthingExec(cfg, prepared, os.Environ())
	if err != nil {
		fmt.Fprintf(stderr, "build syncthing command: %v\n", err)
		return 1
	}

	if err := runtime.Exec(spec); err != nil {
		fmt.Fprintf(stderr, "exec syncthing: %v\n", err)
		return 1
	}
	return 0
}

func runRelay(cfg config.RelayConfig, dryRun bool, stdout, stderr io.Writer) int {
	spec, relayID, err := runtime.BuildRelayExec(cfg, os.Environ())
	if err != nil {
		fmt.Fprintf(stderr, "build relay command: %v\n", err)
		return 1
	}

	if dryRun {
		redacted := runtime.RedactedArgv(spec.Argv)
		fmt.Fprintf(stdout, "Kind:      %s\n", config.KindRelay)
		fmt.Fprintf(stdout, "Device ID: %s\n", relayID)
		fmt.Fprintf(stdout, "Identity:  %s\n", filepath.Clean(cfg.Identity))
		fmt.Fprintf(stdout, "Exec:      %s %s\n", spec.Binary, strings.Join(redacted[1:], " "))
		return 0
	}

	if err := runtime.Exec(spec); err != nil {
		fmt.Fprintf(stderr, "exec strelaysrv: %v\n", err)
		return 1
	}
	return 0
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		asJSON     bool
		watch      bool
		interval   time.Duration
	)
	fs := pflag.NewFlagSet("status", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.BoolVar(&asJSON, "json", false, "Output status as JSON")
	fs.BoolVar(&watch, "watch", false, "Continuously refresh status and compute live transfer rates")
	fs.DurationVar(&interval, "interval", defaultWatchInterval, "Refresh interval for --watch")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if interval <= 0 {
		fmt.Fprintf(stderr, "invalid --interval %v: must be greater than zero\n", interval)
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "status")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if watch {
		return runStatusWatch(ctx, c, interval, asJSON, stdout, stderr)
	}

	report, err := c.Status(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "query status: %v\n", err)
		return 1
	}

	if asJSON {
		return writeJSON(stdout, stderr, report)
	}

	renderStatusText(stdout, report)
	return 0
}

func runStatusWatch(ctx context.Context, c *client.Client, interval time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	isTTY := isTerminalWriter(stdout)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		prevIn         int64
		prevOut        int64
		prevUptime     int64
		prevTime       time.Time
		hasPrev        bool
		renderedFrames int
	)

	for {
		report, err := c.Status(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			if renderedFrames == 0 {
				fmt.Fprintf(stderr, "query status: %v\n", err)
				return 1
			}
			fmt.Fprintf(stderr, "warning: query status: %v\n", err)
			hasPrev = false
		} else {
			now := time.Now()
			if hasPrev {
				elapsed := now.Sub(prevTime).Seconds()
				if elapsed > 0 {
					var deltaIn, deltaOut int64
					// Clamp negative deltas when Syncthing restarts mid-watch.
					if report.UptimeSeconds >= prevUptime {
						if report.InBytesTotal > prevIn {
							deltaIn = report.InBytesTotal - prevIn
						}
						if report.OutBytesTotal > prevOut {
							deltaOut = report.OutBytesTotal - prevOut
						}
					}
					rxRate := int64(math.Round(float64(deltaIn) / elapsed))
					txRate := int64(math.Round(float64(deltaOut) / elapsed))
					report.InBytesPerSec = &rxRate
					report.OutBytesPerSec = &txRate
				}
			}
			prevIn = report.InBytesTotal
			prevOut = report.OutBytesTotal
			prevUptime = report.UptimeSeconds
			prevTime = now
			hasPrev = true

			if asJSON {
				if err := json.NewEncoder(stdout).Encode(report); err != nil {
					fmt.Fprintf(stderr, "encode json: %v\n", err)
					return 1
				}
			} else {
				var frame bytes.Buffer
				if isTTY {
					frame.WriteString("\x1b[H\x1b[2J")
				} else if renderedFrames > 0 {
					frame.WriteByte('\n')
				}
				renderStatusText(&frame, report)
				if _, err := stdout.Write(frame.Bytes()); err != nil {
					fmt.Fprintf(stderr, "write status: %v\n", err)
					return 1
				}
			}
			renderedFrames++
		}

		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
		}
	}
}

func renderStatusText(w io.Writer, report client.StatusReport) {
	fmt.Fprintf(w, "Device ID: %s\n", report.DeviceID)
	fmt.Fprintf(w, "Version:   %s\n", report.Version)
	fmt.Fprintf(w, "Uptime:    %s\n", formatDuration(report.UptimeSeconds))
	fmt.Fprintf(w, "Peers:     %d/%d connected\n", report.ConnectedPeers, report.TotalPeers)
	if report.InBytesPerSec != nil && report.OutBytesPerSec != nil {
		fmt.Fprintf(w, "Transfer:  rx=%s (%s/s) tx=%s (%s/s)\n",
			formatBytes(report.InBytesTotal), formatBytes(*report.InBytesPerSec),
			formatBytes(report.OutBytesTotal), formatBytes(*report.OutBytesPerSec))
	} else {
		fmt.Fprintf(w, "Transfer:  rx=%s tx=%s\n", formatBytes(report.InBytesTotal), formatBytes(report.OutBytesTotal))
	}

	if len(report.Folders) == 0 {
		return
	}

	hasLocalChanges := false
	for _, f := range report.Folders {
		if f.ReceiveOnlyTotalItems > 0 {
			hasLocalChanges = true
			break
		}
	}

	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if hasLocalChanges {
		fmt.Fprintln(tw, "FOLDER\tMODE\tSTATE\tSYNC\tNEED\tLOCAL\tERRORS")
	} else {
		fmt.Fprintln(tw, "FOLDER\tMODE\tSTATE\tSYNC\tNEED\tERRORS")
	}
	for _, f := range report.Folders {
		mode := f.Mode
		if mode == "" {
			mode = "-"
		}
		state := f.State
		if state == "" {
			state = "unknown"
		}
		errCol := fmt.Sprintf("%d", max(f.Errors, f.PullErrors))
		if f.Error != "" {
			errCol = sanitizeTableCell(f.Error)
		}
		if hasLocalChanges {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				f.ID, mode, state, formatFolderSync(f), formatFolderNeed(f),
				formatFolderLocalChanges(f), errCol)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				f.ID, mode, state, formatFolderSync(f), formatFolderNeed(f), errCol)
		}
	}
	_ = tw.Flush()
}

func cmdPeers(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		asJSON     bool
	)
	fs := pflag.NewFlagSet("peers", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.BoolVar(&asJSON, "json", false, "Output peers as JSON")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "peers")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	peers, err := c.Peers(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "query peers: %v\n", err)
		return 1
	}

	if asJSON {
		return writeJSON(stdout, stderr, peers)
	}

	if len(peers) == 0 {
		fmt.Fprintln(stdout, "No remote peers configured.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tSYNC\tTYPE\tADDRESS\tRX\tTX\tID")
	for _, p := range peers {
		state := "offline"
		switch {
		case p.Paused:
			state = "paused"
		case p.Connected:
			state = "online"
		}
		if p.Untrusted {
			state += " (untrusted)"
		}
		addr := p.Address
		if addr == "" {
			addr = "-"
		}
		connType := p.Type
		if connType == "" {
			connType = "-"
		}
		shortID := p.DeviceID
		if len(shortID) > 7 {
			shortID = shortID[:7]
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Name, state, formatPeerSync(p), connType, addr,
			formatBytes(p.InBytesTotal), formatBytes(p.OutBytesTotal), shortID)
	}
	_ = tw.Flush()
	return 0
}

func cmdInspect(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		folderID   string
		limit      int
		asJSON     bool
	)
	fs := pflag.NewFlagSet("inspect", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.StringVar(&folderID, "folder", "", "Folder ID to inspect (omit to inspect all folders)")
	fs.IntVar(&limit, "limit", client.DefaultInspectLimit, "Maximum items to display per diagnostic section")
	fs.BoolVar(&asJSON, "json", false, "Output inspection report as JSON")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if limit <= 0 {
		fmt.Fprintf(stderr, "invalid --limit %d: must be greater than zero\n", limit)
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "inspect")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := c.Inspect(ctx, folderID, limit)
	if err != nil {
		fmt.Fprintf(stderr, "inspect failed: %v\n", err)
		return 1
	}

	if asJSON {
		return writeJSON(stdout, stderr, report)
	}

	renderInspectText(stdout, report, strings.TrimSpace(folderID) != "")
	return 0
}

func renderInspectText(w io.Writer, report client.InspectReport, singleFolder bool) {
	if len(report.Folders) == 0 {
		fmt.Fprintln(w, "No folders configured.")
		return
	}

	printed := 0
	for _, f := range report.Folders {
		hasFindings := folderInspectHasFindings(f)
		if !singleFolder && !hasFindings {
			continue
		}
		if printed > 0 {
			fmt.Fprintln(w)
		}
		printed++

		mode := f.Mode
		if mode == "" {
			mode = "-"
		}
		state := f.State
		if state == "" {
			state = "unknown"
		}
		fmt.Fprintf(w, "Folder %s (%s, %s)\n", f.ID, mode, state)
		if !hasFindings {
			if f.Paused {
				fmt.Fprintln(w, "  Folder is paused.")
			} else {
				fmt.Fprintln(w, "  No needed items, errors, or local changes.")
			}
			continue
		}

		if f.Error != "" {
			fmt.Fprintf(w, "  Folder error: %s\n", f.Error)
		} else if !f.Paused && isInactiveFolderState(state) {
			switch state {
			case "error":
				fmt.Fprintln(w, "  Folder is in error state.")
			case "paused":
				fmt.Fprintln(w, "  Folder is paused.")
			default:
				fmt.Fprintln(w, "  Folder is not running.")
			}
		}

		needShown := len(f.Progress) + len(f.Queued) + len(f.Rest)
		if f.NeedTotalItems > 0 || needShown > 0 {
			fmt.Fprintf(w, "  Needed (%s):\n", formatItemsWithBytes(max(f.NeedTotalItems, int64(needShown)), f.NeedBytes))
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			for _, item := range f.Progress {
				fmt.Fprintf(tw, "    [syncing]\t%s\t%s\n", formatNeedItemDetail(item), item.Name)
			}
			for _, item := range f.Queued {
				fmt.Fprintf(tw, "    [queued]\t%s\t%s\n", formatNeedItemDetail(item), item.Name)
			}
			for _, item := range f.Rest {
				fmt.Fprintf(tw, "    [pending]\t%s\t%s\n", formatNeedItemDetail(item), item.Name)
			}
			_ = tw.Flush()
			if needShown > 0 && f.NeedTotalItems > int64(needShown) {
				fmt.Fprintf(w, "    ... and %d more (use --limit to show more)\n", f.NeedTotalItems-int64(needShown))
			}
		}

		if f.Errors > 0 || len(f.FileErrors) > 0 {
			fmt.Fprintf(w, "  Errors (%d):\n", max(f.Errors, int64(len(f.FileErrors))))
			for _, fe := range f.FileErrors {
				fmt.Fprintf(w, "    %s: %s\n", fe.Path, fe.Error)
			}
			if len(f.FileErrors) > 0 && f.Errors > int64(len(f.FileErrors)) {
				fmt.Fprintf(w, "    ... and %d more (use --limit to show more)\n", f.Errors-int64(len(f.FileErrors)))
			}
		}

		if f.ReceiveOnlyTotalItems > 0 || len(f.LocalChanged) > 0 {
			fmt.Fprintf(w, "  Local changes (%s):\n", formatItemsWithBytes(max(f.ReceiveOnlyTotalItems, int64(len(f.LocalChanged))), f.ReceiveOnlyChangedBytes))
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			for _, item := range f.LocalChanged {
				tag := "[changed]"
				if item.Deleted {
					tag = "[deleted]"
				}
				fmt.Fprintf(tw, "    %s\t%s\t%s\n", tag, formatNeedItemDetail(item), item.Name)
			}
			_ = tw.Flush()
			if len(f.LocalChanged) > 0 && f.ReceiveOnlyTotalItems > int64(len(f.LocalChanged)) {
				fmt.Fprintf(w, "    ... and %d more (use --limit to show more)\n", f.ReceiveOnlyTotalItems-int64(len(f.LocalChanged)))
			}
		}
	}

	if printed == 0 {
		fmt.Fprintln(w, "All folders healthy (no needed items, errors, or local changes).")
	}
}

func folderInspectHasFindings(f client.FolderInspect) bool {
	return (!f.Paused && isInactiveFolderState(f.State)) ||
		f.Error != "" ||
		f.NeedTotalItems > 0 ||
		f.Errors > 0 ||
		f.ReceiveOnlyTotalItems > 0 ||
		len(f.Progress) > 0 ||
		len(f.Queued) > 0 ||
		len(f.Rest) > 0 ||
		len(f.FileErrors) > 0 ||
		len(f.LocalChanged) > 0
}

func formatItemsWithBytes(items, nBytes int64) string {
	if nBytes > 0 {
		return fmt.Sprintf("%s, %s", formatItemCount(items), formatBytes(nBytes))
	}
	return formatItemCount(items)
}

func formatNeedItemDetail(item client.NeedItem) string {
	if item.Deleted {
		return "delete"
	}
	// Syncthing v1 emits "DIRECTORY"/"SYMLINK*"; v2 protobuf enums emit "FILE_INFO_TYPE_*".
	normalized := strings.TrimPrefix(item.Type, "FILE_INFO_TYPE_")
	switch normalized {
	case "DIRECTORY":
		return "dir"
	case "SYMLINK", "SYMLINK_FILE", "SYMLINK_DIRECTORY", "SYMLINK_UNKNOWN":
		return "symlink"
	default:
		return formatBytes(item.Size)
	}
}

func cmdConflicts(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		asJSON     bool
	)
	fs := pflag.NewFlagSet("conflicts", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.BoolVar(&asJSON, "json", false, "Output conflict report as JSON")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	expandedSocket, err := expandCLIPath(socketFlag)
	if err != nil {
		fmt.Fprintf(stderr, "invalid --socket path: %v\n", err)
		return 2
	}

	var targets []client.FolderTarget
	if expandedSocket != "" {
		c, err := client.New(expandedSocket, os.Getenv("STGUIAPIKEY"))
		if err != nil {
			fmt.Fprintf(stderr, "control client: %v\n", err)
			return 1
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		var qErr error
		targets, qErr = c.FolderTargets(ctx)
		if qErr != nil {
			fmt.Fprintf(stderr, "list folders from control socket: %v\n", qErr)
			return 1
		}
	} else {
		resolvedCfg, err := resolveConfigPath(configPath)
		if err != nil {
			fmt.Fprintf(stderr, "resolve config path: %v\n", err)
			return 2
		}
		cfg, err := loadNodeConfig(resolvedCfg, "conflicts")
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		ids := make([]string, 0, len(cfg.Folders))
		for id := range cfg.Folders {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			targets = append(targets, client.FolderTarget{
				ID:   id,
				Path: cfg.Folders[id].Path,
			})
		}
	}

	report, err := client.ScanConflicts(targets)
	if err != nil {
		fmt.Fprintf(stderr, "scan conflicts: %v\n", err)
		return 1
	}

	if asJSON {
		return writeJSON(stdout, stderr, report)
	}

	for _, s := range report.Skipped {
		fmt.Fprintf(stderr, "warning: skipped %q (%s): %s\n", s.FolderID, s.Path, s.Reason)
	}
	if report.SkippedTruncated > 0 {
		fmt.Fprintf(stderr, "warning: %d additional skipped path(s) omitted\n", report.SkippedTruncated)
	}
	if len(report.Conflicts) == 0 {
		fmt.Fprintln(stdout, "No conflict files found.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "FOLDER\tSIZE\tMODIFIED\tPATH")
	for _, cf := range report.Conflicts {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			cf.FolderID, formatBytes(cf.Size), cf.ModTime.Format(time.RFC3339), cf.RelPath)
	}
	_ = tw.Flush()
	return 0
}

func cmdRescan(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		folderID   string
	)
	fs := pflag.NewFlagSet("rescan", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.StringVar(&folderID, "folder", "", "Folder ID to rescan (omit to rescan all folders)")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}

	subpaths := fs.Args()
	if folderID == "" && len(subpaths) > 0 {
		fmt.Fprintln(stderr, "subpaths require --folder <id>")
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "rescan")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := c.Rescan(ctx, folderID, subpaths); err != nil {
		fmt.Fprintf(stderr, "rescan failed: %v\n", err)
		return 1
	}
	if folderID == "" {
		fmt.Fprintln(stdout, "Triggered rescan for all folders.")
	} else if len(subpaths) == 0 {
		fmt.Fprintf(stdout, "Triggered rescan for folder %q.\n", folderID)
	} else {
		fmt.Fprintf(stdout, "Triggered rescan for folder %q (%s).\n", folderID, strings.Join(subpaths, ", "))
	}
	return 0
}

func cmdRevert(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		folderID   string
	)
	fs := pflag.NewFlagSet("revert", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.StringVar(&folderID, "folder", "", "Receive or receive_encrypted folder ID to revert (required)")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		fmt.Fprintln(stderr, "--folder <id> is required")
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "revert")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reverted, err := c.Revert(ctx, folderID)
	if err != nil {
		fmt.Fprintf(stderr, "revert failed: %v\n", err)
		return 1
	}
	if !reverted {
		fmt.Fprintf(stdout, "Folder %q: no local changes to revert.\n", folderID)
		return 0
	}
	fmt.Fprintf(stdout, "Triggered revert for folder %q.\n", folderID)
	return 0
}

func cmdOverride(args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		socketFlag string
		folderID   string
	)
	fs := pflag.NewFlagSet("override", pflag.ContinueOnError)
	fs.StringVarP(&configPath, "config", "c", "", "Path to node YAML configuration file")
	fs.StringVar(&socketFlag, "socket", "", "Control Unix socket path (overrides --config)")
	fs.StringVar(&folderID, "folder", "", "Send folder ID to override remote changes from (required)")
	if code, ok := parseSubcommandFlags(fs, args, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		fmt.Fprintln(stderr, "--folder <id> is required")
		return 2
	}

	c, errCode, err := openControlClient(configPath, socketFlag, "override")
	if err != nil {
		fmt.Fprintf(stderr, "control client: %v\n", err)
		return errCode
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := c.Override(ctx, folderID); err != nil {
		fmt.Fprintf(stderr, "override failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Triggered override for folder %q.\n", folderID)
	return 0
}

func parseSubcommandFlags(fs *pflag.FlagSet, args []string, stdout, stderr io.Writer) (int, bool) {
	fs.SetOutput(stdout)
	err := fs.Parse(args)
	if err == nil {
		return 0, true
	}
	if errors.Is(err, pflag.ErrHelp) {
		return 0, false
	}
	fs.SetOutput(stderr)
	fmt.Fprintf(stderr, "%v\n", err)
	if fs.Usage != nil {
		fs.Usage()
	} else {
		fmt.Fprintf(stderr, "Usage of %s:\n", fs.Name())
		fs.PrintDefaults()
	}
	return 2, false
}

func expandCLIPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	return config.ExpandHomePath(trimmed)
}

func parseOptionalKindFlag(raw string) (config.Kind, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return config.ParseKind(raw)
}

func commonNameForKind(kind config.Kind) string {
	if kind == config.KindRelay {
		return identity.RelayCommonName
	}
	return identity.DefaultNodeCommonName
}

func loadNodeConfig(path, cmdName string) (config.NodeConfig, error) {
	cfg, err := config.LoadNode(path)
	if err != nil {
		if _, ok := errors.AsType[*config.KindMismatchError](err); ok {
			return config.NodeConfig{}, fmt.Errorf("%s only supports %q configs: %w", cmdName, config.KindNode, err)
		}
		return config.NodeConfig{}, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

func resolveConfigPath(flagValue string) (string, error) {
	userConfigDir, _ := os.UserConfigDir()
	return resolveConfigPathWith(
		flagValue,
		os.Getenv(envConfigPath),
		userConfigDir,
		defaultConfigPath,
		defaultConfigFilename,
		os.Geteuid() == 0,
		pathExists,
	)
}

func resolveConfigPathWith(flagValue, envValue, userConfigDir, systemPath, filename string, isRoot bool, exists func(string) bool) (string, error) {
	if trimmed := strings.TrimSpace(flagValue); trimmed != "" {
		return config.ExpandHomePath(trimmed)
	}
	if trimmed := strings.TrimSpace(envValue); trimmed != "" {
		return config.ExpandHomePath(trimmed)
	}

	var userPath string
	if trimmed := strings.TrimSpace(userConfigDir); trimmed != "" && filepath.IsAbs(trimmed) {
		userPath = filepath.Join(filepath.Clean(trimmed), config.AppName, filename)
	}

	if isRoot {
		if exists(systemPath) {
			return systemPath, nil
		}
		if userPath != "" && exists(userPath) {
			return userPath, nil
		}
		return systemPath, nil
	}

	if userPath != "" && exists(userPath) {
		return userPath, nil
	}
	if exists(systemPath) {
		return systemPath, nil
	}
	if userPath != "" {
		return userPath, nil
	}
	return systemPath, nil
}

func resolveIdentityTarget(dirFlag, configPath, kindFlag string) (string, config.Kind, int, error) {
	expectedKind, err := parseOptionalKindFlag(kindFlag)
	if err != nil {
		return "", "", 2, fmt.Errorf("invalid --kind: %w", err)
	}

	if strings.TrimSpace(dirFlag) != "" && strings.TrimSpace(configPath) != "" {
		return "", "", 2, errors.New("--dir and --config cannot be used together")
	}

	targetDir, err := expandCLIPath(dirFlag)
	if err != nil {
		return "", "", 2, fmt.Errorf("invalid --dir path: %w", err)
	}
	if targetDir != "" {
		if expectedKind == "" {
			expectedKind = config.KindNode
		}
		return filepath.Clean(targetDir), expectedKind, 0, nil
	}

	explicitConfig := strings.TrimSpace(configPath) != "" || strings.TrimSpace(os.Getenv(envConfigPath)) != ""

	resolvedCfg, err := resolveConfigPath(configPath)
	if err != nil {
		return "", "", 2, fmt.Errorf("resolve config path: %w", err)
	}

	if !explicitConfig {
		_, statErr := os.Stat(resolvedCfg)
		if errors.Is(statErr, os.ErrNotExist) {
			bootstrapKind := expectedKind
			if bootstrapKind == "" {
				bootstrapKind = config.KindNode
			}
			if bootstrapKind == config.KindRelay {
				dir, defErr := config.DefaultRelayIdentityDir()
				if defErr != nil {
					return "", "", 1, fmt.Errorf("resolve default relay identity dir: %w", defErr)
				}
				return dir, config.KindRelay, 0, nil
			}
			dir, defErr := config.DefaultIdentityDir()
			if defErr != nil {
				return "", "", 1, fmt.Errorf("resolve default identity dir: %w", defErr)
			}
			return dir, config.KindNode, 0, nil
		}
		if statErr != nil {
			return "", "", 1, fmt.Errorf("stat config %q: %w", resolvedCfg, statErr)
		}
	}

	doc, err := config.LoadExpected(resolvedCfg, expectedKind)
	if err != nil {
		return "", "", 1, fmt.Errorf("load config: %w", err)
	}
	return filepath.Clean(doc.IdentityDir()), doc.Kind, 0, nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func openControlClient(configPath, socketFlag, cmdName string) (*client.Client, int, error) {
	socketPath, err := expandCLIPath(socketFlag)
	if err != nil {
		return nil, 2, fmt.Errorf("invalid --socket path: %w", err)
	}
	if socketPath == "" {
		resolvedCfg, err := resolveConfigPath(configPath)
		if err != nil {
			return nil, 2, fmt.Errorf("resolve config path: %w", err)
		}
		cfg, err := loadNodeConfig(resolvedCfg, cmdName)
		if err != nil {
			return nil, 1, err
		}
		socketPath = cfg.ControlSocketPath()
		if socketPath == "" {
			return nil, 1, errors.New("control is not enabled in YAML (GUI/API is disabled)")
		}
	}
	c, err := client.New(socketPath, os.Getenv("STGUIAPIKEY"))
	if err != nil {
		return nil, 1, err
	}
	return c, 0, nil
}

func writeJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "encode json: %v\n", err)
		return 1
	}
	return 0
}

func formatBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatDuration(seconds int64) string {
	if seconds <= 0 {
		return "0s"
	}
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	mins := (seconds % 3600) / 60
	secs := seconds % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%dm %ds", mins, secs)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

func clampIncompletePercent(pct float64) float64 {
	if math.IsNaN(pct) || pct <= 0 {
		return 0
	}
	if math.IsInf(pct, 1) || pct >= 99.9 {
		return 99.9
	}
	rounded := math.Round(pct*10) / 10
	if rounded > 99.9 {
		return 99.9
	}
	return rounded
}

func sanitizeTableCell(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatItemCount(n int64) string {
	if n == 1 {
		return "1 item"
	}
	return fmt.Sprintf("%d items", n)
}

func isInactiveFolderState(state string) bool {
	switch state {
	case "", "unknown", "paused", "error":
		return true
	default:
		return false
	}
}

func formatFolderSync(f client.FolderDBStatus) string {
	if isInactiveFolderState(f.State) {
		return "-"
	}
	needItems := max(f.NeedTotalItems, f.NeedFiles)
	globalItems := max(f.GlobalTotalItems, f.GlobalFiles)
	if needItems == 0 && f.NeedBytes == 0 {
		return "100%"
	}
	var pct float64
	switch {
	case f.GlobalBytes > 0:
		pct = float64(f.InSyncBytes) * 100 / float64(f.GlobalBytes)
	case globalItems > 0:
		pct = float64(max(globalItems-needItems, 0)) * 100 / float64(globalItems)
	default:
		pct = 0
	}
	return fmt.Sprintf("%.1f%%", clampIncompletePercent(pct))
}

func formatFolderNeed(f client.FolderDBStatus) string {
	if isInactiveFolderState(f.State) {
		return "-"
	}
	needItems := max(f.NeedTotalItems, f.NeedFiles)
	if needItems == 0 && f.NeedBytes == 0 {
		return "0"
	}
	if f.NeedBytes > 0 {
		if needItems > 0 {
			return fmt.Sprintf("%d (%s)", needItems, formatBytes(f.NeedBytes))
		}
		return formatBytes(f.NeedBytes)
	}
	return formatItemCount(needItems)
}

func formatFolderLocalChanges(f client.FolderDBStatus) string {
	if f.ReceiveOnlyTotalItems <= 0 {
		return "-"
	}
	if f.ReceiveOnlyChangedBytes > 0 {
		return fmt.Sprintf("%d (%s)", f.ReceiveOnlyTotalItems, formatBytes(f.ReceiveOnlyChangedBytes))
	}
	return formatItemCount(f.ReceiveOnlyTotalItems)
}

func formatPeerSync(p client.PeerStatus) string {
	if p.Paused || p.RemoteState == "paused" || p.RemoteState == "notSharing" {
		return "-"
	}
	// Syncthing's aggregate /rest/db/completion?device=<id> returns all-zero counters
	// with remoteState="unknown" when a peer shares no unpaused folders (or when
	// completion could not be queried).
	if p.Completion == 0 && p.GlobalBytes == 0 && p.GlobalItems == 0 &&
		p.NeedBytes == 0 && p.NeedItems == 0 && p.NeedDeletes == 0 {
		return "-"
	}
	needCount := p.NeedItems + p.NeedDeletes
	if needCount == 0 && p.NeedBytes == 0 {
		return "100%"
	}
	pct := clampIncompletePercent(p.Completion)
	if p.NeedBytes > 0 {
		return fmt.Sprintf("%.1f%% (%s)", pct, formatBytes(p.NeedBytes))
	}
	return fmt.Sprintf("%.1f%% (%s)", pct, formatItemCount(needCount))
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
