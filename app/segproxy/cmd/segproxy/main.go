package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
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

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/proxy"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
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
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 2
	}
	switch args[0] {
	case "version", "--version", "-version":
		fmt.Printf("%s %s (commit: %s, built: %s)\n", filepath.Base(os.Args[0]), version, gitCommit, buildDate)
		return 0
	case "-h", "--help", "help":
		printUsage()
		return 0
	case "serve":
		return runServe(args[1:])
	case "bootstrap":
		return runBootstrap(args[1:], false)
	case "rebuild-from-segments":
		return runBootstrap(args[1:], true)
	case "export":
		return runExport(args[1:])
	case "undelete":
		return runUndelete(args[1:])
	case "delete-repo":
		return runDeleteRepo(args[1:])
	case "verify":
		return runVerify(args[1:])
	case "flush":
		return runAdminTrigger(args[1:], "/flush")
	case "compact":
		return runAdminTrigger(args[1:], "/compact")
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", args[0])
		printUsage()
		return 2
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Usage: segproxy <subcommand> [flags]

Subcommands:
  serve                   Run restic REST proxy and background workers
  bootstrap               Rebuild local data-dir from latest remote meta-{seq}
  rebuild-from-segments   Catastrophic rebuild by scanning raw 48-byte .seg headers
  export                  Export repository into a standard local restic directory
  undelete                Revive tombstoned objects within tombstone_grace
  delete-repo             Tombstone a repository and clean up its local locks
  verify                  Verify remote segment inventory and optional SHA-256 sampling
  flush                   Trigger immediate flush and meta-{seq} publish
  compact                 Trigger immediate compaction and orphan GC cycle
  version                 Print version information`)
}

type commonConfig struct {
	dataDir              string
	adminSock            string
	dataRemoteURL        string
	metaRemoteURL        string
	metaKeyFile          string
	segmentSize          string
	segmentMaxSize       string
	flushMaxAge          time.Duration
	flushConcurrency     int
	flushOnSnapshot      bool
	diskCap              string
	stagingCap           string
	cacheMaxPackSize     string
	tombstoneGrace       time.Duration
	compactThreshold     float64
	compactInterval      time.Duration
	compactMinSegmentAge time.Duration
	compactDrainDelay    time.Duration
	compactReadMode      string
	listenAddr           string
	tlsCertPath          string
	tlsKeyPath           string
	htpasswdPath         string
	privateRepos         bool
}

func defaultCommonConfig() commonConfig {
	return commonConfig{
		listenAddr:           "127.0.0.1:8000",
		adminSock:            "/run/segproxy/admin.sock",
		dataDir:              "/var/lib/segproxy",
		segmentSize:          "256MiB",
		segmentMaxSize:       "512MiB",
		flushMaxAge:          2 * time.Hour,
		flushConcurrency:     2,
		diskCap:              "13.5GiB",
		stagingCap:           "3.5GiB",
		cacheMaxPackSize:     "32MiB",
		tombstoneGrace:       336 * time.Hour,
		compactThreshold:     0.35,
		compactInterval:      24 * time.Hour,
		compactMinSegmentAge: 24 * time.Hour,
		compactDrainDelay:    1 * time.Hour,
		compactReadMode:      string(proxy.CompactReadRange),
	}
}

func registerRemoteFlags(fs *flag.FlagSet, c *commonConfig) {
	fs.StringVar(&c.dataDir, "data-dir", c.dataDir, "Local state directory")
	fs.StringVar(&c.adminSock, "admin-sock", c.adminSock, "Unix socket path for control commands")
	fs.StringVar(&c.dataRemoteURL, "data-remote", c.dataRemoteURL, "Remote store for .seg files (http://, https://, unix:///path/to.sock, file:///abs/path, or /abs/path)")
	fs.StringVar(&c.metaRemoteURL, "meta-remote", c.metaRemoteURL, "Optional remote store for meta-{seq} snapshots (http://, https://, unix:///path/to.sock, file:///abs/path, or /abs/path)")
	fs.StringVar(&c.metaKeyFile, "meta-key-file", c.metaKeyFile, "Path to 32-byte key file for XChaCha20-Poly1305 snapshots")
	fs.StringVar(&c.diskCap, "disk-cap", c.diskCap, "Maximum total local disk budget")
	fs.StringVar(&c.stagingCap, "staging-cap", c.stagingCap, "Maximum staged data bytes before backpressure")
}

func runServe(args []string) int {
	cfg := defaultCommonConfig()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	registerRemoteFlags(fs, &cfg)
	fs.StringVar(&cfg.listenAddr, "listen", cfg.listenAddr, "Restic REST API listen address")
	fs.StringVar(&cfg.segmentSize, "segment-size", cfg.segmentSize, "Minimum segment size to trigger auto-flush")
	fs.StringVar(&cfg.segmentMaxSize, "segment-max-size", cfg.segmentMaxSize, "Maximum bytes per uploaded segment")
	fs.StringVar(&cfg.cacheMaxPackSize, "cache-max-pack-size", cfg.cacheMaxPackSize, "Maximum data pack size eligible for whole-pack cache coalescing")
	fs.DurationVar(&cfg.flushMaxAge, "flush-max-age", cfg.flushMaxAge, "Maximum age of staged object before flush")
	fs.IntVar(&cfg.flushConcurrency, "flush-concurrency", cfg.flushConcurrency, "Maximum concurrent remote segment uploads")
	fs.BoolVar(&cfg.flushOnSnapshot, "flush-on-snapshot", cfg.flushOnSnapshot, "Flush and publish synchronously on snapshot upload")
	fs.DurationVar(&cfg.tombstoneGrace, "tombstone-grace", cfg.tombstoneGrace, "Grace window after DELETE before compaction reclaims bytes")
	fs.Float64Var(&cfg.compactThreshold, "compact-threshold", cfg.compactThreshold, "Compact ACTIVE segments below retained ratio")
	fs.DurationVar(&cfg.compactInterval, "compact-interval", cfg.compactInterval, "Interval between compaction sweeps")
	fs.DurationVar(&cfg.compactMinSegmentAge, "compact-min-segment-age", cfg.compactMinSegmentAge, "Minimum age of an ACTIVE segment before compaction considers repacking it")
	fs.DurationVar(&cfg.compactDrainDelay, "compact-drain-delay", cfg.compactDrainDelay, "Delay after repacking before deleting DRAINING source segments remotely")
	fs.StringVar(&cfg.compactReadMode, "compact-read-mode", cfg.compactReadMode, "How compaction reads retained objects from sparse segments (range or stream)")
	fs.StringVar(&cfg.htpasswdPath, "htpasswd", cfg.htpasswdPath, "Optional htpasswd file for Basic Auth")
	fs.BoolVar(&cfg.privateRepos, "private-repos", cfg.privateRepos, "Restrict each authenticated user to /<user> and /<user>/* repos (requires --htpasswd)")
	fs.StringVar(&cfg.tlsCertPath, "tls-cert", cfg.tlsCertPath, "Optional PEM certificate file to enable HTTPS on --listen (auto-reloads on change)")
	fs.StringVar(&cfg.tlsKeyPath, "tls-key", cfg.tlsKeyPath, "Optional PEM private key file to enable HTTPS on --listen (requires --tls-cert)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if cfg.dataRemoteURL == "" {
		fmt.Fprintln(os.Stderr, "--data-remote is required")
		return 2
	}

	segSize, err := parseByteSize(cfg.segmentSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --segment-size: %v\n", err)
		return 2
	}
	if segSize <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --segment-size: must be positive")
		return 2
	}
	segMaxSize, err := parseByteSize(cfg.segmentMaxSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --segment-max-size: %v\n", err)
		return 2
	}
	if segMaxSize <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --segment-max-size: must be positive")
		return 2
	}
	if segMaxSize < segSize {
		fmt.Fprintf(os.Stderr, "invalid --segment-max-size: must be >= --segment-size\n")
		return 2
	}
	diskCap, err := parseByteSize(cfg.diskCap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --disk-cap: %v\n", err)
		return 2
	}
	if diskCap <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --disk-cap: must be positive")
		return 2
	}
	stagingCap, err := parseByteSize(cfg.stagingCap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --staging-cap: %v\n", err)
		return 2
	}
	if stagingCap <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --staging-cap: must be positive")
		return 2
	}
	cacheMaxPackSize, err := parseByteSize(cfg.cacheMaxPackSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --cache-max-pack-size: %v\n", err)
		return 2
	}
	if cacheMaxPackSize <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --cache-max-pack-size: must be positive")
		return 2
	}
	if cfg.flushMaxAge <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --flush-max-age: must be positive")
		return 2
	}
	if cfg.flushConcurrency <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --flush-concurrency: must be positive")
		return 2
	}
	if cfg.tombstoneGrace <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --tombstone-grace: must be positive")
		return 2
	}
	if math.IsNaN(cfg.compactThreshold) || math.IsInf(cfg.compactThreshold, 0) || cfg.compactThreshold <= 0 || cfg.compactThreshold >= 1 {
		fmt.Fprintf(os.Stderr, "invalid --compact-threshold: must be in (0, 1), got %v\n", cfg.compactThreshold)
		return 2
	}
	if cfg.compactInterval <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --compact-interval: must be positive")
		return 2
	}
	if cfg.compactMinSegmentAge <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --compact-min-segment-age: must be positive")
		return 2
	}
	if cfg.compactDrainDelay <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --compact-drain-delay: must be positive")
		return 2
	}
	compactReadMode, err := proxy.ParseCompactReadMode(cfg.compactReadMode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --compact-read-mode: %v\n", err)
		return 2
	}
	if cfg.privateRepos && cfg.htpasswdPath == "" {
		fmt.Fprintln(os.Stderr, "--private-repos requires --htpasswd")
		return 2
	}
	if (cfg.tlsCertPath == "") != (cfg.tlsKeyPath == "") {
		fmt.Fprintln(os.Stderr, "--tls-cert and --tls-key must both be set")
		return 2
	}
	metaKey, err := store.ReadMetaKeyFile(cfg.metaKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	notifier := newSDNotifierFromEnv()

	lock, err := store.AcquireLock(cfg.dataDir)
	if err != nil {
		logger.Error("lock failed", "err", err)
		return 1
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(cfg.dataDir)
	if err != nil {
		logger.Error("open store failed", "err", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	dataRemote, metaRemote, err := buildRemotes(cfg.dataRemoteURL, cfg.metaRemoteURL)
	if err != nil {
		logger.Error("init remote store failed", "err", err)
		return 1
	}

	runCtx, cancelRun := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancelRun()

	stagingBudget := proxy.NewStagingBudget(stagingCap, 0)
	cacheMgr, err := proxy.NewCacheManager(st, diskCap, stagingBudget)
	if err != nil {
		logger.Error("init cache manager failed", "err", err)
		return 1
	}
	pins := proxy.NewReaderPins()

	initRes, err := initServeRemotes(runCtx, st, dataRemote, metaRemote, cacheMgr, stagingBudget, logger)
	if err != nil {
		logger.Error("startup initialization failed", "err", err)
		return 1
	}

	var fencedErr error
	var fencedMu sync.Mutex

	flusher, err := proxy.NewFlusher(proxy.FlusherConfig{
		Store:                st,
		DataRemote:           dataRemote,
		MetaRemote:           metaRemote,
		Cache:                cacheMgr,
		Staging:              stagingBudget,
		MetaKey:              metaKey,
		SegmentSize:          segSize,
		SegmentMaxSize:       segMaxSize,
		FlushMaxAge:          cfg.flushMaxAge,
		FlushConcurrency:     cfg.flushConcurrency,
		SegmentsDirReady:     initRes.segmentsDirReady,
		InitialDataRemoteErr: initRes.initialDataErr,
		UnhydratedMetaCount:  initRes.unhydratedMeta,
		OnFatalFence: func(err error) {
			fencedMu.Lock()
			fencedErr = err
			fencedMu.Unlock()
			cancelRun()
		},
		Logger: logger,
	})
	if err != nil {
		logger.Error("init flusher failed", "err", err)
		return 1
	}

	compactor, err := proxy.NewCompactor(proxy.CompactorConfig{
		Store:            st,
		DataRemote:       dataRemote,
		Flusher:          flusher,
		Pins:             pins,
		Staging:          stagingBudget,
		SegmentMaxSize:   segMaxSize,
		TombstoneGrace:   cfg.tombstoneGrace,
		CompactThreshold: cfg.compactThreshold,
		CompactInterval:  cfg.compactInterval,
		MinSegmentAge:    cfg.compactMinSegmentAge,
		DrainDelay:       cfg.compactDrainDelay,
		ReadMode:         compactReadMode,
		Logger:           logger,
	})
	if err != nil {
		logger.Error("init compactor failed", "err", err)
		return 1
	}

	handler, err := proxy.NewHandler(proxy.HandlerConfig{
		Store:            st,
		DataRemote:       dataRemote,
		Cache:            cacheMgr,
		Staging:          stagingBudget,
		Pins:             pins,
		Flusher:          flusher,
		FlushOnSnapshot:  cfg.flushOnSnapshot,
		HtpasswdPath:     cfg.htpasswdPath,
		PrivateRepos:     cfg.privateRepos,
		CacheMaxPackSize: cacheMaxPackSize,
		Logger:           logger,
	})
	if err != nil {
		logger.Error("init HTTP handler failed", "err", err)
		return 1
	}

	var tlsCert *reloadingCert
	if cfg.tlsCertPath != "" {
		tlsCert, err = newReloadingCert(cfg.tlsCertPath, cfg.tlsKeyPath, logger)
		if err != nil {
			logger.Error("init TLS certificate failed", "err", err)
			return 1
		}
	}

	httpLn, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		logger.Error("listen HTTP failed", "addr", cfg.listenAddr, "err", err)
		return 1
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
	if cfg.adminSock != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.adminSock), 0o750); err != nil {
			logger.Error("create admin socket dir failed", "err", err)
			return 1
		}
		_ = os.Remove(cfg.adminSock)
		adminLn, err = net.Listen("unix", cfg.adminSock)
		if err != nil {
			logger.Error("listen admin socket failed", "path", cfg.adminSock, "err", err)
			return 1
		}
		if err := os.Chmod(cfg.adminSock, 0o600); err != nil {
			_ = adminLn.Close()
			_ = os.Remove(cfg.adminSock)
			logger.Error("chmod admin socket failed", "path", cfg.adminSock, "err", err)
			return 1
		}
		adminSrv = &http.Server{
			Handler:           buildAdminMux(st, dataRemote, metaRemote, metaKey, cacheMgr, stagingBudget, pins, flusher, compactor),
			BaseContext:       func(net.Listener) context.Context { return runCtx },
			ReadHeaderTimeout: 10 * time.Second,
		}
		defer func() { _ = os.Remove(cfg.adminSock) }()
	}

	var wg sync.WaitGroup
	wg.Go(func() { flusher.Run(runCtx) })
	wg.Go(func() { compactor.Run(runCtx) })

	errCh := make(chan error, 2)
	go func() {
		var serveErr error
		if httpSrv.TLSConfig != nil {
			serveErr = httpSrv.ServeTLS(httpLn, "", "")
		} else {
			serveErr = httpSrv.Serve(httpLn)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("HTTP server: %w", serveErr)
		}
	}()
	if adminSrv != nil {
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin server: %w", err)
			}
		}()
	}

	logger.Info("segproxy serving", "listen", httpLn.Addr().String(), "tls", tlsCert != nil, "data_dir", cfg.dataDir)
	notifiedReady := false
	if runCtx.Err() == nil {
		notifiedReady = true
		if err := notifier.notify("READY=1"); err != nil {
			logger.Warn("systemd notify failed", "state", "READY=1", "err", err)
		}
	}

	var exitCode int
	select {
	case <-runCtx.Done():
	case srvErr := <-errCh:
		logger.Error("server error", "err", srvErr)
		exitCode = 1
		cancelRun()
	}

	if notifiedReady {
		if err := notifier.notify("STOPPING=1"); err != nil {
			logger.Warn("systemd notify failed", "state", "STOPPING=1", "err", err)
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelShutdown()

	if adminSrv != nil {
		_ = adminSrv.Shutdown(shutdownCtx)
	}
	_ = httpSrv.Shutdown(shutdownCtx)
	wg.Wait()

	fencedMu.Lock()
	fErr := fencedErr
	fencedMu.Unlock()
	if fErr != nil {
		logger.Error("exiting due to split-brain fence", "err", fErr)
		return 1
	}

	return exitCode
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
		sinceUnix, err := parseSinceParam(r.URL.Query().Get("since"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		types, err := parseTypesParam(r.URL.Query().Get("type"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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
		return serveInitResult{}, fmt.Errorf("ensure remote /meta: %w", err)
	}
	if err := proxy.StartupRecoverLocalAndFence(metaCtx, st, metaRemote, cacheMgr, stagingBudget, logger); err != nil {
		return serveInitResult{}, fmt.Errorf("startup recovery and fence: %w", err)
	}

	initialized, err := st.IsDataRemoteVerified(metaCtx)
	if err != nil {
		return serveInitResult{}, fmt.Errorf("check data-remote verification state: %w", err)
	}

	if !initialized {
		if err := dataRemote.EnsureDirs(metaCtx, "segments"); err != nil {
			return serveInitResult{}, fmt.Errorf("ensure remote /segments on fresh deployment: %w", err)
		}
		if err := st.MarkDataRemoteVerified(metaCtx); err != nil {
			return serveInitResult{}, fmt.Errorf("record data-remote verified: %w", err)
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
		logger.Warn("starting in degraded mode: data-remote unreachable", "err", err)
		res.initialDataErr = err
	} else {
		res.segmentsDirReady = true
		_ = st.MarkDataRemoteVerified(metaCtx)
	}

	unhydrated, remErr, herr := proxy.HydrateMissingPinnedMetaBestEffort(dataCtx, st, dataRemote, logger)
	if herr != nil {
		return serveInitResult{}, fmt.Errorf("hydrate pinned metadata: %w", herr)
	}
	res.unhydratedMeta = unhydrated
	if res.initialDataErr == nil && remErr != nil {
		res.initialDataErr = remErr
	}
	return res, nil
}

func runBootstrap(args []string, rebuild bool) int {
	cfg := defaultCommonConfig()
	name := "bootstrap"
	if rebuild {
		name = "rebuild-from-segments"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	registerRemoteFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if cfg.dataRemoteURL == "" {
		fmt.Fprintln(os.Stderr, "--data-remote is required")
		return 2
	}
	diskCap, err := parseByteSize(cfg.diskCap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --disk-cap: %v\n", err)
		return 2
	}
	if diskCap <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --disk-cap: must be positive")
		return 2
	}
	stagingCap, err := parseByteSize(cfg.stagingCap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --staging-cap: %v\n", err)
		return 2
	}
	if stagingCap <= 0 {
		fmt.Fprintln(os.Stderr, "invalid --staging-cap: must be positive")
		return 2
	}
	metaKey, err := store.ReadMetaKeyFile(cfg.metaKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	dataRemote, metaRemote, err := buildRemotes(cfg.dataRemoteURL, cfg.metaRemoteURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bCfg := proxy.BootstrapConfig{
		DataDir:    cfg.dataDir,
		DataRemote: dataRemote,
		MetaRemote: metaRemote,
		MetaKey:    metaKey,
		DiskCap:    diskCap,
		StagingCap: stagingCap,
		Logger:     slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	if rebuild {
		err = proxy.RebuildFromSegments(ctx, bCfg)
	} else {
		err = proxy.Bootstrap(ctx, bCfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s failed: %v\n", name, err)
		return 1
	}
	return 0
}

func runExport(args []string) int {
	var (
		destDir       string
		repo          string
		allRepos      bool
		dataDir       string
		dataRemoteURL string
		metaRemoteURL string
		metaKeyFile   string
		fromSegments  bool
		resume        bool
	)
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.StringVar(&destDir, "dest", "", "Destination directory for the exported standard restic repository (must be empty unless --resume is set)")
	fs.StringVar(&repo, "repo", "", "Repository subpath to export (empty string selects root repo when specified)")
	fs.BoolVar(&allRepos, "all-repos", false, "Export all active repositories under --dest (root repo at --dest, named repos at --dest/<repo>)")
	fs.StringVar(&dataRemoteURL, "data-remote", "", "Remote store for .seg files (http://, https://, unix:///path/to.sock, file:///abs/path, or /abs/path)")
	fs.StringVar(&metaRemoteURL, "meta-remote", "", "Optional remote store for meta-{seq} snapshots (http://, https://, unix:///path/to.sock, file:///abs/path, or /abs/path)")
	fs.StringVar(&metaKeyFile, "meta-key-file", "", "Path to 32-byte key file for XChaCha20-Poly1305 snapshots")
	fs.StringVar(&dataDir, "data-dir", "", "Optional local segproxy state directory to accelerate export from meta/, staging/, and cache/")
	fs.BoolVar(&fromSegments, "from-segments", false, "Ignore meta-{seq} snapshots and extract directly from all remote .seg files")
	fs.BoolVar(&resume, "resume", false, "Resume or idempotently update an existing restic export directory, skipping SHA-256 verified files")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	repoSpecified := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "repo" {
			repoSpecified = true
		}
	})
	if allRepos && repoSpecified {
		fmt.Fprintln(os.Stderr, "--all-repos cannot be combined with --repo")
		return 2
	}
	if err := format.ValidateRepoName(repo); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --repo: %v\n", err)
		return 2
	}
	if destDir == "" {
		fmt.Fprintln(os.Stderr, "--dest is required")
		return 2
	}
	if fromSegments && dataDir != "" {
		fmt.Fprintln(os.Stderr, "--from-segments cannot be combined with --data-dir")
		return 2
	}
	if fromSegments && resume {
		fmt.Fprintln(os.Stderr, "--from-segments cannot be combined with --resume")
		return 2
	}
	if dataRemoteURL == "" && dataDir == "" {
		fmt.Fprintln(os.Stderr, "--data-remote is required")
		return 2
	}

	metaKey, err := store.ReadMetaKeyFile(metaKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	var dataRemote, metaRemote remote.RemoteStore
	if dataRemoteURL != "" {
		dataRemote, metaRemote, err = buildRemotes(dataRemoteURL, metaRemoteURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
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
		MetaRemote:    metaRemote,
		MetaKey:       metaKey,
		DataDir:       dataDir,
		FromSegments:  fromSegments,
		Resume:        resume,
		Logger:        slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "export failed: %v\n", err)
		return 1
	}
	enc, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(enc))
	return 0
}

func runUndelete(args []string) int {
	cfg := defaultCommonConfig()
	sinceRaw := "336h"
	typeRaw := ""
	repoRaw := ""

	fs := flag.NewFlagSet("undelete", flag.ContinueOnError)
	registerRemoteFlags(fs, &cfg)
	fs.StringVar(&sinceRaw, "since", sinceRaw, "Revive objects tombstoned since duration (e.g. 24h), RFC3339, or unix epoch")
	fs.StringVar(&typeRaw, "type", typeRaw, "Optional comma-separated object types (snapshots,index,data,keys,config)")
	fs.StringVar(&repoRaw, "repo", repoRaw, "Optional repository subpath filter (empty string selects root repo when specified)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	repoSpecified := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "repo" {
			repoSpecified = true
		}
	})
	if err := format.ValidateRepoName(repoRaw); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --repo: %v\n", err)
		return 2
	}
	var repoFilter *string
	if repoSpecified {
		repoFilter = &repoRaw
	}

	sinceUnix, err := parseSinceParam(sinceRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --since: %v\n", err)
		return 2
	}
	types, err := parseTypesParam(typeRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --type: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if client, ok := tryAdminClient(cfg.adminSock); ok {
		q := url.Values{}
		q.Set("since", strconv.FormatInt(sinceUnix, 10))
		if typeRaw != "" {
			q.Set("type", typeRaw)
		}
		if repoSpecified {
			q.Set("repo", repoRaw)
		}
		resp, err := postAdmin(ctx, client, "http://unix/undelete?"+q.Encode())
		if err != nil {
			fmt.Fprintf(os.Stderr, "admin undelete failed: %v\n", err)
			return 1
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			fmt.Fprintf(os.Stderr, "admin undelete HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
			return 1
		}
		var out struct {
			Revived int64 `json:"revived"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			fmt.Fprintf(os.Stderr, "decode admin undelete response: %v\n", err)
			return 1
		}
		fmt.Printf("revived %d object(s)\n", out.Revived)
		if out.Revived > 0 {
			fmt.Println("hint: if you pruned data/index packs, run 'restic repair index' to rebuild restic indexes")
		}
		return 0
	}

	lock, err := store.AcquireLock(cfg.dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(cfg.dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	revived, err := st.Undelete(ctx, repoFilter, sinceUnix, types)
	if err != nil {
		fmt.Fprintf(os.Stderr, "undelete failed: %v\n", err)
		return 1
	}
	if revived > 0 && cfg.dataRemoteURL != "" {
		metaKey, err := store.ReadMetaKeyFile(cfg.metaKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		dataRemote, metaRemote, err := buildRemotes(cfg.dataRemoteURL, cfg.metaRemoteURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		cm, err := proxy.NewCacheManager(st, 0, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		fl, err := proxy.NewFlusher(proxy.FlusherConfig{
			Store:      st,
			DataRemote: dataRemote,
			MetaRemote: metaRemote,
			Cache:      cm,
			Staging:    proxy.NewStagingBudget(0, 0),
			MetaKey:    metaKey,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		if err := fl.PublishMetaIfDirty(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "publish meta after undelete failed: %v\n", err)
			return 1
		}
	}
	fmt.Printf("revived %d object(s)\n", revived)
	if revived > 0 {
		fmt.Println("hint: if you pruned data/index packs, run 'restic repair index' to rebuild restic indexes")
	}
	return 0
}

func formatRepoLabel(repo string) string {
	if repo == "" {
		return `"" (root)`
	}
	return fmt.Sprintf("%q", repo)
}

func runDeleteRepo(args []string) int {
	cfg := defaultCommonConfig()
	repoRaw := ""

	fs := flag.NewFlagSet("delete-repo", flag.ContinueOnError)
	registerRemoteFlags(fs, &cfg)
	fs.StringVar(&repoRaw, "repo", repoRaw, `Repository subpath to delete (required; pass --repo "" to delete the root repository)`)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	repoSpecified := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "repo" {
			repoSpecified = true
		}
	})
	if !repoSpecified {
		fmt.Fprintln(os.Stderr, `--repo is required (pass --repo "" to delete the root repository)`)
		return 2
	}
	if err := format.ValidateRepoName(repoRaw); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --repo: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if client, ok := tryAdminClient(cfg.adminSock); ok {
		q := url.Values{}
		q.Set("repo", repoRaw)
		resp, err := postAdmin(ctx, client, "http://unix/delete-repo?"+q.Encode())
		if err != nil {
			fmt.Fprintf(os.Stderr, "admin delete-repo failed: %v\n", err)
			return 1
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			fmt.Fprintf(os.Stderr, "admin delete-repo HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
			return 1
		}
		var out struct {
			Repo         string `json:"repo"`
			Tombstoned   int64  `json:"tombstoned"`
			LocksRemoved int    `json:"locks_removed"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			fmt.Fprintf(os.Stderr, "decode admin delete-repo response: %v\n", err)
			return 1
		}
		fmt.Printf("deleted repository %s (tombstoned %d object(s), removed %d lock(s))\n", formatRepoLabel(out.Repo), out.Tombstoned, out.LocksRemoved)
		if out.Tombstoned > 0 {
			fmt.Printf("hint: objects remain recoverable via 'segproxy undelete --repo %q' until --tombstone-grace expires\n", out.Repo)
		}
		return 0
	}

	var (
		metaKey                []byte
		dataRemote, metaRemote remote.RemoteStore
	)
	if cfg.dataRemoteURL != "" {
		var err error
		metaKey, err = store.ReadMetaKeyFile(cfg.metaKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		dataRemote, metaRemote, err = buildRemotes(cfg.dataRemoteURL, cfg.metaRemoteURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
	}

	lock, err := store.AcquireLock(cfg.dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(cfg.dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	res, err := st.DeleteRepo(ctx, repoRaw, time.Now().Unix())
	if err != nil {
		fmt.Fprintf(os.Stderr, "delete-repo failed: %v\n", err)
		return 1
	}
	locksRemoved, err := st.RemoveRepoLocks(repoRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remove repo locks failed: %v\n", err)
		return 1
	}
	if dataRemote != nil {
		cm, err := proxy.NewCacheManager(st, 0, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		fl, err := proxy.NewFlusher(proxy.FlusherConfig{
			Store:      st,
			DataRemote: dataRemote,
			MetaRemote: metaRemote,
			Cache:      cm,
			Staging:    proxy.NewStagingBudget(0, 0),
			MetaKey:    metaKey,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		if err := fl.PublishMetaIfDirty(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "publish meta after delete-repo failed: %v\n", err)
			return 1
		}
	}
	fmt.Printf("deleted repository %s (tombstoned %d object(s), removed %d lock(s))\n", formatRepoLabel(repoRaw), res.Tombstoned, locksRemoved)
	if res.Tombstoned > 0 {
		fmt.Printf("hint: objects remain recoverable via 'segproxy undelete --repo %q' until --tombstone-grace expires\n", repoRaw)
	}
	return 0
}

func runVerify(args []string) int {
	cfg := defaultCommonConfig()
	sampleRaw := "0"

	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	registerRemoteFlags(fs, &cfg)
	fs.StringVar(&sampleRaw, "sample", sampleRaw, "Number (e.g. 20) or percentage (e.g. 5%) of REMOTE objects to verify via SHA-256")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	sampleCount, samplePct, err := parseSampleSpec(sampleRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --sample: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var report proxy.VerifyReport
	if client, ok := tryAdminClient(cfg.adminSock); ok {
		q := url.Values{}
		q.Set("sample", strconv.Itoa(sampleCount))
		q.Set("sample_percent", strconv.FormatFloat(samplePct, 'f', 4, 64))
		resp, err := postAdmin(ctx, client, "http://unix/verify?"+q.Encode())
		if err != nil {
			fmt.Fprintf(os.Stderr, "admin verify failed: %v\n", err)
			return 1
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			fmt.Fprintf(os.Stderr, "admin verify HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
			return 1
		}
		if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
			fmt.Fprintf(os.Stderr, "decode verify report: %v\n", err)
			return 1
		}
	} else {
		if cfg.dataRemoteURL == "" {
			fmt.Fprintln(os.Stderr, "--data-remote is required when daemon is not running")
			return 2
		}
		metaKey, err := store.ReadMetaKeyFile(cfg.metaKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		dataRemote, metaRemote, err := buildRemotes(cfg.dataRemoteURL, cfg.metaRemoteURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		lock, err := store.AcquireLock(cfg.dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		defer func() { _ = lock.Release() }()

		st, err := store.Open(cfg.dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		defer func() { _ = st.Close() }()

		report, err = proxy.Verify(ctx, proxy.VerifyConfig{
			Store:         st,
			DataRemote:    dataRemote,
			MetaRemote:    metaRemote,
			MetaKey:       metaKey,
			SampleCount:   sampleCount,
			SamplePercent: samplePct,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "verify failed: %v\n", err)
			return 1
		}
	}

	enc, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(enc))

	if len(report.MissingSegments) > 0 || len(report.SizeMismatches) > 0 || len(report.SamplesFailed) > 0 || report.MetaError != "" || (report.LatestMetaFile != "" && !report.MetaVerified) {
		return 1
	}
	return 0
}

func runAdminTrigger(args []string, endpoint string) int {
	adminSock := "/run/segproxy/admin.sock"
	fs := flag.NewFlagSet(strings.TrimPrefix(endpoint, "/"), flag.ContinueOnError)
	fs.StringVar(&adminSock, "admin-sock", adminSock, "Unix socket path for running segproxy daemon")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := unixHTTPClient(adminSock)
	resp, err := postAdmin(ctx, client, "http://unix"+endpoint)
	if err != nil {
		fmt.Fprintf(os.Stderr, "admin %s failed: %v\n", endpoint, err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "admin %s HTTP %d: %s\n", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		fmt.Println(trimmed)
	}
	return 0
}

func buildRemotes(dataURL, metaURL string) (remote.RemoteStore, remote.RemoteStore, error) {
	dataRem, err := remote.Open(dataURL)
	if err != nil {
		return nil, nil, fmt.Errorf("data-remote: %w", err)
	}
	if metaURL == "" || metaURL == dataURL {
		return dataRem, dataRem, nil
	}
	metaRem, err := remote.Open(metaURL)
	if err != nil {
		return nil, nil, fmt.Errorf("meta-remote: %w", err)
	}
	return dataRem, metaRem, nil
}

func postAdmin(ctx context.Context, client *http.Client, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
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

func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty byte size")
	}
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
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
				return 0, fmt.Errorf("invalid byte size %q", raw)
			}
			return int64(val * entry.mult), nil
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	return val, nil
}

func parseSinceParam(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d).Unix(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	if unixSec, err := strconv.ParseInt(s, 10, 64); err == nil {
		return unixSec, nil
	}
	return 0, fmt.Errorf("unrecognized --since %q (expected duration, RFC3339, or unix seconds)", raw)
}

func parseTypesParam(raw string) ([]format.ObjectType, error) {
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

func parseSampleSpec(raw string) (count int, pct float64, err error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, 0, nil
	}
	if before, ok := strings.CutSuffix(s, "%"); ok {
		p, perr := strconv.ParseFloat(strings.TrimSpace(before), 64)
		if perr != nil || math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 100 {
			return 0, 0, fmt.Errorf("invalid sample percentage %q", raw)
		}
		return 0, p, nil
	}
	n, nerr := strconv.Atoi(s)
	if nerr != nil || n < 0 {
		return 0, 0, fmt.Errorf("invalid sample count %q", raw)
	}
	return n, 0, nil
}
