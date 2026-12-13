package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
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
		{"--data-remote", "http://127.0.0.1:8081", "--segment-size", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--segment-size", "16MiB", "--segment-max-size", "8MiB"},
		{"--data-remote", "http://127.0.0.1:8081", "--cache-max-pack-size", "0"},
		{"--data-remote", "http://127.0.0.1:8081", "--cache-max-pack-size", "not-a-size"},
		{"--data-remote", "http://127.0.0.1:8081", "--private-repos"},
	}
	for _, args := range cases {
		if code := runServe(args); code != 2 {
			t.Fatalf("runServe(%v) = %d, want exit code 2", args, code)
		}
	}
}
