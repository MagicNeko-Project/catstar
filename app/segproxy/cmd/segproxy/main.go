package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/proxy"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

const programName = "segproxy"

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const (
	defaultDataDir        = "/var/lib/segproxy"
	defaultAdminSock      = "/run/segproxy/admin.sock"
	defaultDiskCap        = "13.5GiB"
	defaultStagingCap     = "3.5GiB"
	defaultTombstoneGrace = 336 * time.Hour
)

var (
	version   = "dev"
	gitCommit = ""
	buildDate = ""
)

func init() {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			version = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if gitCommit == "" {
					gitCommit = s.Value
				}
			case "vcs.time":
				if buildDate == "" {
					buildDate = s.Value
				}
			}
		}
	}
	if gitCommit == "" {
		gitCommit = "none"
	}
	if buildDate == "" {
		buildDate = "unknown"
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// command describes one subcommand; the same entry drives dispatch, the
// command list and the header of the command's own help.
type command struct {
	group   string
	name    string
	summary string
	// arguments is what follows the command name in its usage line.
	arguments   string
	description string
	run         func(c *cli, args []string) int
}

func commands() []command {
	return []command{
		{
			group:   "Daemon",
			name:    "serve",
			summary: "Run the daemon",
			description: "Run the daemon: the restic REST server, the flusher that packs staged objects\n" +
				"into segments, and the compactor.",
			run: runServe,
		},
		{
			group:   "Maintenance",
			name:    "flush",
			summary: "Flush every staged object and publish a catalog backup now",
			description: "Ask the running daemon to flush every staged object to the data remote and\n" +
				"publish a catalog backup.",
			run: runFlush,
		},
		{
			group:   "Maintenance",
			name:    "compact",
			summary: "Run compaction now",
			description: "Ask the running daemon to run one compaction: compact sparse segments, purge\n" +
				"objects whose tombstone grace has expired, and remove the draining and orphan\n" +
				"segments that are due.",
			run: runCompact,
		},
		{
			group:   "Maintenance",
			name:    "verify",
			summary: "Check the remotes against the catalog",
			description: "Check that every segment in the catalog exists on the data remote with the\n" +
				"expected size and that the latest catalog backup can be read. With --sample,\n" +
				"also read flushed objects back and compare their SHA-256.",
			run: runVerify,
		},
		{
			group:   "Deletion",
			name:    "delete-repo",
			summary: "Delete one repository",
			description: "Tombstone every object of one repository and remove its restic locks. The\n" +
				"objects can be undeleted until the tombstone grace expires.",
			run: runDeleteRepo,
		},
		{
			group:   "Deletion",
			name:    "undelete",
			summary: "Undelete tombstoned objects",
			description: "Undelete objects that were tombstoned after --since and whose tombstone grace\n" +
				"has not expired.",
			run: runUndelete,
		},
		{
			group:   "Recovery",
			name:    "bootstrap",
			summary: "Rebuild a data directory from the remotes",
			description: "Rebuild a data directory from the remotes: restore the catalog from the latest\n" +
				"readable catalog backup, then add the segments flushed after it.",
			run: runBootstrap,
		},
		{
			group:       "Recovery",
			name:        "export",
			summary:     "Write repositories out as plain restic repositories",
			description: "Write one repository, or all of them, as plain restic repositories under --dest.",
			run:         runExport,
		},
		{
			group:       "Other",
			name:        "help",
			summary:     "Show help for a command",
			arguments:   "[command]",
			description: "Show the command list, or the help of the command named after 'help'.",
			run:         runHelp,
		},
		{
			group:       "Other",
			name:        "version",
			summary:     "Print version and build metadata",
			description: "Print version and build metadata.",
			run:         runVersion,
		},
	}
}

func findCommand(name string) (command, bool) {
	for _, candidate := range commands() {
		if candidate.name == name {
			return candidate, true
		}
	}
	return command{}, false
}

// cli carries the output streams and the active command of one invocation.
// Results go to stdout; errors and hints go to stderr.
type cli struct {
	stdout  io.Writer
	stderr  io.Writer
	command command
}

func run(args []string, stdout, stderr io.Writer) int {
	c := &cli{stdout: stdout, stderr: stderr}
	if len(args) == 0 {
		c.printCommandList(stderr)
		return exitUsage
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		name = "help"
	case "--version":
		name = "version"
	}
	selected, found := findCommand(name)
	if !found {
		return c.fail(usageErrorf("unknown command %q", name))
	}
	c.command = selected
	return selected.run(c, args[1:])
}

func (c *cli) printCommandList(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s <command> [flags]\n", programName)
	previousGroup := ""
	for _, listed := range commands() {
		if listed.group != previousGroup {
			fmt.Fprintf(w, "\n%s:\n", listed.group)
			previousGroup = listed.group
		}
		fmt.Fprintf(w, "  %-13s %s\n", listed.name, listed.summary)
	}
	fmt.Fprintf(w, "\nRun '%s <command> --help' for the flags of a command.\n", programName)
}

func runHelp(c *cli, args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if _, err := c.parseFlags(nil, args); err != nil {
			return c.fail(err)
		}
		c.printCommandList(c.stdout)
		return exitOK
	}
	topic, found := findCommand(args[0])
	if !found {
		c.command = command{}
		return c.fail(usageErrorf("unknown command %q", args[0]))
	}
	c.command = topic
	return topic.run(c, []string{"--help"})
}

func runVersion(c *cli, args []string) int {
	if _, err := c.parseFlags(nil, args); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.stdout, "%s %s (commit: %s, built: %s)\n", programName, version, gitCommit, buildDate)
	return exitOK
}

// usageError marks a mistake in how the command line was written, as opposed
// to an operation that was attempted and failed.
type usageError struct {
	message string
}

func (e *usageError) Error() string { return e.message }

func usageErrorf(messageFormat string, args ...any) error {
	return &usageError{message: fmt.Sprintf(messageFormat, args...)}
}

// invalidFlagValue reports a rejected flag value in the shape pflag itself
// uses for values it cannot parse, so every bad value reads the same.
func invalidFlagValue(flags *pflag.FlagSet, name string, reason string) error {
	return usageErrorf("invalid argument %q for %q flag: %s", flags.Lookup(name).Value.String(), "--"+name, reason)
}

// fail is the only place that prints a command-line error. It returns the
// process exit code for err.
func (c *cli) fail(err error) int {
	if errors.Is(err, pflag.ErrHelp) {
		// parseFlags has already printed the requested help.
		return exitOK
	}
	fmt.Fprintf(c.stderr, "error: %v\n", err)
	if _, isUsage := errors.AsType[*usageError](err); isUsage {
		fmt.Fprintf(c.stderr, "hint: run '%s' for usage\n", c.helpInvocation())
		return exitUsage
	}
	return exitFailure
}

