package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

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
