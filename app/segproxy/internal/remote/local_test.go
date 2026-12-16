package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalStoreLifecycleAndRangeBounds(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "store-root")
	st, err := NewLocalStore(root)
	if err != nil {
		t.Fatalf("NewLocalStore failed: %v", err)
	}

	// Missing directory returns ErrNotFound.
	if _, err := st.List(ctx, "/segments"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("List missing dir err = %v, want ErrNotFound", err)
	}

	if err := st.EnsureDirs(ctx, "segments", "meta/nested"); err != nil {
		t.Fatalf("EnsureDirs failed: %v", err)
	}

	payload := []byte("0123456789ABCDEF")
	if err := st.Put(ctx, "/segments/01ABC.seg", int64(len(payload)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}); err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	// Zero-byte Put succeeds without calling getBody.
	if err := st.Put(ctx, "/segments/empty.seg", 0, nil); err != nil {
		t.Fatalf("zero-byte Put failed: %v", err)
	}

	// GetStream returns exact content and size.
	rc, sz, err := st.GetStream(ctx, "/segments/01ABC.seg")
	if err != nil {
		t.Fatalf("GetStream failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if sz != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("GetStream = (%d, %q), want (%d, %q)", sz, got, len(payload), payload)
	}

	// GetRange inclusive bounds.
	rrc, err := st.GetRange(ctx, "/segments/01ABC.seg", 4, 9)
	if err != nil {
		t.Fatalf("GetRange failed: %v", err)
	}
	rgot, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(rgot) != "456789" {
		t.Fatalf("GetRange = %q, want 456789", rgot)
	}

	// GetRange past EOF or on 0-byte file returns ErrRangeUnsatisfiable.
	if _, err := st.GetRange(ctx, "/segments/01ABC.seg", 0, int64(len(payload))); !errors.Is(err, ErrRangeUnsatisfiable) {
		t.Fatalf("GetRange end==size err = %v, want ErrRangeUnsatisfiable", err)
	}
	if _, err := st.GetRange(ctx, "/segments/empty.seg", 0, 0); !errors.Is(err, ErrRangeUnsatisfiable) {
		t.Fatalf("GetRange on 0-byte file err = %v, want ErrRangeUnsatisfiable", err)
	}
	if _, err := st.GetRange(ctx, "/segments/missing.seg", 0, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRange missing err = %v, want ErrNotFound", err)
	}

	// List skips subdirs and temp files, follows valid file symlinks, skips dir/broken symlinks.
	if err := os.WriteFile(filepath.Join(root, "segments", localTempFilePrefix+"leftover"), []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "segments", "subdir"), 0o750); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "linked.seg")
	if err := os.WriteFile(targetFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, filepath.Join(root, "segments", "sym.seg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "segments", "does-not-exist"), filepath.Join(root, "segments", "broken.seg")); err != nil {
		t.Fatal(err)
	}

	entries, err := st.List(ctx, "/segments")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	byName := make(map[string]RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	if len(byName) != 3 || byName["01ABC.seg"].Size != 16 || byName["empty.seg"].Size != 0 || byName["sym.seg"].Size != 5 {
		t.Fatalf("unexpected List entries: %+v", entries)
	}

	// Mid-stream cancellation on GetStream and GetRange aborts reads immediately.
	streamCtx, cancelStream := context.WithCancel(ctx)
	rcCancel, _, err := st.GetStream(streamCtx, "/segments/01ABC.seg")
	if err != nil {
		t.Fatalf("GetStream for cancel test failed: %v", err)
	}
	cancelStream()
	if _, rerr := io.ReadAll(rcCancel); !errors.Is(rerr, context.Canceled) {
		t.Fatalf("GetStream read after cancel err = %v, want context.Canceled", rerr)
	}
	_ = rcCancel.Close()

	rangeCtx, cancelRange := context.WithCancel(ctx)
	rrcCancel, err := st.GetRange(rangeCtx, "/segments/01ABC.seg", 0, 5)
	if err != nil {
		t.Fatalf("GetRange for cancel test failed: %v", err)
	}
	cancelRange()
	if _, rerr := io.ReadAll(rrcCancel); !errors.Is(rerr, context.Canceled) {
		t.Fatalf("GetRange read after cancel err = %v, want context.Canceled", rerr)
	}
	_ = rrcCancel.Close()

	// Delete existing and missing are both idempotent.
	if err := st.Delete(ctx, "/segments/01ABC.seg"); err != nil {
		t.Fatalf("Delete existing failed: %v", err)
	}
	if err := st.Delete(ctx, "/segments/01ABC.seg"); err != nil {
		t.Fatalf("Delete missing failed: %v", err)
	}
	if _, _, err := st.GetStream(ctx, "/segments/01ABC.seg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetStream after Delete err = %v, want ErrNotFound", err)
	}
}

