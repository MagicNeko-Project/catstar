package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/proxy"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

func TestPostAdminRespectsContextCancellation(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	serverEntered := make(chan struct{})
	serverSawCancel := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(serverEntered)
			<-r.Context().Done()
			close(serverSawCancel)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-serverEntered
		cancel()
	}()

	client := unixHTTPClient(sockPath)
	_, err = postAdmin(ctx, client, "/verify")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("postAdmin after cancel got err=%v, want context.Canceled", err)
	}
	select {
	case <-serverSawCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("server handler did not observe request context cancellation")
	}
}

// runCLI runs one command line through the same entry point as the binary and
// captures both output streams.
func runCLI(args ...string) (exitCode int, stdout, stderr string) {
	var stdoutBuffer, stderrBuffer bytes.Buffer
	exitCode = run(args, &stdoutBuffer, &stderrBuffer)
	return exitCode, stdoutBuffer.String(), stderrBuffer.String()
}

func TestHelpIsPrintedToStdoutAndSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantStdout []string
	}{
		{"help command lists commands", []string{"help"}, []string{"Usage: segproxy <command> [flags]", "serve", "bootstrap"}},
		{"--help lists commands", []string{"--help"}, []string{"Usage: segproxy <command> [flags]"}},
		{"command --help shows its flags", []string{"serve", "--help"}, []string{"Usage: segproxy serve [flags]", "Storage:", "--data-remote url", "--tombstone-grace duration", "(default 336h)", "(default 256MiB)"}},
		{"-h is accepted", []string{"export", "-h"}, []string{"Usage: segproxy export [flags]", "--dest dir"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exitCode, stdout, stderr := runCLI(tc.args...)
			if exitCode != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr: %q)", exitCode, stderr)
			}
			if stderr != "" {
				t.Fatalf("stderr = %q, want empty", stderr)
			}
			for _, want := range tc.wantStdout {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout does not contain %q:\n%s", want, stdout)
				}
			}
		})
	}
}

func TestHelpCommandPrintsTheSameTextAsTheCommandsOwnHelpFlag(t *testing.T) {
	_, viaHelpCommand, _ := runCLI("help", "flush")
	exitCode, viaHelpFlag, _ := runCLI("flush", "--help")
	if exitCode != 0 || viaHelpFlag == "" || viaHelpCommand != viaHelpFlag {
		t.Fatalf("help flush printed %q, flush --help printed %q (exit %d); want identical non-empty text", viaHelpCommand, viaHelpFlag, exitCode)
	}
}

func TestCommandsRejectFlagsTheyDoNotUse(t *testing.T) {
	for _, tc := range []struct {
		command    string
		unusedFlag string
	}{
		{"undelete", "--disk-cap"},
		{"delete-repo", "--staging-cap"},
		{"verify", "--disk-cap"},
		{"bootstrap", "--admin-sock"},
		{"flush", "--data-dir"},
		{"compact", "--data-remote"},
	} {
		exitCode, _, stderr := runCLI(tc.command, tc.unusedFlag, "value")
		if exitCode != 2 || !strings.Contains(stderr, "error: unknown flag: "+tc.unusedFlag) {
			t.Errorf("%s %s = exit %d, stderr %q; want exit 2 and an unknown-flag error", tc.command, tc.unusedFlag, exitCode, stderr)
		}
	}
}

