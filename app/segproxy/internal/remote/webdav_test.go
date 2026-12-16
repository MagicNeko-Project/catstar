package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebDAVClientLifecycle(t *testing.T) {
	var putCalls atomic.Int32
	stored := map[string][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			if r.URL.Path == "/segments/" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			if len(r.TransferEncoding) != 0 || r.ContentLength < 0 {
				t.Errorf("unexpected chunked or missing Content-Length: TE=%v CL=%d", r.TransferEncoding, r.ContentLength)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			n := putCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			stored[r.URL.Path] = body
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			data, ok := stored[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.ServeContent(w, r, "", time.Unix(1700000000, 0), bytes.NewReader(data))
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/segments/</D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/segments/test%2520file.seg</D:href>
    <D:propstat>
      <D:prop>
        <D:getcontentlength>16</D:getcontentlength>
        <D:getlastmodified>Tue, 14 Nov 2023 22:13:20 GMT</D:getlastmodified>
        <D:resourcetype/>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		case http.MethodDelete:
			if _, ok := stored[r.URL.Path]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(stored, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client, err := NewWebDAVClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewWebDAVClient failed: %v", err)
	}

	ctx := context.Background()
	if err := client.EnsureDirs(ctx, "segments", "meta/sub"); err != nil {
		t.Fatalf("EnsureDirs failed: %v", err)
	}

	payload := []byte("0123456789ABCDEF")
	err = client.Put(ctx, "/segments/test%20file.seg", int64(len(payload)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	})
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}
	if putCalls.Load() != 2 {
		t.Fatalf("putCalls = %d, want 2 (1 retry after 503)", putCalls.Load())
	}

	rc, size, err := client.GetStream(ctx, "/segments/test%20file.seg")
	if err != nil {
		t.Fatalf("GetStream failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if size != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("GetStream = (%d, %q), want (%d, %q)", size, got, len(payload), payload)
	}

	rrc, err := client.GetRange(ctx, "/segments/test%20file.seg", 4, 9)
	if err != nil {
		t.Fatalf("GetRange failed: %v", err)
	}
	rgot, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(rgot) != "456789" {
		t.Fatalf("GetRange = %q, want 456789", rgot)
	}

	entries, err := client.List(ctx, "/segments")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "test%20file.seg" || entries[0].Size != 16 {
		t.Fatalf("List = %+v, unexpected", entries)
	}

	if err := client.Delete(ctx, "/segments/test%20file.seg"); err != nil {
		t.Fatalf("Delete existing failed: %v", err)
	}
	if err := client.Delete(ctx, "/segments/missing.seg"); err != nil {
		t.Fatalf("Delete missing failed: %v", err)
	}
	if _, _, err := client.GetStream(ctx, "/segments/missing.seg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing GetStream err = %v, want ErrNotFound", err)
	}
}

func TestWebDAVClientEdgeCases(t *testing.T) {
	var putAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/empty":
			if r.ContentLength != 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/forbidden":
			putAttempts.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/full200":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, strings.Repeat("A", 32))
		case r.Method == "PROPFIND" && r.URL.Path == "/missing/":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewWebDAVClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := client.Put(ctx, "/empty", 0, nil); err != nil {
		t.Fatalf("zero-byte Put failed: %v", err)
	}
	if err := client.Put(ctx, "/forbidden", 1, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("x")), nil
	}); err == nil || putAttempts.Load() != 1 {
		t.Fatalf("403 Put err=%v attempts=%d, want 1 non-retried attempt", err, putAttempts.Load())
	}

	if _, err := client.GetRange(ctx, "/full200", 5, 10); err == nil || !strings.Contains(fmt.Sprint(err), "200") {
		t.Fatalf("expected error on 200 with start>0, got %v", err)
	}

	rrc, err := client.GetRange(ctx, "/full200", 0, 7)
	if err != nil {
		t.Fatalf("200 with start=0 GetRange failed: %v", err)
	}
	b, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(b) != "AAAAAAAA" {
		t.Fatalf("200 start=0 Range = %q, want 8 A's", b)
	}

	if _, err := client.List(ctx, "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PROPFIND missing err = %v, want ErrNotFound", err)
	}
}