func (c *cli) helpInvocation() string {
	if c.command.name == "" {
		return programName + " help"
	}
	return programName + " " + c.command.name + " --help"
}

// flagGroup is a titled set of flags; help prints each group under its title.
type flagGroup struct {
	title string
	flags *pflag.FlagSet
}

func newFlagGroup(title string) flagGroup {
	flags := pflag.NewFlagSet(title, pflag.ContinueOnError)
	flags.SortFlags = false
	return flagGroup{title: title, flags: flags}
}

// parseFlags parses args against all groups. It returns pflag.ErrHelp after
// printing the active command's help when --help was given.
func (c *cli) parseFlags(groups []flagGroup, args []string) (*pflag.FlagSet, error) {
	flags := pflag.NewFlagSet(c.command.name, pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	for _, group := range groups {
		flags.AddFlagSet(group.flags)
	}
	err := flags.Parse(args)
	if errors.Is(err, pflag.ErrHelp) {
		c.printCommandHelp(groups)
		return nil, err
	}
	if err != nil {
		return nil, &usageError{message: err.Error()}
	}
	if flags.NArg() > 0 {
		return nil, usageErrorf("unexpected argument %q", flags.Arg(0))
	}
	return flags, nil
}

// helpTextWidth is the column at which flag descriptions wrap in help output.
const helpTextWidth = 100

func (c *cli) printCommandHelp(groups []flagGroup) {
	arguments := c.command.arguments
	if arguments == "" {
		arguments = "[flags]"
	}
	fmt.Fprintf(c.stdout, "Usage: %s %s %s\n\n%s\n", programName, c.command.name, arguments, c.command.description)
	for _, group := range groups {
		fmt.Fprintf(c.stdout, "\n%s:\n%s", group.title, group.flags.FlagUsagesWrapped(helpTextWidth))
	}
}

func (c *cli) printJSON(result any) {
	encoded, _ := json.MarshalIndent(result, "", "  ")
	fmt.Fprintln(c.stdout, string(encoded))
}

// byteSize is a flag value such as "256MiB". It keeps the spelling it was
// given so help and error text show what the operator would type.
type byteSize struct {
	text  string
	bytes int64
}

func mustParseByteSize(text string) byteSize {
	var size byteSize
	if err := size.Set(text); err != nil {
		panic(fmt.Sprintf("invalid built-in size %q: %v", text, err))
	}
	return size
}

func (b *byteSize) Set(raw string) error {
	parsed, err := parseByteSize(raw)
	if err != nil {
		return err
	}
	*b = byteSize{text: strings.TrimSpace(raw), bytes: parsed}
	return nil
}

func (b *byteSize) String() string { return b.text }
func (b *byteSize) Type() string   { return "size" }

var errInvalidByteSize = errors.New("expected a positive size such as 512MiB or 1.5GiB")

func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	suffixes := []struct {
		suffix string
		mult   float64
	}{
		{"GiB", 1024 * 1024 * 1024},
		{"MiB", 1024 * 1024},
		{"KiB", 1024},
		{"GB", 1000 * 1000 * 1000},
		{"MB", 1000 * 1000},
		{"KB", 1000},
		{"G", 1024 * 1024 * 1024},
		{"M", 1024 * 1024},
		{"K", 1024},
		{"B", 1},
	}
	for _, entry := range suffixes {
		if len(s) > len(entry.suffix) && strings.EqualFold(s[len(s)-len(entry.suffix):], entry.suffix) {
			numPart := strings.TrimSpace(s[:len(s)-len(entry.suffix)])
			val, err := strconv.ParseFloat(numPart, 64)
			if err != nil || math.IsNaN(val) {
				return 0, errInvalidByteSize
			}
			scaled := val * entry.mult
			if scaled < 1 || scaled >= math.MaxInt64 {
				return 0, errInvalidByteSize
			}
			return int64(scaled), nil
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val <= 0 {
		return 0, errInvalidByteSize
	}
	return val, nil
}

// positiveDuration is a duration flag value that rejects zero and negative durations.
type positiveDuration time.Duration

func (d *positiveDuration) Set(raw string) error {
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("expected a duration such as 90m or 24h")
	}
	if parsed <= 0 {
		return errors.New("must be positive")
	}
	*d = positiveDuration(parsed)
	return nil
}

func (d *positiveDuration) String() string { return compactDuration(time.Duration(*d)) }
func (d *positiveDuration) Type() string   { return "duration" }

// compactDuration renders 24h0m0s as 24h and 1h30m0s as 1h30m.
func compactDuration(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}

// compactReadModeValue is the --compact-read-mode flag value.
type compactReadModeValue proxy.CompactReadMode

func (m *compactReadModeValue) Set(raw string) error {
	parsed, err := proxy.ParseCompactReadMode(raw)
	if err != nil {
		return fmt.Errorf("expected %s or %s", proxy.CompactReadRange, proxy.CompactReadFullStream)
	}
	*m = compactReadModeValue(parsed)
	return nil
}

func (m *compactReadModeValue) String() string { return string(*m) }
func (m *compactReadModeValue) Type() string   { return "mode" }

// remoteFlags are the flags that locate the remotes and unlock catalog backups.
type remoteFlags struct {
	dataRemoteURL        string
	catalogRemoteURL     string
	catalogBackupKeyFile string
}

func (r *remoteFlags) register(flags *pflag.FlagSet) {
	flags.StringVar(&r.dataRemoteURL, "data-remote", "", "Remote `url` that stores segments: a WebDAV endpoint (http://, https://, unix:///path/to.sock) or a local directory (file:///abs/path, /abs/path)")
	flags.StringVar(&r.catalogRemoteURL, "catalog-remote", "", "Separate `url` for catalog backups, in the same forms as --data-remote (default: the data remote)")
	flags.StringVar(&r.catalogBackupKeyFile, "catalog-backup-key-file", "", "Key `file` (32 bytes) that encrypts catalog backups (default: catalog backups are not encrypted)")
}

func (r *remoteFlags) readCatalogBackupKey() ([]byte, error) {
	key, err := store.ReadMetaKeyFile(r.catalogBackupKeyFile)
	if err != nil {
		return nil, fmt.Errorf("invalid argument %q for %q flag: %w", r.catalogBackupKeyFile, "--catalog-backup-key-file", err)
	}
	return key, nil
}

func (r *remoteFlags) open() (dataRemote, catalogRemote remote.RemoteStore, err error) {
	dataRemote, err = remote.Open(r.dataRemoteURL)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid argument %q for %q flag: %w", r.dataRemoteURL, "--data-remote", err)
	}
	if r.catalogRemoteURL == "" || r.catalogRemoteURL == r.dataRemoteURL {
		return dataRemote, dataRemote, nil
	}
	catalogRemote, err = remote.Open(r.catalogRemoteURL)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid argument %q for %q flag: %w", r.catalogRemoteURL, "--catalog-remote", err)
	}
	return dataRemote, catalogRemote, nil
}