func TestUsageMistakesExitTwoWithOneErrorLineAndAHint(t *testing.T) {
	const dataRemoteURL = "http://127.0.0.1:8081"
	for _, tc := range []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{
			"unknown command",
			[]string{"frobnicate"},
			"error: unknown command \"frobnicate\"\nhint: run 'segproxy help' for usage\n",
		},
		{
			"unknown help topic",
			[]string{"help", "frobnicate"},
			"error: unknown command \"frobnicate\"\nhint: run 'segproxy help' for usage\n",
		},
		{
			"unknown flag",
			[]string{"serve", "--bogus"},
			"error: unknown flag: --bogus\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"unexpected positional argument",
			[]string{"flush", "now"},
			"error: unexpected argument \"now\"\nhint: run 'segproxy flush --help' for usage\n",
		},
		{
			"missing required flag",
			[]string{"serve"},
			"error: --data-remote is required\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"malformed size",
			[]string{"serve", "--data-remote", dataRemoteURL, "--segment-size", "abc"},
			"error: invalid argument \"abc\" for \"--segment-size\" flag: expected a positive size such as 512MiB or 1.5GiB\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"non-positive duration",
			[]string{"serve", "--data-remote", dataRemoteURL, "--tombstone-grace", "0s"},
			"error: invalid argument \"0s\" for \"--tombstone-grace\" flag: must be positive\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"value rejected after parsing uses the same shape",
			[]string{"serve", "--data-remote", dataRemoteURL, "--compact-threshold", "35"},
			"error: invalid argument \"35\" for \"--compact-threshold\" flag: must be greater than 0 and less than 1\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"unknown read mode",
			[]string{"serve", "--data-remote", dataRemoteURL, "--compact-read-mode", "bogus"},
			"error: invalid argument \"bogus\" for \"--compact-read-mode\" flag: expected range or stream\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"segment size limits in the wrong order",
			[]string{"serve", "--data-remote", dataRemoteURL, "--segment-size", "1GiB"},
			"error: --segment-max-size (512MiB) must be at least --segment-size (1GiB)\nhint: run 'segproxy serve --help' for usage\n",
		},
		{
			"malformed sample",
			[]string{"verify", "--sample", "lots"},
			"error: invalid argument \"lots\" for \"--sample\" flag: expected a count such as 20 or a percentage such as 5%\nhint: run 'segproxy verify --help' for usage\n",
		},
		{
			"malformed since",
			[]string{"undelete", "--since", "yesterday"},
			"error: invalid argument \"yesterday\" for \"--since\" flag: expected a duration such as 24h, an RFC 3339 time, or Unix seconds\nhint: run 'segproxy undelete --help' for usage\n",
		},
		{
			"export without any source",
			[]string{"export", "--dest", "/nonexistent/export"},
			"error: --data-remote or --data-dir is required\nhint: run 'segproxy export --help' for usage\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exitCode, stdout, stderr := runCLI(tc.args...)
			if exitCode != 2 {
				t.Errorf("exit code = %d, want 2", exitCode)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want empty", stdout)
			}
			if stderr != tc.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr, tc.wantStderr)
			}
		})
	}
}

func TestNoArgumentsPrintsCommandListToStderrAndExitsTwo(t *testing.T) {
	exitCode, stdout, stderr := runCLI()
	if exitCode != 2 || stdout != "" || !strings.Contains(stderr, "Usage: segproxy <command> [flags]") {
		t.Fatalf("run() = (%d, stdout %q, stderr %q), want exit 2 with the command list on stderr", exitCode, stdout, stderr)
	}
}

func TestServeLogsAFatalStartupErrorExactlyOnce(t *testing.T) {
	exitCode, stdout, stderr := runCLI("serve",
		"--data-remote", t.TempDir(),
		"--data-dir", t.TempDir(),
		"--catalog-backup-key-file", filepath.Join(t.TempDir(), "nonexistent.key"),
	)
	if exitCode != 1 || stdout != "" {
		t.Fatalf("serve = exit %d, stdout %q; want exit 1 and empty stdout", exitCode, stdout)
	}
	if strings.Count(stderr, "msg=\"daemon stopped\"") != 1 || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("stderr = %q, want exactly one log record with msg=\"daemon stopped\"", stderr)
	}
	if strings.HasPrefix(stderr, "error:") || !strings.Contains(stderr, "level=ERROR") {
		t.Fatalf("stderr = %q, want a structured ERROR record rather than a command-line error", stderr)
	}
}