type countingReadCloser struct {
	remaining int64
	readBytes int64
	closed    bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), c.remaining)
	c.remaining -= n
	c.readBytes += n
	return int(n), nil
}

func (c *countingReadCloser) Close() error {
	c.closed = true
	return nil
}

func TestWebDAVClientPropfindParsingAndDrainCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>
      /meta/
    </D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>
      /meta/meta-000000000001.db.zst
    </D:href>
    <D:propstat>
      <D:prop>
        <D:getcontentlength>42</D:getcontentlength>
        <D:resourcetype/>
      </D:prop>
      <D:status>HTTP/1.1 200</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/meta/meta-000000000002.db.zst</D:href>
    <D:propstat>
      <D:prop><D:resourcetype/></D:prop>
      <D:status>HTTP/1.1 200</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/meta/meta-000000000003.db.zst</D:href>
    <D:propstat>
      <D:prop>
        <D:getcontentlength>0</D:getcontentlength>
        <D:resourcetype/>
      </D:prop>
      <D:status>HTTP/1.1 200</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/meta/ignored.db.zst</D:href>
    <D:propstat>
      <D:prop><D:resourcetype/></D:prop>
      <D:status>HTTP/1.1 404</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		case r.Method == http.MethodGet && r.URL.Path == "/huge200":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("Z"), 128*1024))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewWebDAVClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	entries, err := client.List(ctx, "/meta")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(entries) != 3 ||
		entries[0].Name != "meta-000000000001.db.zst" || entries[0].Size != 42 ||
		entries[1].Name != "meta-000000000002.db.zst" || entries[1].Size != -1 ||
		entries[2].Name != "meta-000000000003.db.zst" || entries[2].Size != 0 {
		t.Fatalf("List = %+v, want [42, -1, 0]", entries)
	}

	if _, err := client.GetRange(ctx, "/huge200", 10, 20); err == nil {
		t.Fatal("expected error for 200 OK on start>0 range request")
	}

	body := &countingReadCloser{remaining: 4 * 1024 * 1024}
	drainAndClose(body)
	if !body.closed || body.readBytes != maxDrainBytes {
		t.Fatalf("drainAndClose read=%d closed=%v, want read=%d closed=true", body.readBytes, body.closed, maxDrainBytes)
	}
}