const (
	dataDirUsage         = "Local `dir` holding the catalog, staging, cache and restic locks"
	daemonAdminSockUsage = "Admin socket `path` of the running daemon"
	diskCapUsage         = "Disk budget for the data directory; cached data packs are evicted to stay within it"
	stagingCapUsage      = "Staged data above which uploads are refused until a flush frees space"
)

type serveOptions struct {
	dataDir          string
	remotes          remoteFlags
	diskCap          byteSize
	stagingCap       byteSize
	cacheMaxPackSize byteSize

	listenAddr   string
	tlsCertPath  string
	tlsKeyPath   string
	htpasswdPath string
	privateRepos bool

	segmentSize      byteSize
	segmentMaxSize   byteSize
	flushMaxAge      positiveDuration
	flushConcurrency int
	flushOnSnapshot  bool

	tombstoneGrace       positiveDuration
	compactThreshold     float64
	compactInterval      positiveDuration
	compactMinSegmentAge positiveDuration
	compactDrainDelay    positiveDuration
	compactReadMode      compactReadModeValue

	adminSock string
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		dataDir:              defaultDataDir,
		diskCap:              mustParseByteSize(defaultDiskCap),
		stagingCap:           mustParseByteSize(defaultStagingCap),
		cacheMaxPackSize:     mustParseByteSize("32MiB"),
		listenAddr:           "127.0.0.1:8000",
		segmentSize:          mustParseByteSize("256MiB"),
		segmentMaxSize:       mustParseByteSize("512MiB"),
		flushMaxAge:          positiveDuration(2 * time.Hour),
		flushConcurrency:     2,
		tombstoneGrace:       positiveDuration(defaultTombstoneGrace),
		compactThreshold:     0.35,
		compactInterval:      positiveDuration(24 * time.Hour),
		compactMinSegmentAge: positiveDuration(24 * time.Hour),
		compactDrainDelay:    positiveDuration(1 * time.Hour),
		compactReadMode:      compactReadModeValue(proxy.CompactReadRange),
		adminSock:            defaultAdminSock,
	}
}

func (o *serveOptions) flagGroups() []flagGroup {
	storage := newFlagGroup("Storage")
	storage.flags.StringVar(&o.dataDir, "data-dir", o.dataDir, dataDirUsage)
	o.remotes.register(storage.flags)
	storage.flags.Var(&o.diskCap, "disk-cap", diskCapUsage)
	storage.flags.Var(&o.stagingCap, "staging-cap", stagingCapUsage)
	storage.flags.Var(&o.cacheMaxPackSize, "cache-max-pack-size", "Largest data pack that is cached whole on first read")

	server := newFlagGroup("REST server")
	server.flags.StringVar(&o.listenAddr, "listen", o.listenAddr, "Listen `address` of the restic REST server")
	server.flags.StringVar(&o.tlsCertPath, "tls-cert", o.tlsCertPath, "PEM certificate `file` that enables HTTPS on --listen; reloaded when it changes")
	server.flags.StringVar(&o.tlsKeyPath, "tls-key", o.tlsKeyPath, "PEM private key `file` for --tls-cert")
	server.flags.StringVar(&o.htpasswdPath, "htpasswd", o.htpasswdPath, "htpasswd `file` that enables Basic Auth")
	server.flags.BoolVar(&o.privateRepos, "private-repos", o.privateRepos, "Restrict each user to the repositories /<user> and /<user>/*; requires --htpasswd")

	flush := newFlagGroup("Flush")
	flush.flags.Var(&o.segmentSize, "segment-size", "Staged data that triggers a flush")
	flush.flags.Var(&o.segmentMaxSize, "segment-max-size", "Largest segment that a flush or a compaction writes; a single larger object gets a segment of its own")
	flush.flags.Var(&o.flushMaxAge, "flush-max-age", "Longest a staged object waits before it is flushed regardless of --segment-size")
	flush.flags.IntVar(&o.flushConcurrency, "flush-concurrency", o.flushConcurrency, "Number of segments uploaded in parallel")
	flush.flags.BoolVar(&o.flushOnSnapshot, "flush-on-snapshot", o.flushOnSnapshot, "Try to flush and publish a catalog backup before acknowledging each uploaded restic snapshot; the snapshot is acknowledged even if that fails")

	compaction := newFlagGroup("Deletion and compaction")
	compaction.flags.Var(&o.tombstoneGrace, "tombstone-grace", "How long a deleted object stays tombstoned, and can be undeleted, before compaction purges it")
	compaction.flags.Float64Var(&o.compactThreshold, "compact-threshold", o.compactThreshold, "Compact a segment once less than this `fraction` of its bytes is still needed")
	compaction.flags.Var(&o.compactInterval, "compact-interval", "Time between compaction runs")
	compaction.flags.Var(&o.compactMinSegmentAge, "compact-min-segment-age", "Age a segment must reach before compaction considers it")
	compaction.flags.Var(&o.compactDrainDelay, "compact-drain-delay", "How long a compacted segment stays on the data remote, as draining, before it is removed")
	compaction.flags.Var(&o.compactReadMode, "compact-read-mode", "How compaction reads the still-needed objects of a sparse segment: range or stream")

	administration := newFlagGroup("Administration")
	administration.flags.StringVar(&o.adminSock, "admin-sock", o.adminSock, "Admin socket `path`; empty disables the admin API")

	return []flagGroup{storage, server, flush, compaction, administration}
}

