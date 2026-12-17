package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

const localTempFilePrefix = ".segproxy-tmp-"

// Open constructs a RemoteStore from rawURL, supporting WebDAV (http://, https://, unix:///path/to.sock)
// and local filesystem directories (file:///abs/path or /abs/path).
func Open(rawURL string) (RemoteStore, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("remote URL must not be empty")
	}
	if strings.HasPrefix(trimmed, "/") {
		return NewLocalStore(trimmed)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse remote URL %q: %w", rawURL, err)
	}
	if parsed.Scheme == "file" {
		if parsed.Host != "" || parsed.User != nil || !strings.HasPrefix(parsed.Path, "/") {
			return nil, fmt.Errorf("file remote URL %q must use an absolute path (e.g. file:///mnt/backup)", rawURL)
		}
		if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return nil, fmt.Errorf("file remote URL %q must not include query or fragment", rawURL)
		}
		return NewLocalStore(parsed.Path)
	}
	return NewWebDAVClient(trimmed, nil)
}

// LocalStore implements RemoteStore backed by a local or mounted POSIX directory.
type LocalStore struct {
	rootDir string
}

// NewLocalStore constructs a LocalStore rooted at the absolute directory path rootDir.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	if rootDir == "" {
		return nil, errors.New("local remote path must not be empty")
	}
	if strings.ContainsRune(rootDir, 0) {
		return nil, errors.New("local remote path must not contain NUL bytes")
	}
	if !filepath.IsAbs(rootDir) {
		return nil, fmt.Errorf("local remote path %q must be absolute", rootDir)
	}
	cleanRoot := filepath.Clean(rootDir)
	if info, err := os.Stat(cleanRoot); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("local remote path %q is not a directory", cleanRoot)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat local remote path %q: %w", cleanRoot, err)
	}
	return &LocalStore{rootDir: cleanRoot}, nil
}

func (s *LocalStore) resolvePath(remotePath string, allowRoot bool) (string, error) {
	if strings.ContainsRune(remotePath, 0) {
		return "", fmt.Errorf("invalid remote path %q: contains NUL byte", remotePath)
	}
	for seg := range strings.SplitSeq(strings.TrimLeft(remotePath, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid remote path %q: parent traversal not allowed", remotePath)
		}
	}
	clean := path.Clean("/" + strings.TrimLeft(remotePath, "/"))
	if clean == "/" {
		if !allowRoot {
			return "", fmt.Errorf("invalid remote path %q: targets root directory", remotePath)
		}
		return s.rootDir, nil
	}
	rel := strings.TrimPrefix(clean, "/")
	return filepath.Join(s.rootDir, filepath.FromSlash(rel)), nil
}

// EnsureDirs creates each directory path (and parent components) idempotently under rootDir.
func (s *LocalStore) EnsureDirs(ctx context.Context, dirs ...string) error {
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, err := s.resolvePath(dir, true)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(target, 0o750); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Put atomically writes a known-size payload into remotePath via temp file + fsync + rename.
func (s *LocalStore) Put(ctx context.Context, remotePath string, size int64, getBody func() (io.ReadCloser, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size < 0 {
		return fmt.Errorf("PUT %s: negative size %d", remotePath, size)
	}
	if size > 0 && getBody == nil {
		return fmt.Errorf("PUT %s: no body given for %d bytes", remotePath, size)
	}
	destPath, err := s.resolvePath(remotePath, false)
	if err != nil {
		return fmt.Errorf("PUT %s: %w", remotePath, err)
	}

	parentDir := filepath.Dir(destPath)
	tmpFile, err := os.CreateTemp(parentDir, localTempFilePrefix+"*")
	if err != nil {
		return fmt.Errorf("PUT %s: create temp file: %w", remotePath, err)
	}
	tmpPath := tmpFile.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	if size > 0 {
		body, berr := getBody()
		if berr != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("PUT %s: open body: %w", remotePath, berr)
		}
		written, copyErr := io.Copy(tmpFile, io.LimitReader(ctxReader{ctx: ctx, r: body}, size+1))
		closeBodyErr := body.Close()
		if copyErr != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("PUT %s: write body: %w", remotePath, copyErr)
		}
		if closeBodyErr != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("PUT %s: close body: %w", remotePath, closeBodyErr)
		}
		if written != size {
			_ = tmpFile.Close()
			return fmt.Errorf("PUT %s: wrote %d bytes, want %d", remotePath, written, size)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("PUT %s: sync temp file: %w", remotePath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("PUT %s: close temp file: %w", remotePath, err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("PUT %s: rename into place: %w", remotePath, err)
	}
	renamed = true
	if err := syncDirBestEffort(parentDir); err != nil {
		return fmt.Errorf("PUT %s: sync parent dir: %w", remotePath, err)
	}
	return nil
}

func syncDirBestEffort(dirPath string) error {
	d, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		// Some FUSE/NFS/SMB mounts do not support fsync on directory descriptors.
		if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOSYS) || errors.Is(syncErr, syscall.EOPNOTSUPP) || errors.Is(syncErr, syscall.EROFS) {
			return closeErr
		}
		return syncErr
	}
	return closeErr
}