func TestWebDAVClientRetriesIdempotentOperations(t *testing.T) {
	var mkcolCalls, getCalls, rangeCalls, listCalls, delCalls, forbiddenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			if mkcolCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			if r.URL.Path == "/forbidden" {
				forbiddenCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Header.Get("Range") != "" {
				if rangeCalls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader("0123456789"))
				return
			}
			if getCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "hello")
		case "PROPFIND":
			if listCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`)
		case http.MethodDelete:
			if delCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client, err := NewWebDAVClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := client.EnsureDirs(ctx, "/segments"); err != nil || mkcolCalls.Load() != 2 {
		t.Fatalf("EnsureDirs err=%v calls=%d, want nil & 2", err, mkcolCalls.Load())
	}
	rc, _, err := client.GetStream(ctx, "/obj")
	if err != nil || getCalls.Load() != 2 {
		t.Fatalf("GetStream err=%v calls=%d, want nil & 2", err, getCalls.Load())
	}
	_ = rc.Close()

	rrc, err := client.GetRange(ctx, "/obj", 2, 5)
	if err != nil || rangeCalls.Load() != 2 {
		t.Fatalf("GetRange err=%v calls=%d, want nil & 2", err, rangeCalls.Load())
	}
	got, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(got) != "2345" {
		t.Fatalf("GetRange body = %q, want 2345", got)
	}

	if _, err := client.List(ctx, "/segments"); err != nil || listCalls.Load() != 2 {
		t.Fatalf("List err=%v calls=%d, want nil & 2", err, listCalls.Load())
	}
	if err := client.Delete(ctx, "/obj"); err != nil || delCalls.Load() != 2 {
		t.Fatalf("Delete err=%v calls=%d, want nil & 2", err, delCalls.Load())
	}
	if _, _, err := client.GetStream(ctx, "/forbidden"); err == nil || forbiddenCalls.Load() != 1 {
		t.Fatalf("403 GetStream err=%v calls=%d, want error & 1", err, forbiddenCalls.Load())
	}
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestWebDAVClientUnixSocketLifecycleAndValidation(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "webdav.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	stored := map[string][]byte{}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "MKCOL":
				w.WriteHeader(http.StatusCreated)
			case http.MethodPut:
				body, _ := io.ReadAll(r.Body)
				stored[r.URL.Path] = body
				w.WriteHeader(http.StatusCreated)
			case http.MethodGet:
				data, ok := stored[r.URL.Path]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				http.ServeContent(w, r, "", time.Unix(1700000000, 0), bytes.NewReader(data))
			case "PROPFIND":
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/segments/</D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/segments/01ABC.seg</D:href>
    <D:propstat>
      <D:prop><D:getcontentlength>10</D:getcontentlength><D:resourcetype/></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case http.MethodDelete:
				delete(stored, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	ctx := context.Background()
	rawURL := "unix://" + sockPath
	client, err := NewWebDAVClient(rawURL, nil)
	if err != nil {
		t.Fatalf("NewWebDAVClient(%q, nil) failed: %v", rawURL, err)
	}

	if err := client.EnsureDirs(ctx, "segments"); err != nil {
		t.Fatalf("EnsureDirs over unix socket failed: %v", err)
	}
	payload := []byte("0123456789")
	if err := client.Put(ctx, "/segments/01ABC.seg", int64(len(payload)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}); err != nil {
		t.Fatalf("Put over unix socket failed: %v", err)
	}

	rrc, err := client.GetRange(ctx, "/segments/01ABC.seg", 2, 6)
	if err != nil {
		t.Fatalf("GetRange over unix socket failed: %v", err)
	}
	got, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(got) != "23456" {
		t.Fatalf("GetRange over unix socket = %q, want 23456", got)
	}

	entries, err := client.List(ctx, "/segments")
	if err != nil || len(entries) != 1 || entries[0].Name != "01ABC.seg" || entries[0].Size != 10 {
		t.Fatalf("List over unix socket = (%+v, %v), want 01ABC.seg size=10", entries, err)
	}

	// Custom http.Client with nil or *http.Transport (even with Proxy set) also dials the unix socket directly.
	clientWithTimeout, err := NewWebDAVClient(rawURL, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewWebDAVClient with custom timeout client failed: %v", err)
	}
	if err := clientWithTimeout.Delete(ctx, "/segments/01ABC.seg"); err != nil {
		t.Fatalf("Delete via custom timeout client failed: %v", err)
	}

	proxyTransport := http.DefaultTransport.(*http.Transport).Clone()
	proxyTransport.Proxy = func(*http.Request) (*url.URL, error) {
		return url.Parse("http://127.0.0.1:1")
	}
	clientWithProxyTransport, err := NewWebDAVClient(rawURL, &http.Client{Transport: proxyTransport})
	if err != nil {
		t.Fatalf("NewWebDAVClient with proxied *http.Transport failed: %v", err)
	}
	if err := clientWithProxyTransport.EnsureDirs(ctx, "meta"); err != nil {
		t.Fatalf("EnsureDirs via proxied *http.Transport over unix socket failed: %v", err)
	}

	for _, bad := range []string{
		"unix://",
		"unix:///",
		"unix://relative.sock",
		"unix://host/path/to.sock",
	} {
		if _, err := NewWebDAVClient(bad, nil); err == nil {
			t.Fatalf("NewWebDAVClient(%q) succeeded, want error", bad)
		}
	}
	if _, err := NewWebDAVClient(rawURL, &http.Client{Transport: stubRoundTripper{}}); err == nil {
		t.Fatal("NewWebDAVClient with non-*http.Transport succeeded, want error")
	}
}
