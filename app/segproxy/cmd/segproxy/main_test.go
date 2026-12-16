package main

import (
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
	resp, err := postAdmin(ctx, client, "http://unix/verify")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("postAdmin after cancel got err=%v, want context.Canceled", err)
	}
	select {
	case <-serverSawCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("server handler did not observe request context cancellation")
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
		if code := runServe(args); code != 2 {
			t.Fatalf("runServe(%v) = %d, want exit code 2", args, code)
		}
	}
	for _, args := range [][]string{
		{"--data-remote", "http://127.0.0.1:8081", "--disk-cap", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--staging-cap", "0"},
	} {
		if code := runBootstrap(args, false); code != 2 {
			t.Fatalf("runBootstrap(%v) = %d, want exit code 2", args, code)
		}
	}
	if code := runExport([]string{"--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--from-segments", "--resume"}); code != 2 {
		t.Fatalf("runExport(--from-segments --resume) = %d, want exit code 2", code)
	}
	for _, args := range [][]string{
		{"--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--all-repos", "--repo", "alice"},
		{"--dest", t.TempDir(), "--data-remote", "http://127.0.0.1:8081", "--all-repos", "--repo", ""},
	} {
		if code := runExport(args); code != 2 {
			t.Fatalf("runExport(%v) = %d, want exit code 2", args, code)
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
		if code := runDeleteRepo(args); code != 2 {
			t.Fatalf("runDeleteRepo(%v) = %d, want exit code 2", args, code)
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

	// Serve admin mux over unix socket to exercise runDeleteRepo + runUndelete online path.
	sockPath := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	if code := runDeleteRepo([]string{"--admin-sock", sockPath, "--repo", "alice/laptop"}); code != 0 {
		t.Fatalf("online runDeleteRepo(alice/laptop) = %d, want 0", code)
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
	if code := runUndelete([]string{"--admin-sock", sockPath, "--repo", "alice/laptop", "--since", "1h"}); code != 0 {
		t.Fatalf("online runUndelete(alice/laptop) = %d, want 0", code)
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

	// Offline path: invalid --meta-key-file must fail before mutating store or removing locks.
	if code := runDeleteRepo([]string{
		"--admin-sock", filepath.Join(t.TempDir(), "missing.sock"),
		"--data-dir", dataDir,
		"--data-remote", remoteDir,
		"--meta-key-file", filepath.Join(t.TempDir(), "nonexistent.key"),
		"--repo", "bob",
	}); code != 1 {
		t.Fatalf("offline runDeleteRepo with missing meta-key-file = %d, want 1", code)
	}

	// Offline path: delete "bob" with daemon stopped and verify meta-{seq} advances on remoteDir.
	if code := runDeleteRepo([]string{
		"--admin-sock", filepath.Join(t.TempDir(), "missing.sock"),
		"--data-dir", dataDir,
		"--data-remote", remoteDir,
		"--repo", "bob",
	}); code != 0 {
		t.Fatalf("offline runDeleteRepo(bob) = %d, want 0", code)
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
