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
	// exitProblemsFound separates "verify ran and reported problems" from
	// "verify could not run", so a scheduled check can tell them apart.
	exitProblemsFound = 3
)

const (
	defaultDataDir        = "/var/lib/segproxy"
	defaultAdminSock      = "/run/segproxy/admin.sock"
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

// directPublishNote warns that a direct-mode publish trusts the remote flags:
// a missing key publishes an unencrypted catalog backup, and a missing catalog
// remote publishes to the data remote.
const directPublishNote = "With --data-dir, add --data-remote to publish a catalog backup of the change,\n" +
	"and give --catalog-remote and --catalog-backup-key-file exactly as the daemon\n" +
	"runs with them."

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
			group:   "Daemon",
			name:    "status",
			summary: "Show the state of the running daemon",
			description: "Print the state of the running daemon: whether it is degraded, the health of\n" +
				"each remote, the latest catalog backup sequence, and local disk use.",
			run: runStatus,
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
			description: "Ask the running daemon to run one compaction: rewrite sparse segments\n" +
				"without their objects whose tombstone grace has expired, and remove the\n" +
				"draining and orphan segments that are due.",
			run: runCompact,
		},
		{
			group:   "Maintenance",
			name:    "verify",
			summary: "Check the remotes against the catalog",
			description: "Check that every segment in the catalog exists on the data remote with the\n" +
				"expected size and that the latest catalog backup can be read. With --sample,\n" +
				"also read flushed objects back and compare their SHA-256.\n\n" +
				"Exits 3 when the report lists a problem. With --data-dir, give --data-remote\n" +
				"and the other remote flags exactly as the daemon runs with them.",
			run: runVerify,
		},
		{
			group:   "Deletion",
			name:    "delete-repo",
			summary: "Delete one repository",
			description: "Tombstone every object of one repository and remove its restic locks. The\n" +
				"objects can be undeleted for at least the tombstone grace.\n\n" +
				directPublishNote,
			run: runDeleteRepo,
		},
		{
			group:   "Deletion",
			name:    "undelete",
			summary: "Undelete tombstoned objects",
			description: "Undelete objects that were tombstoned after --since and that compaction has\n" +
				"not purged yet.\n\n" +
				directPublishNote,
			run: runUndelete,
		},
		{
			group:   "Recovery",
			name:    "bootstrap",
			summary: "Rebuild a data directory from the remotes",
			description: "Rebuild a data directory from the remotes: restore the catalog from the latest\n" +
				"readable catalog backup, then add the segments flushed after it. With\n" +
				"--from-segments, rebuild the catalog by scanning every segment instead.\n\n" +
				"Bootstrap replaces the catalog, staging, cache and pinned objects in --data-dir,\n" +
				"so staged objects that were never flushed are lost. It then publishes a catalog\n" +
				"backup as a new writer, which stops any daemon still using the same remotes.\n" +
				"Give --catalog-remote and --catalog-backup-key-file exactly as the daemon runs\n" +
				"with them.",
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
			summary:     "Print version and build information",
			description: "Print version and build information.",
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
		c.printHint(fmt.Sprintf("run '%s' for usage", c.helpInvocation()))
		return exitUsage
	}
	if hint := hintFor(err); hint != "" {
		c.printHint(hint)
	}
	return exitFailure
}

// printHint suggests a next action. Hints go to stderr so that stdout carries
// nothing but the result.
func (c *cli) printHint(hint string) {
	fmt.Fprintf(c.stderr, "hint: %s\n", hint)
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

// logger returns the logger for the progress and warnings of the work a
// command does itself, and for the daemon. Log records go to stderr.
func (c *cli) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(c.stderr, nil))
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

const daemonAdminSockUsage = "Admin socket `path` of the running daemon"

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
		diskCap:              mustParseByteSize("13.5GiB"),
		stagingCap:           mustParseByteSize("3.5GiB"),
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
	storage.flags.StringVar(&o.dataDir, "data-dir", o.dataDir, "Local `dir` holding the catalog, staging, cache and restic locks")
	o.remotes.register(storage.flags)
	storage.flags.Var(&o.diskCap, "disk-cap", "Disk budget for the data directory; cached data packs are evicted to stay within it")
	storage.flags.Var(&o.stagingCap, "staging-cap", "Staged data above which uploads are refused until a flush frees space")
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
	compaction.flags.Var(&o.tombstoneGrace, "tombstone-grace", "Shortest time a deleted object stays tombstoned, and can be undeleted, before compaction may purge it")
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
	logger := c.logger()
	if err := serveUntilStopped(options, logger); err != nil {
		attributes := []any{"error", err}
		if hint := hintFor(err); hint != "" {
			attributes = append(attributes, "hint", hint)
		}
		logger.Error("daemon stopped", attributes...)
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
		return err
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

	logger.Info("daemon started", "addr", httpLn.Addr().String(), "tls", tlsCert != nil, "data_dir", options.dataDir)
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
		return serveInitResult{}, herr
	}
	res.unhydratedMeta = unhydrated
	if res.initialDataErr == nil && remErr != nil {
		logger.Warn("data remote failing", "error", remErr)
		res.initialDataErr = remErr
	}
	return res, nil
}