func TestLocalStorePutValidationAtomicityAndPathSafety(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureDirs(ctx, "segments"); err != nil {
		t.Fatal(err)
	}

	// Short body fails and leaves no destination or temp files.
	if err := st.Put(ctx, "/segments/short.seg", 10, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("1234")), nil
	}); err == nil {
		t.Fatal("short Put succeeded, want error")
	}

	// Oversized body fails and leaves no destination or temp files.
	if err := st.Put(ctx, "/segments/long.seg", 4, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("12345678")), nil
	}); err == nil {
		t.Fatal("oversized Put succeeded, want error")
	}

	// Cancelled context fails without leaving temp files.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.Put(cancelCtx, "/segments/canceled.seg", 4, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("1234")), nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Put err = %v, want context.Canceled", err)
	}

	dirEntries, err := os.ReadDir(filepath.Join(root, "segments"))
	if err != nil || len(dirEntries) != 0 {
		t.Fatalf("expected empty segments dir after failed Puts, got %d entries (err=%v)", len(dirEntries), err)
	}

	// Path traversal and root-target operations must be rejected.
	for _, bad := range []string{"../escape", "/segments/../../escape", "/", "", "/segments/bad\x00name"} {
		if err := st.Put(ctx, bad, 0, nil); err == nil {
			t.Fatalf("Put(%q) succeeded, want error", bad)
		}
		if _, _, err := st.GetStream(ctx, bad); err == nil {
			t.Fatalf("GetStream(%q) succeeded, want error", bad)
		}
		if _, err := st.GetRange(ctx, bad, 0, 0); err == nil {
			t.Fatalf("GetRange(%q) succeeded, want error", bad)
		}
		if err := st.Delete(ctx, bad); err == nil {
			t.Fatalf("Delete(%q) succeeded, want error", bad)
		}
	}

	// NewLocalStore rejects regular files and relative paths.
	regFile := filepath.Join(root, "regular-file")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalStore(regFile); err == nil {
		t.Fatal("NewLocalStore on regular file succeeded, want error")
	}
	if _, err := NewLocalStore("relative/path"); err == nil {
		t.Fatal("NewLocalStore on relative path succeeded, want error")
	}
}

func TestOpenDispatchesWebDAVAndLocalStores(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "space dir")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, ok := mustOpen(t, "http://127.0.0.1:8081").(*WebDAVClient); !ok {
		t.Fatal("http:// did not open *WebDAVClient")
	}
	if _, ok := mustOpen(t, "https://example.invalid/webdav").(*WebDAVClient); !ok {
		t.Fatal("https:// did not open *WebDAVClient")
	}
	if _, ok := mustOpen(t, "unix:///run/segproxy/webdav.sock").(*WebDAVClient); !ok {
		t.Fatal("unix:/// did not open *WebDAVClient")
	}

	ls1, ok := mustOpen(t, dir).(*LocalStore)
	if !ok || ls1.rootDir != dir {
		t.Fatalf("bare path opened %T %+v, want *LocalStore(%q)", ls1, ls1, dir)
	}
	ls2, ok := mustOpen(t, "file://"+strings.ReplaceAll(dir, " ", "%20")).(*LocalStore)
	if !ok || ls2.rootDir != dir {
		t.Fatalf("file:// URL opened %T %+v, want *LocalStore(%q)", ls2, ls2, dir)
	}
	trailingSpaceDir := filepath.Join(t.TempDir(), "trailing ")
	ls3, ok := mustOpen(t, "file://"+strings.ReplaceAll(trailingSpaceDir, " ", "%20")).(*LocalStore)
	if !ok || ls3.rootDir != trailingSpaceDir {
		t.Fatalf("file:// URL with encoded trailing space opened %q, want %q", ls3.rootDir, trailingSpaceDir)
	}

	for _, bad := range []string{
		"",
		"relative/dir",
		"file://",
		"file://host/abs/path",
		"file://user@/abs/path",
		"file://relative/path",
		"file:///tmp/x?",
		"file:///tmp/x?foo=bar",
		"file:///tmp/x#frag",
		"s3://bucket/prefix",
	} {
		if _, err := Open(bad); err == nil {
			t.Fatalf("Open(%q) succeeded, want error", bad)
		}
	}
}

func mustOpen(t *testing.T, rawURL string) RemoteStore {
	t.Helper()
	rs, err := Open(rawURL)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", rawURL, err)
	}
	return rs
}