func TestRunServeRejectsInvalidFlags(t *testing.T) {
	cases := [][]string{
		{"--data-remote", "http://127.0.0.1:8081", "--compact-threshold", "35"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-threshold", "1.0"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-threshold", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--tombstone-grace", "0s"},
		{"--data-remote", "http://127.0.0.1:8081", "--tombstone-grace", "-1h"},
		{"--data-remote", "http://127.0.0.1:8081", "--flush-max-age", "0s"},
		{"--data-remote", "http://127.0.0.1:8081", "--flush-concurrency", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--flush-concurrency", "-1"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-interval", "0s"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-min-segment-age", "0s"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-drain-delay", "0s"},
		{"--data-remote", "http://127.0.0.1:8081", "--compact-read-mode", "bogus"},
		{"--data-remote", "http://127.0.0.1:8081", "--segment-size", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--disk-cap", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--staging-cap", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--segment-size", "16MiB", "--segment-max-size", "8MiB"},
		{"--data-remote", "http://127.0.0.1:8081", "--cache-max-pack-size", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--cache-max-pack-size", "not-a-size"},
		{"--data-remote", "http://127.0.0.1:8081", "--private-repos"},
		{"--data-remote", "http://127.0.0.1:8081", "--tls-cert", "/tmp/cert.pem"},
		{"--data-remote", "http://127.0.0.1:8081", "--tls-key", "/tmp/key.pem"},
	}
	for _, args := range cases {
		code, _, stderr := runCLI(append([]string{"serve"}, args...)...)
		if code != 2 || strings.Contains(stderr, "unknown flag") {
			t.Fatalf("serve %v = exit %d, stderr %q; want exit code 2 for the rejected value", args, code, stderr)
		}
	}
	for _, args := range [][]string{
		{"--data-remote", "http://127.0.0.1:8081", "--disk-cap", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--staging-cap", "0"},
	} {
		if code, _, _ := runCLI(append([]string{"bootstrap"}, args...)...); code != 2 {
			t.Fatalf("bootstrap %v = %d, want exit code 2", args, code)
		}
	}
	if code, _, _ := runCLI("export", "--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--from-segments", "--resume"); code != 2 {
		t.Fatalf("export --from-segments --resume = %d, want exit code 2", code)
	}
	for _, args := range [][]string{
		{"--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--all-repos", "--repo", "alice"},
		{"--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--all-repos", "--repo", ""},
	} {
		if code, _, _ := runCLI(append([]string{"export"}, args...)...); code != 2 {
			t.Fatalf("export %v = %d, want exit code 2", args, code)
		}
	}
}

type stubRemoteStore struct {
	failAll bool
}

func (s *stubRemoteStore) EnsureDirs(context.Context, ...string) error {
	if s.failAll {
		return errors.New("remote unreachable")
	}
	return nil
}
func (s *stubRemoteStore) Put(context.Context, string, int64, func() (io.ReadCloser, error)) error {
	return nil
}
func (s *stubRemoteStore) GetStream(context.Context, string) (io.ReadCloser, int64, error) {
	return nil, 0, remote.ErrNotFound
}
func (s *stubRemoteStore) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	if s.failAll {
		return nil, errors.New("remote unreachable")
	}
	return nil, remote.ErrNotFound
}
func (s *stubRemoteStore) Delete(context.Context, string) error { return nil }
func (s *stubRemoteStore) List(context.Context, string) ([]remote.RemoteEntry, error) {
	if s.failAll {
		return nil, errors.New("remote unreachable")
	}
	return nil, nil
}

func TestInitServeRemotesFreshVsInitializedDegradedStartup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sb := proxy.NewStagingBudget(64<<20, 0)
	cm, err := proxy.NewCacheManager(st, 64<<20, sb)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)

	upMeta := &stubRemoteStore{failAll: false}
	downData := &stubRemoteStore{failAll: true}
	upData := &stubRemoteStore{failAll: false}

	// 1. Fresh deployment with data-remote down must fail fast.
	if _, err := initServeRemotes(ctx, st, downData, upMeta, cm, sb, logger); err == nil {
		t.Fatal("expected fresh deployment to fail when data-remote is down")
	}

	// 2. First healthy startup verifies data-remote and marks data_remote_verified = 1.
	res, err := initServeRemotes(ctx, st, upData, upMeta, cm, sb, logger)
	if err != nil || !res.segmentsDirReady || res.initialDataErr != nil {
		t.Fatalf("healthy initServeRemotes = (%+v, %v), want ready & nil err", res, err)
	}

	// 3. Subsequent restart on initialized deployment with data-remote down degrades cleanly.
	res, err = initServeRemotes(ctx, st, downData, upMeta, cm, sb, logger)
	if err != nil {
		t.Fatalf("initialized initServeRemotes during data outage failed: %v", err)
	}
	if res.segmentsDirReady || res.initialDataErr == nil {
		t.Fatalf("degraded initServeRemotes = %+v, want segmentsDirReady=false and initialDataErr!=nil", res)
	}

	// 4. Control plane (meta-remote) down must always fail closed even on initialized deployment.
	downMeta := &stubRemoteStore{failAll: true}
	if _, err := initServeRemotes(ctx, st, upData, downMeta, cm, sb, logger); err == nil {
		t.Fatal("expected initServeRemotes to fail closed when meta-remote is down")
	}

	// 5. Expired probe deadline during HydrateMissingPinnedMetaBestEffort must degrade rather than fail startup.
	expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	if _, _, herr := proxy.HydrateMissingPinnedMetaBestEffort(expiredCtx, st, downData, logger); herr != nil {
		t.Fatalf("HydrateMissingPinnedMetaBestEffort with expired deadline returned fatal err: %v", herr)
	}
}

func TestAdminVerifyRejectsInvalidSampleQueryParams(t *testing.T) {
	mux := buildAdminMux(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	for _, query := range []string{"sample=abc", "sample=-1", "sample_percent=abc", "sample_percent=-5", "sample_percent=101", "sample_percent=NaN", "sample_percent=Inf"} {
		req := httptest.NewRequest(http.MethodPost, "/verify?"+query, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /verify?%s status = %d, want 400", query, rec.Code)
		}
	}
}

func TestRunDeleteRepoFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--repo", "../escape"},
		{"--repo", "a/b/c"},
		{"--repo", "config"},
	} {
		code, _, stderr := runCLI(append([]string{"delete-repo"}, args...)...)
		if code != 2 || strings.Contains(stderr, "unknown flag") {
			t.Fatalf("delete-repo %v = exit %d, stderr %q; want exit code 2 for the rejected value", args, code, stderr)
		}
	}
}