func runBootstrap(c *cli, args []string) int {
	var (
		// No default: the command replaces the directory's contents, so the
		// operator names the directory.
		dataDir      string
		remotes      remoteFlags
		fromSegments bool
	)
	group := newFlagGroup("Flags")
	group.flags.StringVar(&dataDir, "data-dir", dataDir, "Local `dir` to rebuild as a data directory; required; its catalog, staging, cache and pinned objects are replaced")
	remotes.register(group.flags)
	group.flags.BoolVar(&fromSegments, "from-segments", false, "Rebuild by scanning every segment instead of restoring a catalog backup; tombstones are lost, so deleted objects reappear")
	if _, err := c.parseFlags([]flagGroup{group}, args); err != nil {
		return c.fail(err)
	}
	if dataDir == "" {
		return c.fail(usageErrorf("--data-dir is required"))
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
		Logger:     c.logger(),
	}
	var report proxy.BootstrapReport
	if fromSegments {
		report, err = proxy.RebuildFromSegments(ctx, bootstrapConfig)
	} else {
		report, err = proxy.Bootstrap(ctx, bootstrapConfig)
	}
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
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
		Logger:        c.logger(),
	})
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	return exitOK
}

// catalogTarget selects how a command reaches a catalog: through the admin
// socket of the running daemon, or directly in the data directory of a
// stopped one. The command line always states which; nothing falls back.
type catalogTarget struct {
	adminSock string
	dataDir   string
	remotes   remoteFlags
}

func (t *catalogTarget) flagGroups() []flagGroup {
	daemon := newFlagGroup("Through the running daemon (default)")
	daemon.flags.StringVar(&t.adminSock, "admin-sock", defaultAdminSock, daemonAdminSockUsage)

	direct := newFlagGroup("Directly on the data directory of a stopped daemon")
	direct.flags.StringVar(&t.dataDir, "data-dir", "", "Data `dir` of the stopped daemon; selects this mode")
	t.remotes.register(direct.flags)
	return []flagGroup{daemon, direct}
}

func (t *catalogTarget) direct() bool { return t.dataDir != "" }

func (t *catalogTarget) validate(flags *pflag.FlagSet) error {
	if flags.Changed("data-dir") && t.dataDir == "" {
		return usageErrorf("--data-dir must not be empty")
	}
	if t.direct() {
		if flags.Changed("admin-sock") {
			return usageErrorf("--admin-sock cannot be combined with --data-dir")
		}
		for _, flagNeedingDataRemote := range []string{"catalog-remote", "catalog-backup-key-file"} {
			if flags.Changed(flagNeedingDataRemote) && t.remotes.dataRemoteURL == "" {
				return usageErrorf("--%s requires --data-remote", flagNeedingDataRemote)
			}
		}
		return nil
	}
	for _, directOnlyFlag := range []string{"data-remote", "catalog-remote", "catalog-backup-key-file"} {
		if flags.Changed(directOnlyFlag) {
			return usageErrorf("--%s applies only with --data-dir", directOnlyFlag)
		}
	}
	return nil
}

// openStoppedDataDir locks and opens the data directory of a daemon that is
// not running. It refuses a directory without a catalog, which opening would
// otherwise create empty.
func openStoppedDataDir(dataDir string) (st *store.Store, release func(), err error) {
	if _, err := os.Stat(store.CatalogPath(dataDir)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w in %s", store.ErrNoCatalog, dataDir)
		}
		return nil, nil, fmt.Errorf("inspect data directory: %w", err)
	}
	lock, err := store.AcquireLock(dataDir)
	if err != nil {
		return nil, nil, err
	}
	st, err = store.Open(dataDir)
	if err != nil {
		_ = lock.Release()
		return nil, nil, err
	}
	release = func() {
		_ = st.Close()
		_ = lock.Release()
	}
	return st, release, nil
}