// GetStream opens remotePath for sequential reading and returns its exact byte size.
func (s *LocalStore) GetStream(ctx context.Context, remotePath string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	destPath, err := s.resolvePath(remotePath, false)
	if err != nil {
		return nil, 0, fmt.Errorf("GET %s: %w", remotePath, err)
	}
	f, err := os.Open(destPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, fmt.Errorf("GET %s: %w", remotePath, ErrNotFound)
		}
		return nil, 0, fmt.Errorf("GET %s: %w", remotePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("GET %s: stat: %w", remotePath, err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("GET %s: path is a directory", remotePath)
	}
	return &limitedReadCloser{
		Reader: ctxReader{ctx: ctx, r: f},
		closer: f,
	}, info.Size(), nil
}

// GetRange reads the inclusive byte range [start, end] from remotePath.
func (s *LocalStore) GetRange(ctx context.Context, remotePath string, start, end int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if start < 0 || end < start || end-start == math.MaxInt64 {
		return nil, fmt.Errorf("invalid range [%d, %d]", start, end)
	}
	destPath, err := s.resolvePath(remotePath, false)
	if err != nil {
		return nil, fmt.Errorf("GET Range %s: %w", remotePath, err)
	}
	f, err := os.Open(destPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("GET Range %s: %w", remotePath, ErrNotFound)
		}
		return nil, fmt.Errorf("GET Range %s: %w", remotePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("GET Range %s: stat: %w", remotePath, err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("GET Range %s: path is a directory", remotePath)
	}
	if start >= info.Size() || end >= info.Size() {
		_ = f.Close()
		return nil, fmt.Errorf("GET Range %s: %w (file size %d, want [%d, %d])", remotePath, ErrRangeUnsatisfiable, info.Size(), start, end)
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("GET Range %s: seek: %w", remotePath, err)
	}
	expected := end - start + 1
	return &limitedReadCloser{
		Reader: io.LimitReader(ctxReader{ctx: ctx, r: f}, expected),
		closer: f,
	}, nil
}

// Delete removes remotePath, treating missing files as success.
func (s *LocalStore) Delete(ctx context.Context, remotePath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	destPath, err := s.resolvePath(remotePath, false)
	if err != nil {
		return fmt.Errorf("DELETE %s: %w", remotePath, err)
	}
	err = os.Remove(destPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("DELETE %s: %w", remotePath, err)
	}
	return nil
}

// List enumerates non-directory, non-temporary files directly under dir.
func (s *LocalStore) List(ctx context.Context, dir string) ([]RemoteEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirPath, err := s.resolvePath(dir, true)
	if err != nil {
		return nil, fmt.Errorf("LIST %s: %w", dir, err)
	}
	dirEntries, err := os.ReadDir(dirPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("LIST %s: %w", dir, ErrNotFound)
		}
		return nil, fmt.Errorf("LIST %s: %w", dir, err)
	}

	entries := make([]RemoteEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := de.Name()
		if de.IsDir() || strings.HasPrefix(name, localTempFilePrefix) {
			continue
		}
		var info os.FileInfo
		if de.Type()&os.ModeSymlink != 0 {
			info, err = os.Stat(filepath.Join(dirPath, name))
			if err != nil || info.IsDir() {
				continue
			}
		} else {
			info, err = de.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("LIST %s stat %s: %w", dir, name, err)
			}
		}
		entries = append(entries, RemoteEntry{
			Name:    name,
			Size:    info.Size(),
			ModTime: info.ModTime().UTC(),
		})
	}
	return entries, nil
}