func TestDeleteRepoOnlineAndOfflineRoundtrip(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	remoteDir := t.TempDir()

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	rem, err := remote.Open(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := rem.EnsureDirs(ctx, "segments", "meta"); err != nil {
		t.Fatal(err)
	}

	sb := proxy.NewStagingBudget(16<<20, 0)
	cm, err := proxy.NewCacheManager(st, 16<<20, sb)
	if err != nil {
		t.Fatal(err)
	}
	pins := proxy.NewReaderPins()
	fl, err := proxy.NewFlusher(proxy.FlusherConfig{
		Store:            st,
		DataRemote:       rem,
		MetaRemote:       rem,
		Cache:            cm,
		Staging:          sb,
		SegmentsDirReady: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	comp, err := proxy.NewCompactor(proxy.CompactorConfig{
		Store:      st,
		DataRemote: rem,
		Flusher:    fl,
		Pins:       pins,
		Staging:    sb,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed two repos ("alice/laptop" and "bob"), flush them, and create locks in both.
	seedRepo := func(repo string, payload []byte) {
		t.Helper()
		if err := st.EnsureRepo(ctx, repo, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(payload)
		stagingName := "cfg-" + hex.EncodeToString(sum[:8])
		if err := os.WriteFile(st.StagingPath(stagingName), payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertStagedObject(ctx, repo, format.TypeConfig, "config", int64(len(payload)), sum, stagingName, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(st.LocksDir(repo), 0o750); err != nil {
			t.Fatal(err)
		}
		lockName := hex.EncodeToString(sum[:])
		if err := os.WriteFile(filepath.Join(st.LocksDir(repo), lockName), []byte("lock"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seedRepo("alice/laptop", []byte(`{"id":"alice-laptop"}`))
	seedRepo("bob", []byte(`{"id":"bob"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	seqBefore, err := st.MetaSeq(ctx)
	if err != nil || seqBefore == 0 {
		t.Fatalf("MetaSeq before delete-repo = (%d, %v), want >0", seqBefore, err)
	}

	mux := buildAdminMux(st, rem, rem, nil, cm, sb, pins, fl, comp)

	// Direct HTTP validation on POST /delete-repo.
	for _, tc := range []struct {
		target string
		want   int
	}{
		{"/delete-repo", http.StatusBadRequest},
		{"/delete-repo?repo=../bad", http.StatusBadRequest},
		{"/delete-repo?repo=unknown", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, nil))
		if rec.Code != tc.want {
			t.Fatalf("POST %s status = %d, want %d", tc.target, rec.Code, tc.want)
		}
	}

	// Serve admin mux over unix socket to exercise the delete-repo and undelete daemon path.
	sockPath := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	if code, _, stderr := runCLI("delete-repo", "--admin-sock", sockPath, "--repo", "alice/laptop"); code != 0 {
		t.Fatalf("online delete-repo alice/laptop = %d, want 0 (stderr: %s)", code, stderr)
	}
	if exists, _ := st.RepoExists(ctx, "alice/laptop"); exists {
		t.Fatal("alice/laptop must not exist after online delete-repo")
	}
	if _, err := os.Stat(st.LocksDir("alice/laptop")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("alice/laptop locks dir should be removed, stat err=%v", err)
	}
	seqAfterOnline, _ := st.MetaSeq(ctx)
	if seqAfterOnline <= seqBefore {
		t.Fatalf("expected meta_seq to advance after online delete-repo: before=%d after=%d", seqBefore, seqAfterOnline)
	}

	// Verify online undelete restores alice/laptop cleanly.
	if code, _, stderr := runCLI("undelete", "--admin-sock", sockPath, "--repo", "alice/laptop", "--since", "1h"); code != 0 {
		t.Fatalf("online undelete alice/laptop = %d, want 0 (stderr: %s)", code, stderr)
	}
	if exists, _ := st.RepoExists(ctx, "alice/laptop"); !exists {
		t.Fatal("alice/laptop must exist again after online undelete")
	}

	// Also verify JSON payload returned by POST /delete-repo directly.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/delete-repo?repo=alice/laptop", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /delete-repo?repo=alice/laptop status = %d, want 200", rec.Code)
	}
	var payload struct {
		Repo         string `json:"repo"`
		Tombstoned   int64  `json:"tombstoned"`
		LocksRemoved int    `json:"locks_removed"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Repo != "alice/laptop" || payload.Tombstoned != 1 || payload.LocksRemoved != 0 {
		t.Fatalf("unexpected delete-repo JSON payload: %+v", payload)
	}

	_ = srv.Close()
	_ = st.Close()

	// Offline path: invalid --catalog-backup-key-file must fail before mutating store or removing locks,
	// as a failed operation: one error line, no usage hint, exit 1.
	code, _, stderr := runCLI("delete-repo",
		"--admin-sock", filepath.Join(t.TempDir(), "missing.sock"),
		"--data-dir", dataDir,
		"--data-remote", remoteDir,
		"--catalog-backup-key-file", filepath.Join(t.TempDir(), "nonexistent.key"),
		"--repo", "bob",
	)
	if code != 1 || !strings.HasPrefix(stderr, "error: invalid argument ") || strings.Contains(stderr, "hint:") || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("offline delete-repo with missing catalog backup key file = exit %d, stderr %q; want exit 1 and a single error line", code, stderr)
	}

	// Offline path: delete "bob" with daemon stopped and verify meta-{seq} advances on remoteDir.
	if code, _, stderr := runCLI("delete-repo",
		"--admin-sock", filepath.Join(t.TempDir(), "missing.sock"),
		"--data-dir", dataDir,
		"--data-remote", remoteDir,
		"--repo", "bob",
	); code != 0 {
		t.Fatalf("offline delete-repo bob = %d, want 0 (stderr: %s)", code, stderr)
	}

	st2, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	if exists, _ := st2.RepoExists(ctx, "bob"); exists {
		t.Fatal("bob must not exist after offline delete-repo")
	}
	if _, err := os.Stat(st2.LocksDir("bob")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bob locks dir should be removed, stat err=%v", err)
	}
	seqAfterOffline, _ := st2.MetaSeq(ctx)
	if seqAfterOffline <= seqAfterOnline {
		t.Fatalf("expected meta_seq to advance after offline delete-repo: before=%d after=%d", seqAfterOnline, seqAfterOffline)
	}
}