// openForChange opens the stopped daemon's data directory for a command that
// changes the catalog. The flusher is nil unless --data-remote was given; with
// it the command can publish a catalog backup of its change. The remotes are
// checked before the data directory is touched.
func (t *catalogTarget) openForChange(logger *slog.Logger) (st *store.Store, flusher *proxy.Flusher, release func(), err error) {
	if t.remotes.dataRemoteURL == "" {
		st, release, err = openStoppedDataDir(t.dataDir)
		return st, nil, release, err
	}
	catalogBackupKey, err := t.remotes.readCatalogBackupKey()
	if err != nil {
		return nil, nil, nil, err
	}
	dataRemote, catalogRemote, err := t.remotes.open()
	if err != nil {
		return nil, nil, nil, err
	}
	st, release, err = openStoppedDataDir(t.dataDir)
	if err != nil {
		return nil, nil, nil, err
	}
	cacheMgr, err := proxy.NewCacheManager(st, 0, nil)
	if err != nil {
		release()
		return nil, nil, nil, fmt.Errorf("set up cache: %w", err)
	}
	flusher, err = proxy.NewFlusher(proxy.FlusherConfig{
		Store:      st,
		DataRemote: dataRemote,
		MetaRemote: catalogRemote,
		Cache:      cacheMgr,
		Staging:    proxy.NewStagingBudget(0, 0),
		MetaKey:    catalogBackupKey,
		Logger:     logger,
	})
	if err != nil {
		release()
		return nil, nil, nil, fmt.Errorf("set up flusher: %w", err)
	}
	return st, flusher, release, nil
}

const catalogBackupPendingHint = "the change is not in a catalog backup yet; the daemon publishes one after it starts"

