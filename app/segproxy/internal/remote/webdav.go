package remote

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound indicates a missing remote path (HTTP 404).
var ErrNotFound = errors.New("remote resource not found")

// ErrRangeUnsatisfiable indicates a byte-range request exceeded or did not match the remote object size.
var ErrRangeUnsatisfiable = errors.New("remote byte range unsatisfiable")

// RemoteEntry describes an object returned by a WebDAV directory listing.
// Size is -1 when the server omits or fails to report getcontentlength.
type RemoteEntry struct {
	Name    string
	Size    int64
	ModTime time.Time
}

// RemoteStore abstracts remote segment and metadata snapshot persistence.
type RemoteStore interface {
	EnsureDirs(ctx context.Context, dirs ...string) error
	Put(ctx context.Context, remotePath string, size int64, getBody func() (io.ReadCloser, error)) error
	GetStream(ctx context.Context, remotePath string) (io.ReadCloser, int64, error)
	GetRange(ctx context.Context, remotePath string, start, end int64) (io.ReadCloser, error)
	Delete(ctx context.Context, remotePath string) error
	List(ctx context.Context, dir string) ([]RemoteEntry, error)
}

const (
	defaultMaxRetryAttempts = 4
	baseRetryDelay          = 200 * time.Millisecond
	maxDrainBytes           = 64 * 1024
)

// WebDAVClient implements RemoteStore over HTTP/WebDAV (tested with rclone serve webdav).
type WebDAVClient struct {
	baseURL    *url.URL
	client     *http.Client
	maxRetries int
}

// NewWebDAVClient creates a WebDAVClient targeting baseURL (http://, https://, or unix:///path/to.sock).
func NewWebDAVClient(rawURL string, httpClient *http.Client) (*WebDAVClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmed == "" {
		return nil, errors.New("remote WebDAV URL must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse remote URL %q: %w", rawURL, err)
	}

	var unixSocketPath string
	switch parsed.Scheme {
	case "http", "https":
		parsed.RawQuery = ""
		parsed.Fragment = ""
		parsed.RawPath = ""
	case "unix":
		if parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || parsed.Path == "/" {
			return nil, fmt.Errorf("unix remote URL %q must use an absolute socket path (e.g. unix:///run/segproxy/webdav.sock)", rawURL)
		}
		unixSocketPath = parsed.Path
		parsed = &url.URL{
			Scheme: "http",
			User:   parsed.User,
			Host:   "unix",
		}
	default:
		return nil, fmt.Errorf("unsupported remote URL scheme %q", parsed.Scheme)
	}

	client, err := buildWebDAVHTTPClient(httpClient, unixSocketPath)
	if err != nil {
		return nil, err
	}

	return &WebDAVClient{
		baseURL:    parsed,
		client:     client,
		maxRetries: defaultMaxRetryAttempts,
	}, nil
}

func buildWebDAVHTTPClient(httpClient *http.Client, unixSocketPath string) (*http.Client, error) {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	unixDial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", unixSocketPath)
	}

	if httpClient == nil {
		transport := &http.Transport{
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   30 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 10 * time.Minute,
			ExpectContinueTimeout: 2 * time.Second,
		}
		if unixSocketPath != "" {
			transport.DialContext = unixDial
		}
		return &http.Client{Transport: transport}, nil
	}

	if unixSocketPath == "" {
		return httpClient, nil
	}

	clonedClient := *httpClient
	switch tr := httpClient.Transport.(type) {
	case nil:
		clonedClient.Transport = &http.Transport{
			DialContext:           unixDial,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 10 * time.Minute,
			ExpectContinueTimeout: 2 * time.Second,
		}
	case *http.Transport:
		clonedTransport := tr.Clone()
		clonedTransport.Proxy = nil
		clonedTransport.DialContext = unixDial
		clonedClient.Transport = clonedTransport
	default:
		return nil, errors.New("unix remote URL requires nil httpClient or *http.Transport")
	}
	return &clonedClient, nil
}

func (c *WebDAVClient) targetURL(remotePath string, isDir bool) string {
	clean := path.Clean("/" + strings.TrimLeft(remotePath, "/"))
	u := *c.baseURL
	u.RawPath = ""
	basePath := strings.TrimRight(u.Path, "/")
	if clean == "/" {
		u.Path = basePath + "/"
	} else {
		u.Path = basePath + clean
		if isDir && !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
	}
	return u.String()
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, maxDrainBytes)
	_ = body.Close()
}