func (o *serveOptions) validate(flags *pflag.FlagSet) error {
	if o.remotes.dataRemoteURL == "" {
		return usageErrorf("--data-remote is required")
	}
	if o.segmentMaxSize.bytes < o.segmentSize.bytes {
		return usageErrorf("--segment-max-size (%s) must be at least --segment-size (%s)", o.segmentMaxSize.String(), o.segmentSize.String())
	}
	if o.flushConcurrency <= 0 {
		return invalidFlagValue(flags, "flush-concurrency", "must be positive")
	}
	if math.IsNaN(o.compactThreshold) || o.compactThreshold <= 0 || o.compactThreshold >= 1 {
		return invalidFlagValue(flags, "compact-threshold", "must be greater than 0 and less than 1")
	}
	if o.privateRepos && o.htpasswdPath == "" {
		return usageErrorf("--private-repos requires --htpasswd")
	}
	if (o.tlsCertPath == "") != (o.tlsKeyPath == "") {
		return usageErrorf("--tls-cert and --tls-key must be given together")
	}
	return nil
}

func runServe(c *cli, args []string) int {
	options := defaultServeOptions()
	flags, err := c.parseFlags(options.flagGroups(), args)
	if err != nil {
		return c.fail(err)
	}
	if err := options.validate(flags); err != nil {
		return c.fail(err)
	}

	// From here on the process is a daemon: its one fatal error is a log
	// record like everything else it reports, not a command-line error.
	logger := slog.New(slog.NewTextHandler(c.stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := serveUntilStopped(options, logger); err != nil {
		logger.Error("daemon stopped", "error", err)
		return exitFailure
	}
	return exitOK
}

func serveUntilStopped(options serveOptions, logger *slog.Logger) error {
	catalogBackupKey, err := options.remotes.readCatalogBackupKey()
	if err != nil {
		return err
	}
	notifier := newSDNotifierFromEnv()

	lock, err := store.AcquireLock(options.dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(options.dataDir)
	if err != nil {
		return fmt.Errorf("open data directory: %w", err)
	}
	defer func() { _ = st.Close() }()

	dataRemote, catalogRemote, err := options.remotes.open()
	if err != nil {
		return err
	}

	runCtx, cancelRun := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancelRun()

	stagingBudget := proxy.NewStagingBudget(options.stagingCap.bytes, 0)
	cacheMgr, err := proxy.NewCacheManager(st, options.diskCap.bytes, stagingBudget)
	if err != nil {
		return fmt.Errorf("set up cache: %w", err)
	}
	pins := proxy.NewReaderPins()

	initRes, err := initServeRemotes(runCtx, st, dataRemote, catalogRemote, cacheMgr, stagingBudget, logger)
	if err != nil {
		return err
	}

	var singleWriterErr error
	var singleWriterMu sync.Mutex

	flusher, err := proxy.NewFlusher(proxy.FlusherConfig{
		Store:                st,
		DataRemote:           dataRemote,
		MetaRemote:           catalogRemote,
		Cache:                cacheMgr,
		Staging:              stagingBudget,
		MetaKey:              catalogBackupKey,
		SegmentSize:          options.segmentSize.bytes,
		SegmentMaxSize:       options.segmentMaxSize.bytes,
		FlushMaxAge:          time.Duration(options.flushMaxAge),
		FlushConcurrency:     options.flushConcurrency,
		SegmentsDirReady:     initRes.segmentsDirReady,
		InitialDataRemoteErr: initRes.initialDataErr,
		UnhydratedMetaCount:  initRes.unhydratedMeta,
		OnFatalFence: func(err error) {
			singleWriterMu.Lock()
			singleWriterErr = err
			singleWriterMu.Unlock()
			cancelRun()
		},
		Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("set up flusher: %w", err)
	}

	compactor, err := proxy.NewCompactor(proxy.CompactorConfig{
		Store:            st,
		DataRemote:       dataRemote,
		Flusher:          flusher,
		Pins:             pins,
		Staging:          stagingBudget,
		SegmentMaxSize:   options.segmentMaxSize.bytes,
		TombstoneGrace:   time.Duration(options.tombstoneGrace),
		CompactThreshold: options.compactThreshold,
		CompactInterval:  time.Duration(options.compactInterval),
		MinSegmentAge:    time.Duration(options.compactMinSegmentAge),
		DrainDelay:       time.Duration(options.compactDrainDelay),
		ReadMode:         proxy.CompactReadMode(options.compactReadMode),
		Logger:           logger,
	})
	if err != nil {
		return fmt.Errorf("set up compactor: %w", err)
	}

	handler, err := proxy.NewHandler(proxy.HandlerConfig{
		Store:            st,
		DataRemote:       dataRemote,
		Cache:            cacheMgr,
		Staging:          stagingBudget,
		Pins:             pins,
		Flusher:          flusher,
		FlushOnSnapshot:  options.flushOnSnapshot,
		HtpasswdPath:     options.htpasswdPath,
		PrivateRepos:     options.privateRepos,
		CacheMaxPackSize: options.cacheMaxPackSize.bytes,
		Logger:           logger,
	})
	if err != nil {
		return fmt.Errorf("set up REST server: %w", err)
	}

	var tlsCert *reloadingCert
	if options.tlsCertPath != "" {
		tlsCert, err = newReloadingCert(options.tlsCertPath, options.tlsKeyPath, logger)
		if err != nil {
			return err
		}
	}

	httpLn, err := net.Listen("tcp", options.listenAddr)
	if err != nil {
		return fmt.Errorf("listen on --listen: %w", err)
	}
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if tlsCert != nil {
		httpSrv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: tlsCert.GetCertificate,
		}
	}

	var adminSrv *http.Server
	var adminLn net.Listener
	if options.adminSock != "" {
		if err := os.MkdirAll(filepath.Dir(options.adminSock), 0o750); err != nil {
			return fmt.Errorf("create admin socket directory: %w", err)
		}
		_ = os.Remove(options.adminSock)
		adminLn, err = net.Listen("unix", options.adminSock)
		if err != nil {
			return fmt.Errorf("listen on --admin-sock: %w", err)
		}
		if err := os.Chmod(options.adminSock, 0o600); err != nil {
			_ = adminLn.Close()
			_ = os.Remove(options.adminSock)
			return fmt.Errorf("restrict admin socket permissions: %w", err)
		}
		adminSrv = &http.Server{
			Handler:           buildAdminMux(st, dataRemote, catalogRemote, catalogBackupKey, cacheMgr, stagingBudget, pins, flusher, compactor),
			BaseContext:       func(net.Listener) context.Context { return runCtx },
			ReadHeaderTimeout: 10 * time.Second,
		}
		defer func() { _ = os.Remove(options.adminSock) }()
	}

	var wg sync.WaitGroup
	wg.Go(func() { flusher.Run(runCtx) })
	wg.Go(func() { compactor.Run(runCtx) })

	serverErrors := make(chan error, 2)
	go func() {
		var serveErr error
		if httpSrv.TLSConfig != nil {
			serveErr = httpSrv.ServeTLS(httpLn, "", "")
		} else {
			serveErr = httpSrv.Serve(httpLn)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serverErrors <- fmt.Errorf("REST server: %w", serveErr)
		}
	}()
	if adminSrv != nil {
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErrors <- fmt.Errorf("admin API server: %w", err)
			}
		}()
	}

	logger.Info("daemon started", "listen", httpLn.Addr().String(), "tls", tlsCert != nil, "data_dir", options.dataDir)
	notifiedReady := false
	if runCtx.Err() == nil {
		notifiedReady = true
		if err := notifier.notify("READY=1"); err != nil {
			logger.Warn("systemd notify failed", "state", "READY=1", "error", err)
		}
	}

	var serverErr error
	select {
	case <-runCtx.Done():
	case serverErr = <-serverErrors:
		cancelRun()
	}

	if notifiedReady {
		if err := notifier.notify("STOPPING=1"); err != nil {
			logger.Warn("systemd notify failed", "state", "STOPPING=1", "error", err)
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelShutdown()

	if adminSrv != nil {
		_ = adminSrv.Shutdown(shutdownCtx)
	}
	_ = httpSrv.Shutdown(shutdownCtx)
	wg.Wait()

	singleWriterMu.Lock()
	defer singleWriterMu.Unlock()
	return errors.Join(singleWriterErr, serverErr)
}

func buildAdminMux(
	st *store.Store,
	dataRemote remote.RemoteStore,
	metaRemote remote.RemoteStore,
	metaKey []byte,
	cacheMgr *proxy.CacheManager,
	staging *proxy.StagingBudget,
	pins *proxy.ReaderPins,
	flusher *proxy.Flusher,
	compactor *proxy.Compactor,
) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /flush", func(w http.ResponseWriter, r *http.Request) {
		if err := flusher.FlushAndPublish(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /compact", func(w http.ResponseWriter, r *http.Request) {
		report, err := compactor.CompactOnceReport(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, report)
	})
	mux.HandleFunc("POST /undelete", func(w http.ResponseWriter, r *http.Request) {
		sinceUnix, err := parseSince(r.URL.Query().Get("since"))
		if err != nil {
			http.Error(w, "since: "+err.Error(), http.StatusBadRequest)
			return
		}
		types, err := parseObjectTypes(r.URL.Query().Get("type"))
		if err != nil {
			http.Error(w, "type: "+err.Error(), http.StatusBadRequest)
			return
		}
		var repoFilter *string
		if r.URL.Query().Has("repo") {
			rv := r.URL.Query().Get("repo")
			if err := format.ValidateRepoName(rv); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			repoFilter = &rv
		}
		count, err := st.Undelete(r.Context(), repoFilter, sinceUnix, types)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if count > 0 {
			flusher.MarkMetaDirty()
			if err := flusher.PublishMetaIfDirty(r.Context()); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		writeJSON(w, map[string]any{"revived": count})
	})
	mux.HandleFunc("POST /delete-repo", func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has("repo") {
			http.Error(w, "repo query parameter is required", http.StatusBadRequest)
			return
		}
		rv := r.URL.Query().Get("repo")
		if err := format.ValidateRepoName(rv); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := st.DeleteRepo(r.Context(), rv, time.Now().Unix())
		if err != nil {
			if errors.Is(err, store.ErrRepoNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		flusher.MarkMetaDirty()
		locksRemoved, err := st.RemoveRepoLocks(rv)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := flusher.PublishMetaIfDirty(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{
			"repo":          rv,
			"tombstoned":    res.Tombstoned,
			"locks_removed": locksRemoved,
		})
	})
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, r *http.Request) {
		var sampleCount int
		if raw := strings.TrimSpace(r.URL.Query().Get("sample")); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 {
				http.Error(w, "invalid sample count", http.StatusBadRequest)
				return
			}
			sampleCount = v
		}
		var samplePct float64
		if raw := strings.TrimSpace(r.URL.Query().Get("sample_percent")); raw != "" {
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
				http.Error(w, "invalid sample_percent", http.StatusBadRequest)
				return
			}
			samplePct = v
		}
		report, err := proxy.Verify(r.Context(), proxy.VerifyConfig{
			Store:         st,
			DataRemote:    dataRemote,
			MetaRemote:    metaRemote,
			MetaKey:       metaKey,
			Pins:          pins,
			SampleCount:   sampleCount,
			SamplePercent: samplePct,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, report)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		seq, err := st.MetaSeq(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		segs, err := st.ActiveSegments(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		flStatus := flusher.StatusSnapshot()
		writeJSON(w, map[string]any{
			"meta_seq":              seq,
			"staged_bytes":          staging.Used(),
			"staging_cap_bytes":     staging.Cap(),
			"cache_bytes":           cacheMgr.CacheBytes(),
			"active_segments":       len(segs),
			"degraded":              flStatus.Degraded,
			"segments_dir_ready":    flStatus.SegmentsDirReady,
			"unhydrated_meta_count": flStatus.UnhydratedMetaCount,
			"data_remote":           flStatus.DataRemote,
			"meta_remote":           flStatus.MetaRemote,
		})
	})
	return mux
}

const (
	metaStartupTimeout = 60 * time.Second
	dataProbeTimeout   = 15 * time.Second
)

type serveInitResult struct {
	segmentsDirReady bool
	initialDataErr   error
	unhydratedMeta   int
}

// initServeRemotes runs control-plane initialization and fencing fail-closed first,
// then probes data-remote strictly on fresh deployments and degradably on initialized deployments.
func initServeRemotes(
	parentCtx context.Context,
	st *store.Store,
	dataRemote remote.RemoteStore,
	metaRemote remote.RemoteStore,
	cacheMgr *proxy.CacheManager,
	stagingBudget *proxy.StagingBudget,
	logger *slog.Logger,
) (serveInitResult, error) {
	metaCtx, metaCancel := context.WithTimeout(parentCtx, metaStartupTimeout)
	defer metaCancel()

	if err := metaRemote.EnsureDirs(metaCtx, "meta"); err != nil {
		return serveInitResult{}, fmt.Errorf("prepare catalog remote: %w", err)
	}
	if err := proxy.StartupRecoverLocalAndFence(metaCtx, st, metaRemote, cacheMgr, stagingBudget, logger); err != nil {
		return serveInitResult{}, fmt.Errorf("startup recovery: %w", err)
	}

	initialized, err := st.IsDataRemoteVerified(metaCtx)
	if err != nil {
		return serveInitResult{}, fmt.Errorf("read data remote state: %w", err)
	}

	if !initialized {
		if err := dataRemote.EnsureDirs(metaCtx, "segments"); err != nil {
			return serveInitResult{}, fmt.Errorf("prepare data remote for first use: %w", err)
		}
		if err := st.MarkDataRemoteVerified(metaCtx); err != nil {
			return serveInitResult{}, fmt.Errorf("record data remote state: %w", err)
		}
		return serveInitResult{segmentsDirReady: true}, nil
	}

	var res serveInitResult
	dataCtx, dataCancel := context.WithTimeout(parentCtx, dataProbeTimeout)
	defer dataCancel()

	if err := dataRemote.EnsureDirs(dataCtx, "segments"); err != nil {
		if errors.Is(parentCtx.Err(), context.Canceled) {
			return serveInitResult{}, parentCtx.Err()
		}
		logger.Warn("data remote failing", "error", err)
		res.initialDataErr = err
	} else {
		res.segmentsDirReady = true
		_ = st.MarkDataRemoteVerified(metaCtx)
	}

	unhydrated, remErr, herr := proxy.HydrateMissingPinnedMetaBestEffort(dataCtx, st, dataRemote, logger)
	if herr != nil {
		return serveInitResult{}, fmt.Errorf("fetch pinned objects: %w", herr)
	}
	res.unhydratedMeta = unhydrated
	if res.initialDataErr == nil && remErr != nil {
		res.initialDataErr = remErr
	}
	return res, nil
}

func runBootstrap(c *cli, args []string) int {
	var (
		dataDir      = defaultDataDir
		remotes      remoteFlags
		diskCap      = mustParseByteSize(defaultDiskCap)
		stagingCap   = mustParseByteSize(defaultStagingCap)
		fromSegments bool
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&dataDir, "data-dir", dataDir, "Local `dir` to rebuild as a data directory")
	remotes.register(group.flags)
	group.flags.BoolVar(&fromSegments, "from-segments", false, "Rebuild by scanning every segment instead of restoring a catalog backup; tombstones are lost, so deleted objects reappear")
	group.flags.Var(&diskCap, "disk-cap", diskCapUsage)
	group.flags.Var(&stagingCap, "staging-cap", stagingCapUsage)
	if _, err := c.parseFlags([]flagGroup{group}, args); err != nil {
		return c.fail(err)
	}
	if remotes.dataRemoteURL == "" {
		return c.fail(usageErrorf("--data-remote is required"))
	}
	catalogBackupKey, err := remotes.readCatalogBackupKey()
	if err != nil {
		return c.fail(err)
	}
	dataRemote, catalogRemote, err := remotes.open()
	if err != nil {
		return c.fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootstrapConfig := proxy.BootstrapConfig{
		DataDir:    dataDir,
		DataRemote: dataRemote,
		MetaRemote: catalogRemote,
		MetaKey:    catalogBackupKey,
		DiskCap:    diskCap.bytes,
		StagingCap: stagingCap.bytes,
		Logger:     slog.New(slog.NewTextHandler(c.stderr, nil)),
	}
	if fromSegments {
		err = proxy.RebuildFromSegments(ctx, bootstrapConfig)
	} else {
		err = proxy.Bootstrap(ctx, bootstrapConfig)
	}
	if err != nil {
		return c.fail(err)
	}
	return exitOK
}

func runExport(c *cli, args []string) int {
	var (
		destDir      string
		repo         string
		allRepos     bool
		dataDir      string
		remotes      remoteFlags
		fromSegments bool
		resume       bool
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&destDir, "dest", "", "Destination `dir` for the exported restic repository; must be empty unless --resume is given")
	group.flags.StringVar(&repo, "repo", "", "Repository `name` to export; pass --repo \"\" for the root repository")
	group.flags.BoolVar(&allRepos, "all-repos", false, "Export every repository: the root repository at --dest, the others at --dest/<repo>")
	remotes.register(group.flags)
	group.flags.StringVar(&dataDir, "data-dir", "", "Local `dir` of a stopped daemon; objects it still holds are copied from it instead of the data remote")
	group.flags.BoolVar(&fromSegments, "from-segments", false, "Export by scanning every segment instead of restoring a catalog backup; tombstones are lost, so deleted objects reappear")
	group.flags.BoolVar(&resume, "resume", false, "Continue into an existing export, skipping files whose SHA-256 already matches")
	flags, err := c.parseFlags([]flagGroup{group}, args)
	if err != nil {
		return c.fail(err)
	}
	repoSpecified := flags.Changed("repo")
	if allRepos && repoSpecified {
		return c.fail(usageErrorf("--all-repos cannot be combined with --repo"))
	}
	if err := format.ValidateRepoName(repo); err != nil {
		return c.fail(invalidFlagValue(flags, "repo", err.Error()))
	}
	if destDir == "" {
		return c.fail(usageErrorf("--dest is required"))
	}
	if fromSegments && dataDir != "" {
		return c.fail(usageErrorf("--from-segments cannot be combined with --data-dir"))
	}
	if fromSegments && resume {
		return c.fail(usageErrorf("--from-segments cannot be combined with --resume"))
	}
	if remotes.dataRemoteURL == "" && dataDir == "" {
		return c.fail(usageErrorf("--data-remote or --data-dir is required"))
	}

	catalogBackupKey, err := remotes.readCatalogBackupKey()
	if err != nil {
		return c.fail(err)
	}

	var dataRemote, catalogRemote remote.RemoteStore
	if remotes.dataRemoteURL != "" {
		dataRemote, catalogRemote, err = remotes.open()
		if err != nil {
			return c.fail(err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := proxy.Export(ctx, proxy.ExportConfig{
		DestDir:       destDir,
		Repo:          repo,
		RepoSpecified: repoSpecified,
		AllRepos:      allRepos,
		DataRemote:    dataRemote,
		MetaRemote:    catalogRemote,
		MetaKey:       catalogBackupKey,
		DataDir:       dataDir,
		FromSegments:  fromSegments,
		Resume:        resume,
		Logger:        slog.New(slog.NewTextHandler(c.stderr, nil)),
	})
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	return exitOK
}

func runUndelete(c *cli, args []string) int {
	var (
		adminSock = defaultAdminSock
		dataDir   = defaultDataDir
		remotes   remoteFlags
		sinceRaw  = compactDuration(defaultTombstoneGrace)
		typeRaw   string
		repoRaw   string
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&sinceRaw, "since", sinceRaw, "Undelete objects tombstoned after this `time`: a duration ago such as 24h, an RFC 3339 time, or Unix seconds")
	group.flags.StringVar(&typeRaw, "type", typeRaw, "Limit to these comma-separated object `types` (config, keys, snapshots, index, data)")
	group.flags.StringVar(&repoRaw, "repo", repoRaw, "Limit to the repository `name`; pass --repo \"\" for the root repository")
	group.flags.StringVar(&adminSock, "admin-sock", adminSock, daemonAdminSockUsage)
	group.flags.StringVar(&dataDir, "data-dir", dataDir, dataDirUsage)
	remotes.register(group.flags)
	flags, err := c.parseFlags([]flagGroup{group}, args)
	if err != nil {
		return c.fail(err)
	}
	repoSpecified := flags.Changed("repo")
	if err := format.ValidateRepoName(repoRaw); err != nil {
		return c.fail(invalidFlagValue(flags, "repo", err.Error()))
	}
	var repoFilter *string
	if repoSpecified {
		repoFilter = &repoRaw
	}
	sinceUnix, err := parseSince(sinceRaw)
	if err != nil {
		return c.fail(invalidFlagValue(flags, "since", err.Error()))
	}
	types, err := parseObjectTypes(typeRaw)
	if err != nil {
		return c.fail(invalidFlagValue(flags, "type", err.Error()))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if client, ok := tryAdminClient(adminSock); ok {
		q := url.Values{}
		q.Set("since", strconv.FormatInt(sinceUnix, 10))
		if typeRaw != "" {
			q.Set("type", typeRaw)
		}
		if repoSpecified {
			q.Set("repo", repoRaw)
		}
		body, err := postAdmin(ctx, client, "/undelete?"+q.Encode())
		if err != nil {
			return c.fail(err)
		}
		var out struct {
			Revived int64 `json:"revived"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return c.fail(fmt.Errorf("decode daemon response: %w", err))
		}
		c.printUndeleteResult(out.Revived)
		return exitOK
	}

	lock, err := store.AcquireLock(dataDir)
	if err != nil {
		return c.fail(err)
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(dataDir)
	if err != nil {
		return c.fail(fmt.Errorf("open data directory: %w", err))
	}
	defer func() { _ = st.Close() }()

	revived, err := st.Undelete(ctx, repoFilter, sinceUnix, types)
	if err != nil {
		return c.fail(err)
	}
	if revived > 0 && remotes.dataRemoteURL != "" {
		catalogBackupKey, err := remotes.readCatalogBackupKey()
		if err != nil {
			return c.fail(err)
		}
		dataRemote, catalogRemote, err := remotes.open()
		if err != nil {
			return c.fail(err)
		}
		if err := publishCatalogBackupOffline(ctx, st, dataRemote, catalogRemote, catalogBackupKey); err != nil {
			return c.fail(err)
		}
	}
	c.printUndeleteResult(revived)
	return exitOK
}

func (c *cli) printUndeleteResult(revived int64) {
	fmt.Fprintf(c.stdout, "revived %d object(s)\n", revived)
	if revived > 0 {
		fmt.Fprintln(c.stdout, "hint: if you pruned data/index packs, run 'restic repair index' to rebuild restic indexes")
	}
}

// publishCatalogBackupOffline publishes a catalog backup from a data directory
// that no daemon is serving.
func publishCatalogBackupOffline(ctx context.Context, st *store.Store, dataRemote, catalogRemote remote.RemoteStore, catalogBackupKey []byte) error {
	cacheMgr, err := proxy.NewCacheManager(st, 0, nil)
	if err != nil {
		return fmt.Errorf("set up cache: %w", err)
	}
	flusher, err := proxy.NewFlusher(proxy.FlusherConfig{
		Store:      st,
		DataRemote: dataRemote,
		MetaRemote: catalogRemote,
		Cache:      cacheMgr,
		Staging:    proxy.NewStagingBudget(0, 0),
		MetaKey:    catalogBackupKey,
	})
	if err != nil {
		return fmt.Errorf("set up flusher: %w", err)
	}
	if err := flusher.PublishMetaIfDirty(ctx); err != nil {
		return fmt.Errorf("publish catalog backup: %w", err)
	}
	return nil
}

func formatRepoLabel(repo string) string {
	if repo == "" {
		return `"" (root)`
	}
	return fmt.Sprintf("%q", repo)
}

func runDeleteRepo(c *cli, args []string) int {
	var (
		adminSock = defaultAdminSock
		dataDir   = defaultDataDir
		remotes   remoteFlags
		repoRaw   string
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&repoRaw, "repo", repoRaw, "Repository `name` to delete; required; pass --repo \"\" for the root repository")
	group.flags.StringVar(&adminSock, "admin-sock", adminSock, daemonAdminSockUsage)
	group.flags.StringVar(&dataDir, "data-dir", dataDir, dataDirUsage)
	remotes.register(group.flags)
	flags, err := c.parseFlags([]flagGroup{group}, args)
	if err != nil {
		return c.fail(err)
	}
	if !flags.Changed("repo") {
		return c.fail(usageErrorf(`--repo is required; pass --repo "" for the root repository`))
	}
	if err := format.ValidateRepoName(repoRaw); err != nil {
		return c.fail(invalidFlagValue(flags, "repo", err.Error()))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if client, ok := tryAdminClient(adminSock); ok {
		q := url.Values{}
		q.Set("repo", repoRaw)
		body, err := postAdmin(ctx, client, "/delete-repo?"+q.Encode())
		if err != nil {
			return c.fail(err)
		}
		var out struct {
			Repo         string `json:"repo"`
			Tombstoned   int64  `json:"tombstoned"`
			LocksRemoved int    `json:"locks_removed"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return c.fail(fmt.Errorf("decode daemon response: %w", err))
		}
		c.printDeleteRepoResult(out.Repo, out.Tombstoned, out.LocksRemoved)
		return exitOK
	}

	var (
		catalogBackupKey          []byte
		dataRemote, catalogRemote remote.RemoteStore
	)
	if remotes.dataRemoteURL != "" {
		catalogBackupKey, err = remotes.readCatalogBackupKey()
		if err != nil {
			return c.fail(err)
		}
		dataRemote, catalogRemote, err = remotes.open()
		if err != nil {
			return c.fail(err)
		}
	}

	lock, err := store.AcquireLock(dataDir)
	if err != nil {
		return c.fail(err)
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(dataDir)
	if err != nil {
		return c.fail(fmt.Errorf("open data directory: %w", err))
	}
	defer func() { _ = st.Close() }()

	res, err := st.DeleteRepo(ctx, repoRaw, time.Now().Unix())
	if err != nil {
		return c.fail(err)
	}
	locksRemoved, err := st.RemoveRepoLocks(repoRaw)
	if err != nil {
		return c.fail(fmt.Errorf("remove restic locks: %w", err))
	}
	if dataRemote != nil {
		if err := publishCatalogBackupOffline(ctx, st, dataRemote, catalogRemote, catalogBackupKey); err != nil {
			return c.fail(err)
		}
	}
	c.printDeleteRepoResult(repoRaw, res.Tombstoned, locksRemoved)
	return exitOK
}

func (c *cli) printDeleteRepoResult(repo string, tombstoned int64, locksRemoved int) {
	fmt.Fprintf(c.stdout, "deleted repository %s (tombstoned %d object(s), removed %d lock(s))\n", formatRepoLabel(repo), tombstoned, locksRemoved)
	if tombstoned > 0 {
		fmt.Fprintf(c.stdout, "hint: objects remain recoverable via 'segproxy undelete --repo %q' until --tombstone-grace expires\n", repo)
	}
}

func runVerify(c *cli, args []string) int {
	var (
		adminSock = defaultAdminSock
		dataDir   = defaultDataDir
		remotes   remoteFlags
		sampleRaw string
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&sampleRaw, "sample", sampleRaw, "Read back this `count` (such as 20) or percentage (such as 5%) of flushed objects and compare their SHA-256")
	group.flags.StringVar(&adminSock, "admin-sock", adminSock, daemonAdminSockUsage)
	group.flags.StringVar(&dataDir, "data-dir", dataDir, dataDirUsage)
	remotes.register(group.flags)
	flags, err := c.parseFlags([]flagGroup{group}, args)
	if err != nil {
		return c.fail(err)
	}
	sampleCount, samplePct, err := parseSampleSpec(sampleRaw)
	if err != nil {
		return c.fail(invalidFlagValue(flags, "sample", err.Error()))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var report proxy.VerifyReport
	if client, ok := tryAdminClient(adminSock); ok {
		q := url.Values{}
		q.Set("sample", strconv.Itoa(sampleCount))
		q.Set("sample_percent", strconv.FormatFloat(samplePct, 'f', 4, 64))
		body, err := postAdmin(ctx, client, "/verify?"+q.Encode())
		if err != nil {
			return c.fail(err)
		}
		if err := json.Unmarshal(body, &report); err != nil {
			return c.fail(fmt.Errorf("decode daemon response: %w", err))
		}
	} else {
		if remotes.dataRemoteURL == "" {
			return c.fail(usageErrorf("--data-remote is required when no daemon is running"))
		}
		catalogBackupKey, err := remotes.readCatalogBackupKey()
		if err != nil {
			return c.fail(err)
		}
		dataRemote, catalogRemote, err := remotes.open()
		if err != nil {
			return c.fail(err)
		}
		lock, err := store.AcquireLock(dataDir)
		if err != nil {
			return c.fail(err)
		}
		defer func() { _ = lock.Release() }()

		st, err := store.Open(dataDir)
		if err != nil {
			return c.fail(fmt.Errorf("open data directory: %w", err))
		}
		defer func() { _ = st.Close() }()

		report, err = proxy.Verify(ctx, proxy.VerifyConfig{
			Store:         st,
			DataRemote:    dataRemote,
			MetaRemote:    catalogRemote,
			MetaKey:       catalogBackupKey,
			SampleCount:   sampleCount,
			SamplePercent: samplePct,
		})
		if err != nil {
			return c.fail(err)
		}
	}

	c.printJSON(report)

	if len(report.MissingSegments) > 0 || len(report.SizeMismatches) > 0 || len(report.SamplesFailed) > 0 || report.MetaError != "" || (report.LatestMetaFile != "" && !report.MetaVerified) {
		return exitFailure
	}
	return exitOK
}

func runFlush(c *cli, args []string) int {
	return runDaemonRequest(c, args, "/flush")
}

func runCompact(c *cli, args []string) int {
	return runDaemonRequest(c, args, "/compact")
}

// runDaemonRequest posts to an admin endpoint that takes no parameters and
// prints the daemon's answer.
func runDaemonRequest(c *cli, args []string, endpoint string) int {
	adminSock := defaultAdminSock
	group := newFlagGroup("Flags")
	group.flags.StringVar(&adminSock, "admin-sock", adminSock, daemonAdminSockUsage)
	if _, err := c.parseFlags([]flagGroup{group}, args); err != nil {
		return c.fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	body, err := postAdmin(ctx, unixHTTPClient(adminSock), endpoint)
	if err != nil {
		return c.fail(err)
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		fmt.Fprintln(c.stdout, trimmed)
	}
	return exitOK
}

// postAdmin sends one request to the daemon's admin API and returns the body
// of a successful answer. A refusal by the daemon becomes an error carrying
// the daemon's own message.
func postAdmin(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact daemon: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read daemon response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(strings.TrimSpace(string(body)))
	}
	return body, nil
}

func unixHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func tryAdminClient(sockPath string) (*http.Client, bool) {
	if sockPath == "" {
		return nil, false
	}
	c := unixHTTPClient(sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/status", nil)
	resp, err := c.Do(req)
	if err != nil {
		return nil, false
	}
	_ = resp.Body.Close()
	return c, resp.StatusCode == http.StatusOK
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// parseSince converts a --since value to Unix seconds. An empty value means
// "from the beginning".
func parseSince(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	// Integers come first: "0" also parses as a zero duration, which would
	// turn "from the beginning" into "from now".
	if unixSec, err := strconv.ParseInt(s, 10, 64); err == nil {
		return unixSec, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d).Unix(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	return 0, errors.New("expected a duration such as 24h, an RFC 3339 time, or Unix seconds")
}

func parseObjectTypes(raw string) ([]format.ObjectType, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	var out []format.ObjectType
	for p := range strings.SplitSeq(s, ",") {
		t, err := format.ParseObjectType(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

var errInvalidSampleSpec = errors.New("expected a count such as 20 or a percentage such as 5%")

func parseSampleSpec(raw string) (count int, pct float64, err error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, 0, nil
	}
	if before, ok := strings.CutSuffix(s, "%"); ok {
		p, perr := strconv.ParseFloat(strings.TrimSpace(before), 64)
		if perr != nil || math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 100 {
			return 0, 0, errInvalidSampleSpec
		}
		return 0, p, nil
	}
	n, nerr := strconv.Atoi(s)
	if nerr != nil || n < 0 {
		return 0, 0, errInvalidSampleSpec
	}
	return n, 0, nil
}