func runUndelete(c *cli, args []string) int {
	var (
		target   catalogTarget
		sinceRaw = compactDuration(defaultTombstoneGrace)
		typeRaw  string
		repoRaw  string
	)
	selection := newFlagGroup("Selection")
	selection.flags.StringVar(&sinceRaw, "since", sinceRaw, "Undelete objects tombstoned after this `time`: a duration ago such as 24h, an RFC 3339 time, or Unix seconds")
	selection.flags.StringVar(&typeRaw, "type", typeRaw, "Limit to these comma-separated object `types` (config, keys, snapshots, index, data)")
	selection.flags.StringVar(&repoRaw, "repo", repoRaw, "Limit to the repository `name`; pass --repo \"\" for the root repository")
	flags, err := c.parseFlags(append([]flagGroup{selection}, target.flagGroups()...), args)
	if err != nil {
		return c.fail(err)
	}
	if err := target.validate(flags); err != nil {
		return c.fail(err)
	}
	repoSpecified := flags.Changed("repo")
	if err := format.ValidateRepoName(repoRaw); err != nil {
		return c.fail(invalidFlagValue(flags, "repo", err.Error()))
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

	var report undeleteReport
	if target.direct() {
		st, flusher, release, openErr := target.openForChange(c.logger())
		if openErr != nil {
			return c.fail(openErr)
		}
		defer release()
		var repoFilter *string
		if repoSpecified {
			repoFilter = &repoRaw
		}
		report, err = undeleteObjects(ctx, st, flusher, repoFilter, sinceUnix, types)
	} else {
		query := url.Values{}
		query.Set("since", strconv.FormatInt(sinceUnix, 10))
		if typeRaw != "" {
			query.Set("type", typeRaw)
		}
		if repoSpecified {
			query.Set("repo", repoRaw)
		}
		err = newAdminClient(target.adminSock).request(ctx, http.MethodPost, "/undelete", query, &report)
	}
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	if report.ObjectsUndeleted > 0 {
		c.printHint("if restic prune had removed these objects, run 'restic repair index' to rebuild the restic index")
		if report.CatalogBackupSequence == nil {
			c.printHint(catalogBackupPendingHint)
		}
	}
	return exitOK
}

func runDeleteRepo(c *cli, args []string) int {
	var (
		target  catalogTarget
		repoRaw string
	)
	selection := newFlagGroup("Selection")
	selection.flags.StringVar(&repoRaw, "repo", repoRaw, "Repository `name` to delete; required; pass --repo \"\" for the root repository")
	flags, err := c.parseFlags(append([]flagGroup{selection}, target.flagGroups()...), args)
	if err != nil {
		return c.fail(err)
	}
	if err := target.validate(flags); err != nil {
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

	// Objects tombstoned from this second on are the ones this command deletes;
	// the undelete hint names it so that it does not also undelete objects
	// restic deleted earlier.
	deletionStart := time.Now().UTC().Format(time.RFC3339)

	var report deleteRepoReport
	if target.direct() {
		st, flusher, release, openErr := target.openForChange(c.logger())
		if openErr != nil {
			return c.fail(openErr)
		}
		defer release()
		report, err = deleteRepository(ctx, st, flusher, repoRaw)
	} else {
		query := url.Values{}
		query.Set("repo", repoRaw)
		err = newAdminClient(target.adminSock).request(ctx, http.MethodPost, "/delete-repo", query, &report)
	}
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	if report.ObjectsTombstoned > 0 {
		undeleteCommand := fmt.Sprintf("%s undelete --repo %q --since %s", programName, report.Repo, deletionStart)
		if target.direct() {
			undeleteCommand += fmt.Sprintf(" --data-dir %q", target.dataDir)
		} else if flags.Changed("admin-sock") {
			undeleteCommand += fmt.Sprintf(" --admin-sock %q", target.adminSock)
		}
		c.printHint(fmt.Sprintf("for at least the tombstone grace, the objects can be undeleted with: %s", undeleteCommand))
	}
	if report.CatalogBackupSequence == nil {
		c.printHint(catalogBackupPendingHint)
	}
	return exitOK
}

func runVerify(c *cli, args []string) int {
	var (
		target    catalogTarget
		sampleRaw string
	)
	checks := newFlagGroup("Checks")
	checks.flags.StringVar(&sampleRaw, "sample", sampleRaw, "Read back this `count` (such as 20) or percentage (such as 5%) of flushed objects and compare their SHA-256")
	flags, err := c.parseFlags(append([]flagGroup{checks}, target.flagGroups()...), args)
	if err != nil {
		return c.fail(err)
	}
	if err := target.validate(flags); err != nil {
		return c.fail(err)
	}
	if target.direct() && target.remotes.dataRemoteURL == "" {
		return c.fail(usageErrorf("--data-remote is required with --data-dir"))
	}
	sampleCount, samplePct, err := parseSampleSpec(sampleRaw)
	if err != nil {
		return c.fail(invalidFlagValue(flags, "sample", err.Error()))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var report proxy.VerifyReport
	if target.direct() {
		catalogBackupKey, keyErr := target.remotes.readCatalogBackupKey()
		if keyErr != nil {
			return c.fail(keyErr)
		}
		dataRemote, catalogRemote, remoteErr := target.remotes.open()
		if remoteErr != nil {
			return c.fail(remoteErr)
		}
		st, release, openErr := openStoppedDataDir(target.dataDir)
		if openErr != nil {
			return c.fail(openErr)
		}
		defer release()
		report, err = proxy.Verify(ctx, proxy.VerifyConfig{
			Store:         st,
			DataRemote:    dataRemote,
			MetaRemote:    catalogRemote,
			MetaKey:       catalogBackupKey,
			SampleCount:   sampleCount,
			SamplePercent: samplePct,
		})
	} else {
		query := url.Values{}
		query.Set("sample", sampleRaw)
		err = newAdminClient(target.adminSock).request(ctx, http.MethodPost, "/verify", query, &report)
	}
	if err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	if report.HasProblems() {
		return exitProblemsFound
	}
	return exitOK
}

func runStatus(c *cli, args []string) int {
	return runDaemonCommand(c, args, http.MethodGet, "/status", &statusReport{})
}

func runFlush(c *cli, args []string) int {
	return runDaemonCommand(c, args, http.MethodPost, "/flush", &flushReport{})
}

func runCompact(c *cli, args []string) int {
	return runDaemonCommand(c, args, http.MethodPost, "/compact", &proxy.CompactReport{})
}

// runDaemonCommand runs a command that only the running daemon can answer and
// prints the report the daemon returns.
func runDaemonCommand(c *cli, args []string, method, endpoint string, report any) int {
	adminSock := defaultAdminSock
	group := newFlagGroup("Flags")
	group.flags.StringVar(&adminSock, "admin-sock", adminSock, daemonAdminSockUsage)
	if _, err := c.parseFlags([]flagGroup{group}, args); err != nil {
		return c.fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newAdminClient(adminSock).request(ctx, method, endpoint, nil, report); err != nil {
		return c.fail(err)
	}
	c.printJSON(report)
	return exitOK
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