func (c *WebDAVClient) doWithRetry(ctx context.Context, opLabel string, buildReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	attempts := max(1, c.maxRetries)

	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.client.Do(req)
		if err == nil {
			if !isRetryableStatus(resp.StatusCode) {
				return resp, nil
			}
			drainAndClose(resp.Body)
			lastErr = fmt.Errorf("%s: HTTP %s", opLabel, resp.Status)
		} else {
			lastErr = fmt.Errorf("%s: %w", opLabel, err)
		}
		if attempt+1 < attempts {
			if sleepErr := sleepWithJitter(ctx, baseRetryDelay<<attempt); sleepErr != nil {
				return nil, lastErr
			}
		}
	}
	return nil, lastErr
}

// EnsureDirs creates each directory path (and parent components) idempotently using MKCOL.
func (c *WebDAVClient) EnsureDirs(ctx context.Context, dirs ...string) error {
	for _, dir := range dirs {
		clean := strings.Trim(path.Clean("/"+dir), "/")
		if clean == "" {
			continue
		}
		var curr strings.Builder
		for part := range strings.SplitSeq(clean, "/") {
			curr.WriteByte('/')
			curr.WriteString(part)
			if err := c.mkcol(ctx, curr.String()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *WebDAVClient) mkcol(ctx context.Context, dir string) error {
	target := c.targetURL(dir, true)
	resp, err := c.doWithRetry(ctx, "MKCOL "+dir, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, "MKCOL", target, nil)
	})
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusMethodNotAllowed, http.StatusMovedPermanently:
		return nil
	default:
		return fmt.Errorf("MKCOL %s: unexpected HTTP %s", dir, resp.Status)
	}
}

// Put streams a known-size payload via HTTP PUT, retrying transient failures using getBody.
func (c *WebDAVClient) Put(ctx context.Context, remotePath string, size int64, getBody func() (io.ReadCloser, error)) error {
	if size < 0 {
		return fmt.Errorf("PUT %s: negative size %d", remotePath, size)
	}
	if size > 0 && getBody == nil {
		return fmt.Errorf("PUT %s: nil getBody for size %d", remotePath, size)
	}

	target := c.targetURL(remotePath, false)
	resp, err := c.doWithRetry(ctx, "PUT "+remotePath, func() (*http.Request, error) {
		var body io.ReadCloser
		if size == 0 {
			body = http.NoBody
		} else {
			var berr error
			body, berr = getBody()
			if berr != nil {
				return nil, fmt.Errorf("PUT %s open body: %w", remotePath, berr)
			}
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
		if rerr != nil {
			_ = body.Close()
			return nil, rerr
		}
		req.ContentLength = size
		req.TransferEncoding = nil
		if size == 0 {
			req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		} else {
			req.GetBody = getBody
		}
		return req, nil
	})
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("PUT %s: HTTP %s", remotePath, resp.Status)
}

func isRetryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

func sleepWithJitter(ctx context.Context, d time.Duration) error {
	jitter := time.Duration(rand.Int64N(int64(d/2 + 1)))
	timer := time.NewTimer(d + jitter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// GetStream opens a full remote object stream and returns its Content-Length (or -1 if unknown).
func (c *WebDAVClient) GetStream(ctx context.Context, remotePath string) (io.ReadCloser, int64, error) {
	target := c.targetURL(remotePath, false)
	resp, err := c.doWithRetry(ctx, "GET "+remotePath, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	})
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp.Body)
		return nil, 0, fmt.Errorf("GET %s: %w", remotePath, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		drainAndClose(resp.Body)
		return nil, 0, fmt.Errorf("GET %s: HTTP %s", remotePath, resp.Status)
	}
	return resp.Body, resp.ContentLength, nil
}

// GetRange reads the inclusive byte range [start, end] from remotePath.
func (c *WebDAVClient) GetRange(ctx context.Context, remotePath string, start, end int64) (io.ReadCloser, error) {
	if start < 0 || end < start || end-start == math.MaxInt64 {
		return nil, fmt.Errorf("invalid range [%d, %d]", start, end)
	}
	expected := end - start + 1
	target := c.targetURL(remotePath, false)
	rangeHeader := fmt.Sprintf("bytes=%d-%d", start, end)

	resp, err := c.doWithRetry(ctx, "GET Range "+remotePath, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", rangeHeader)
		return req, nil
	})
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("GET Range %s: %w", remotePath, ErrNotFound)
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("GET Range %s: %w (HTTP %s)", remotePath, ErrRangeUnsatisfiable, resp.Status)
	}

	if resp.StatusCode == http.StatusPartialContent {
		if resp.ContentLength >= 0 && resp.ContentLength != expected {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("GET Range %s: %w (got Content-Length %d, want %d)", remotePath, ErrRangeUnsatisfiable, resp.ContentLength, expected)
		}
		if resp.ContentLength < 0 {
			return &limitedReadCloser{
				Reader: io.LimitReader(resp.Body, expected),
				closer: resp.Body,
			}, nil
		}
		return resp.Body, nil
	}

	if resp.StatusCode == http.StatusOK && start == 0 {
		if resp.ContentLength >= 0 && resp.ContentLength < expected {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("GET Range %s: %w (short 200 response %d < %d)", remotePath, ErrRangeUnsatisfiable, resp.ContentLength, expected)
		}
		return &limitedReadCloser{
			Reader: io.LimitReader(resp.Body, expected),
			closer: resp.Body,
		}, nil
	}

	drainAndClose(resp.Body)
	return nil, fmt.Errorf("GET Range %s: unexpected HTTP %s", remotePath, resp.Status)
}

type limitedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (l *limitedReadCloser) Close() error {
	return l.closer.Close()
}

// Delete removes remotePath, treating 404 Not Found as success.
func (c *WebDAVClient) Delete(ctx context.Context, remotePath string) error {
	target := c.targetURL(remotePath, false)
	resp, err := c.doWithRetry(ctx, "DELETE "+remotePath, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	})
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("DELETE %s: HTTP %s", remotePath, resp.Status)
	}
}

const propfindRequestBody = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:getcontentlength/><D:getlastmodified/><D:resourcetype/></D:prop></D:propfind>`

type propfindMultiStatus struct {
	Responses []propfindResponse `xml:"response"`
}

type propfindResponse struct {
	Href      string             `xml:"href"`
	Propstats []propfindPropstat `xml:"propstat"`
}

type propfindPropstat struct {
	Prop   propfindProp `xml:"prop"`
	Status string       `xml:"status"`
}

type propfindProp struct {
	ContentLength string               `xml:"getcontentlength"`
	LastModified  string               `xml:"getlastmodified"`
	ResourceType  propfindResourceType `xml:"resourcetype"`
}

type propfindResourceType struct {
	Collection *struct{} `xml:"collection"`
}

// List enumerates non-collection entries directly under dir using WebDAV PROPFIND Depth: 1.
func (c *WebDAVClient) List(ctx context.Context, dir string) ([]RemoteEntry, error) {
	target := c.targetURL(dir, true)
	resp, err := c.doWithRetry(ctx, "PROPFIND "+dir, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "PROPFIND", target, bytes.NewBufferString(propfindRequestBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Depth", "1")
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("PROPFIND %s: %w", dir, ErrNotFound)
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PROPFIND %s: HTTP %s", dir, resp.Status)
	}

	var ms propfindMultiStatus
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil {
		return nil, fmt.Errorf("PROPFIND %s decode XML: %w", dir, err)
	}

	dirURL, _ := url.Parse(target)
	dirPath := strings.TrimRight(dirURL.Path, "/")

	entries := make([]RemoteEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		isCollection, size, modTime, ok := extractEntryProps(r.Propstats)
		if !ok || isCollection {
			continue
		}

		rawHref := strings.TrimSpace(r.Href)
		hrefPath := rawHref
		if u, err := url.Parse(rawHref); err == nil && u.Path != "" {
			hrefPath = u.Path
		} else if unescaped, uerr := url.PathUnescape(rawHref); uerr == nil {
			hrefPath = unescaped
		}
		trimmedPath := strings.TrimRight(hrefPath, "/")
		if trimmedPath == dirPath || strings.HasSuffix(rawHref, "/") {
			continue
		}
		name := path.Base(trimmedPath)
		if name == "" || name == "." || name == "/" {
			continue
		}

		entries = append(entries, RemoteEntry{
			Name:    name,
			Size:    size,
			ModTime: modTime,
		})
	}
	return entries, nil
}

func extractEntryProps(propstats []propfindPropstat) (isCollection bool, size int64, modTime time.Time, ok bool) {
	size = -1
	for _, ps := range propstats {
		if ps.Status != "" {
			fields := strings.Fields(ps.Status)
			if len(fields) < 2 || fields[1] != "200" {
				continue
			}
		}
		ok = true
		if ps.Prop.ResourceType.Collection != nil {
			isCollection = true
		}
		if ps.Prop.ContentLength != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(ps.Prop.ContentLength), 10, 64); err == nil && n >= 0 {
				size = n
			}
		}
		if ps.Prop.LastModified != "" {
			if t, err := parseDAVTime(strings.TrimSpace(ps.Prop.LastModified)); err == nil {
				modTime = t
			}
		}
	}
	return isCollection, size, modTime, ok
}

func parseDAVTime(raw string) (time.Time, error) {
	if t, err := http.ParseTime(raw); err == nil {
		return t.UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.RFC1123Z} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized time %q", raw)
}
