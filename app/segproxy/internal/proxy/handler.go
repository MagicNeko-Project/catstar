package proxy

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/singleflight"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

const (
	mimeTypeAPIV1                = "application/vnd.x.restic.rest.v1"
	mimeTypeAPIV2                = "application/vnd.x.restic.rest.v2"
	defaultCacheCoalesceMaxBytes = 32 << 20 // 32 MiB
	authCacheTTL                 = time.Minute
	maxSegmentLookupTrials       = 4
)

// HandlerConfig configures the restic REST HTTP handler.
type HandlerConfig struct {
	Store            *store.Store
	DataRemote       remote.RemoteStore
	Cache            *CacheManager
	Staging          *StagingBudget
	Pins             *ReaderPins
	Flusher          FlusherTrigger
	FlushOnSnapshot  bool
	HtpasswdPath     string
	PrivateRepos     bool
	MinFreeDisk      int64
	CacheMaxPackSize int64
	Logger           *slog.Logger
}

// Handler implements the restic REST Backend API v1/v2.
type Handler struct {
	store            *store.Store
	dataRemote       remote.RemoteStore
	cache            *CacheManager
	staging          *StagingBudget
	pins             *ReaderPins
	flusher          FlusherTrigger
	flushOnSnapshot  bool
	privateRepos     bool
	minFreeDisk      int64
	cacheMaxPackSize int64
	auth             *htpasswdValidator
	sf               singleflight.Group
	logger           *slog.Logger
}

// NewHandler constructs a restic REST HTTP handler.
func NewHandler(cfg HandlerConfig) (*Handler, error) {
	if cfg.Store == nil || cfg.DataRemote == nil || cfg.Cache == nil || cfg.Staging == nil || cfg.Pins == nil {
		return nil, errors.New("REST handler is missing a required component")
	}
	var auth *htpasswdValidator
	if cfg.HtpasswdPath != "" {
		var err error
		auth, err = loadHtpasswd(cfg.HtpasswdPath)
		if err != nil {
			return nil, fmt.Errorf("load htpasswd: %w", err)
		}
	}
	if cfg.PrivateRepos && auth == nil {
		return nil, errors.New("private repositories need an htpasswd file")
	}
	if cfg.MinFreeDisk < 0 {
		return nil, fmt.Errorf("minimum free disk space must not be negative, got %d", cfg.MinFreeDisk)
	}
	minFree := cfg.MinFreeDisk
	if minFree == 0 {
		minFree = minFreeDiskBytes
	}
	if cfg.CacheMaxPackSize < 0 {
		return nil, fmt.Errorf("cache maximum pack size must not be negative, got %d", cfg.CacheMaxPackSize)
	}
	cacheMaxPack := cfg.CacheMaxPackSize
	if cacheMaxPack == 0 {
		cacheMaxPack = defaultCacheCoalesceMaxBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		store:            cfg.Store,
		dataRemote:       cfg.DataRemote,
		cache:            cfg.Cache,
		staging:          cfg.Staging,
		pins:             cfg.Pins,
		flusher:          cfg.Flusher,
		flushOnSnapshot:  cfg.FlushOnSnapshot,
		privateRepos:     cfg.PrivateRepos,
		minFreeDisk:      minFree,
		cacheMaxPackSize: cacheMaxPack,
		auth:             auth,
		logger:           logger,
	}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var authUser string
	if h.auth != nil {
		user, pass, ok := r.BasicAuth()
		if !ok || !h.auth.Validate(user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="segproxy"`)
			httpError(w, http.StatusUnauthorized)
			return
		}
		authUser = user
	}

	route, ok := parseRequestRoute(r.URL.Path)
	if !ok {
		httpError(w, http.StatusNotFound)
		return
	}

	if h.privateRepos && !repoAllowedForUser(route.repo, authUser) {
		httpError(w, http.StatusForbidden)
		return
	}

	if route.isRoot {
		switch r.Method {
		case http.MethodPost:
			if r.URL.Query().Get("create") != "true" {
				httpError(w, http.StatusBadRequest)
				return
			}
			if err := h.store.EnsureRepo(r.Context(), route.repo, time.Now().Unix()); err != nil {
				h.internalErr(w, r, "create repository", err)
				return
			}
			if err := os.MkdirAll(h.store.LocksDir(route.repo), 0o750); err != nil {
				h.internalErr(w, r, "create restic lock directory", err)
				return
			}
			if h.flusher != nil {
				h.flusher.MarkMetaDirty()
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			httpError(w, http.StatusNotImplemented)
		default:
			w.Header().Set("Allow", "POST")
			httpError(w, http.StatusMethodNotAllowed)
		}
		return
	}

	if route.repo != "" {
		exists, err := h.store.RepoExists(r.Context(), route.repo)
		if err != nil {
			h.internalErr(w, r, "look up repository", err)
			return
		}
		if !exists {
			httpError(w, http.StatusNotFound)
			return
		}
	}

	if route.isList {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			httpError(w, http.StatusMethodNotAllowed)
			return
		}
		h.handleList(w, r, route.repo, route.objType)
		return
	}

	if route.objType == format.TypeLocks {
		switch r.Method {
		case http.MethodHead:
			h.handleHeadLock(w, r, route.repo, route.name)
		case http.MethodGet:
			h.handleGetLock(w, r, route.repo, route.name)
		case http.MethodPost:
			h.handlePostLock(w, r, route.repo, route.name)
		case http.MethodDelete:
			h.handleDeleteLock(w, r, route.repo, route.name)
		default:
			w.Header().Set("Allow", "HEAD, GET, POST, DELETE")
			httpError(w, http.StatusMethodNotAllowed)
		}
		return
	}

	switch r.Method {
	case http.MethodHead:
		h.handleHead(w, r, route.repo, route.objType, route.name)
	case http.MethodGet:
		h.handleGet(w, r, route.repo, route.objType, route.name)
	case http.MethodPost:
		h.handlePost(w, r, route.repo, route.objType, route.name)
	case http.MethodDelete:
		h.handleDelete(w, r, route.repo, route.objType, route.name)
	default:
		w.Header().Set("Allow", "HEAD, GET, POST, DELETE")
		httpError(w, http.StatusMethodNotAllowed)
	}
}

type parsedRoute struct {
	repo    string
	isRoot  bool
	objType format.ObjectType
	name    string
	isList  bool
}

func isResticObjectDir(seg string) bool {
	switch format.ObjectType(seg) {
	case format.TypeData, format.TypeIndex, format.TypeKeys, format.TypeLocks, format.TypeSnapshots:
		return true
	default:
		return false
	}
}

func repoAllowedForUser(repo, user string) bool {
	if repo == "" || user == "" {
		return false
	}
	owner := repo
	if before, _, ok := strings.Cut(repo, "/"); ok {
		owner = before
	}
	return owner == user
}

func parseRequestRoute(urlPath string) (parsedRoute, bool) {
	if !strings.HasPrefix(urlPath, "/") || strings.Contains(urlPath, "//") {
		return parsedRoute{}, false
	}
	if urlPath == "/" {
		return parsedRoute{repo: "", isRoot: true}, true
	}

	trimmed := urlPath[1:]
	trailingSlash := strings.HasSuffix(trimmed, "/")
	if trailingSlash {
		trimmed = trimmed[:len(trimmed)-1]
	}
	parts := strings.Split(trimmed, "/")
	last := len(parts) - 1

	// /config or /<repo>/config
	if parts[last] == string(format.TypeConfig) && !trailingSlash {
		repo := strings.Join(parts[:last], "/")
		if err := format.ValidateRepoName(repo); err != nil {
			return parsedRoute{}, false
		}
		return parsedRoute{repo: repo, objType: format.TypeConfig, name: "config"}, true
	}

	// /{type}/ or /<repo>/{type}/
	if isResticObjectDir(parts[last]) && trailingSlash {
		repo := strings.Join(parts[:last], "/")
		if err := format.ValidateRepoName(repo); err != nil {
			return parsedRoute{}, false
		}
		return parsedRoute{repo: repo, objType: format.ObjectType(parts[last]), isList: true}, true
	}

	// /{type}/{hex64} or /<repo>/{type}/{hex64}
	if len(parts) >= 2 && isResticObjectDir(parts[last-1]) && !trailingSlash {
		if !format.IsValidHexName(parts[last]) {
			return parsedRoute{}, false
		}
		repo := strings.Join(parts[:last-1], "/")
		if err := format.ValidateRepoName(repo); err != nil {
			return parsedRoute{}, false
		}
		return parsedRoute{repo: repo, objType: format.ObjectType(parts[last-1]), name: parts[last]}, true
	}

	// /<repo> or /<repo>/ (1-2 segments)
	repo := strings.Join(parts, "/")
	if err := format.ValidateRepoName(repo); err != nil {
		return parsedRoute{}, false
	}
	return parsedRoute{repo: repo, isRoot: true}, true
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request, repo string, objType format.ObjectType) {
	isV2 := strings.Contains(r.Header.Get("Accept"), mimeTypeAPIV2)
	if isV2 {
		w.Header().Set("Content-Type", mimeTypeAPIV2)
	} else {
		w.Header().Set("Content-Type", mimeTypeAPIV1)
	}

	bw := bufio.NewWriterSize(w, 16*1024)
	_ = bw.WriteByte('[')
	first := true

	writeItem := func(item store.ListItem) error {
		if !first {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		first = false
		var b []byte
		var err error
		if isV2 {
			b, err = json.Marshal(item)
		} else {
			b, err = json.Marshal(item.Name)
		}
		if err != nil {
			return err
		}
		_, err = bw.Write(b)
		return err
	}

	var err error
	if objType == format.TypeLocks {
		err = h.listLocks(repo, writeItem)
	} else {
		err = h.store.ListActiveObjects(r.Context(), repo, objType, writeItem)
	}
	if err != nil {
		// Headers were not flushed unless bw overflowed; log error if mid-stream.
		if first {
			h.internalErr(w, r, "list objects", err)
		} else {
			h.logger.Error("listing interrupted", "repo", repo, "type", string(objType), "error", err)
		}
		return
	}

	_ = bw.WriteByte(']')
	_ = bw.Flush()
}

func (h *Handler) listLocks(repo string, fn func(store.ListItem) error) error {
	entries, err := os.ReadDir(h.store.LocksDir(repo))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if ent.IsDir() || strings.HasPrefix(ent.Name(), ".tmp-") {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		if err := fn(store.ListItem{Name: ent.Name(), Size: info.Size()}); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) handleHeadLock(w http.ResponseWriter, r *http.Request, repo, name string) {
	info, err := os.Stat(filepath.Join(h.store.LocksDir(repo), name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			httpError(w, http.StatusNotFound)
			return
		}
		h.internalErr(w, r, "inspect restic lock", err)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleGetLock(w http.ResponseWriter, r *http.Request, repo, name string) {
	f, err := os.Open(filepath.Join(h.store.LocksDir(repo), name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			httpError(w, http.StatusNotFound)
			return
		}
		h.internalErr(w, r, "open restic lock", err)
		return
	}
	defer func() { _ = f.Close() }()
	http.ServeContent(w, r, "", time.Unix(0, 0), f)
}

func (h *Handler) handlePostLock(w http.ResponseWriter, r *http.Request, repo, name string) {
	locksDir := h.store.LocksDir(repo)
	if err := os.MkdirAll(locksDir, 0o750); err != nil {
		h.internalErr(w, r, "create restic lock directory", err)
		return
	}
	lockPath := filepath.Join(locksDir, name)
	if _, err := os.Stat(lockPath); err == nil {
		httpError(w, http.StatusForbidden)
		return
	}

	tmpPath := filepath.Join(locksDir, ".tmp-"+format.NewULID())
	defer func() { _ = os.Remove(tmpPath) }()
	if _, _, err := writeVerifiedTempFile(tmpPath, r.Body, name, true); err != nil {
		h.writeUploadError(w, r, err)
		return
	}

	// Atomic exclusive creation prevents concurrent lock overwrites.
	if err := os.Link(tmpPath, lockPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			httpError(w, http.StatusForbidden)
			return
		}
		h.internalErr(w, r, "store restic lock", err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDeleteLock(w http.ResponseWriter, r *http.Request, repo, name string) {
	err := os.Remove(filepath.Join(h.store.LocksDir(repo), name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.internalErr(w, r, "remove restic lock", err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleHead(w http.ResponseWriter, r *http.Request, repo string, objType format.ObjectType, name string) {
	rec, ok, err := h.store.LookupActiveObject(r.Context(), repo, objType, name)
	if err != nil {
		h.internalErr(w, r, "look up object", err)
		return
	}
	if !ok {
		httpError(w, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(rec.Size, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handlePost(w http.ResponseWriter, r *http.Request, repo string, objType format.ObjectType, name string) {
	if err := CheckFreeDisk(h.store.DataDir(), h.minFreeDisk); err != nil {
		h.logger.Warn("upload refused", "reason", "low disk space", "repo", repo, "type", string(objType), "name", name, "error", err)
		httpError(w, http.StatusInsufficientStorage)
		return
	}

	var reserved int64
	if objType == format.TypeData {
		if r.ContentLength < 0 {
			httpError(w, http.StatusLengthRequired)
			return
		}
		if r.ContentLength > 0 {
			if err := h.staging.Reserve(r.Context(), r.ContentLength, h.flusher); err != nil {
				if errors.Is(err, ErrStagingFull) {
					w.Header().Set("Retry-After", "5")
					httpError(w, http.StatusServiceUnavailable)
					return
				}
				httpError(w, http.StatusRequestTimeout)
				return
			}
			reserved = r.ContentLength
			h.cache.EvictIfNeeded()
		}
	}

	releaseReserved := func() {
		if reserved > 0 {
			h.staging.Release(reserved)
			reserved = 0
		}
	}

	tmpPath := filepath.Join(h.store.StagingDir(), ".tmp-"+format.NewULID())
	verifyHash := objType != format.TypeConfig

	digest, size, err := writeVerifiedTempFile(tmpPath, r.Body, name, verifyHash)
	if err != nil {
		_ = os.Remove(tmpPath)
		releaseReserved()
		h.writeUploadError(w, r, err)
		return
	}

	stagingName := formatStagingFilename(repo, objType, name)
	stagingPath := h.store.StagingPath(stagingName)
	if err := os.Rename(tmpPath, stagingPath); err != nil {
		_ = os.Remove(tmpPath)
		releaseReserved()
		h.internalErr(w, r, "stage upload", err)
		return
	}

	nowUnix := time.Now().Unix()
	upRes, err := h.store.UpsertStagedObject(r.Context(), repo, objType, name, size, digest, stagingName, nowUnix)
	if err != nil {
		_ = os.Remove(stagingPath)
		releaseReserved()
		h.internalErr(w, r, "record staged object", err)
		return
	}

	switch upRes.Status {
	case store.UpsertConflict:
		_ = os.Remove(stagingPath)
		releaseReserved()
		httpError(w, http.StatusForbidden)
		return
	case store.UpsertIdempotent, store.UpsertResurrectedRemote:
		_ = os.Remove(stagingPath)
		releaseReserved()
		if upRes.Status == store.UpsertResurrectedRemote && h.flusher != nil {
			h.flusher.MarkMetaDirty()
		}
		w.WriteHeader(http.StatusOK)
		return
	case store.UpsertStaged:
		if upRes.PrevStagingName != "" {
			_ = os.Remove(h.store.StagingPath(upRes.PrevStagingName))
			if objType == format.TypeData && upRes.PrevSize > 0 {
				h.staging.Release(upRes.PrevSize)
			}
		}
		if format.IsPinnedMetadata(objType) {
			if err := linkMetaFile(stagingPath, h.store.MetaPath(repo, objType, digest)); err != nil {
				h.logger.Warn("pinned object link failed", "repo", repo, "type", string(objType), "name", name, "error", err)
			}
		}
		if h.flusher != nil {
			h.flusher.MarkMetaDirty()
			if h.flushOnSnapshot && objType == format.TypeSnapshots {
				// A single-writer failure is logged where it is detected.
				if err := h.flusher.FlushAndPublishBestEffort(r.Context()); err != nil && !errors.Is(err, ErrSplitBrainFence) {
					h.logger.Warn("flush on snapshot failed", "repo", repo, "name", name, "error", err)
				}
			} else {
				h.flusher.Trigger()
			}
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request, repo string, objType format.ObjectType, name string) {
	ctx := r.Context()

	for attempt := range maxSegmentLookupTrials {
		rec, ok, err := h.store.LookupActiveObject(ctx, repo, objType, name)
		if err != nil {
			h.internalErr(w, r, "look up object", err)
			return
		}
		if !ok {
			httpError(w, http.StatusNotFound)
			return
		}

		// 1. Check local storage paths first (prefer staging over pinned meta so mutable config replacements never read stale meta/config).
		if rec.StagingName != "" {
			if f, err := os.Open(h.store.StagingPath(rec.StagingName)); err == nil {
				defer func() { _ = f.Close() }()
				http.ServeContent(w, r, "", time.Unix(0, 0), f)
				return
			}
		}
		if rec.PinnedLocal {
			metaPath := h.store.MetaPath(repo, objType, rec.SHA256)
			if f, err := os.Open(metaPath); err == nil {
				defer func() { _ = f.Close() }()
				http.ServeContent(w, r, "", time.Unix(0, 0), f)
				return
			}
		}
		if objType == format.TypeData {
			h.cache.Pin(name)
			cachePath := h.store.CachePath(name)
			f, err := os.Open(cachePath)
			if err == nil {
				h.cache.Touch(name, time.Now())
				h.cache.Unpin(name)
				defer func() { _ = f.Close() }()
				http.ServeContent(w, r, "", time.Unix(0, 0), f)
				return
			}
			h.cache.Unpin(name)
		}

		// 2. If still STAGED/FLUSHING, re-loop briefly in case flusher just committed to cache/REMOTE.
		if rec.SyncState != "REMOTE" || rec.SegID == "" {
			if attempt+1 < maxSegmentLookupTrials && !sleepWithContext(ctx, 5*time.Millisecond) {
				return
			}
			continue
		}

		// 3. Remote fetch protected by ReaderPins against concurrent DRAINING deletion.
		if !h.pins.Acquire(rec.SegID) {
			if attempt+1 < maxSegmentLookupTrials && !sleepWithContext(ctx, 5*time.Millisecond) {
				return
			}
			continue
		}
		h.serveRemoteObject(w, r, rec)
		return
	}

	h.logger.Warn("object read retries exhausted", "repo", repo, "type", string(objType), "name", name)
	w.Header().Set("Retry-After", "1")
	httpError(w, http.StatusServiceUnavailable)
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (h *Handler) serveRemoteObject(w http.ResponseWriter, r *http.Request, rec store.ObjectRecord) {
	defer h.pins.Release(rec.SegID)

	if rec.PinnedLocal {
		metaPath := h.store.MetaPath(rec.Repo, rec.Type, rec.SHA256)
		if err := h.fetchRemoteToFile(rec, metaPath, false); err != nil {
			h.writeRemoteReadError(w, r, "fetch pinned object", err)
			return
		}
		f, err := os.Open(metaPath)
		if err != nil {
			h.internalErr(w, r, "open pinned object", err)
			return
		}
		defer func() { _ = f.Close() }()
		http.ServeContent(w, r, "", time.Unix(0, 0), f)
		return
	}

	if rec.Size <= h.cacheMaxPackSize {
		h.cache.Pin(rec.Name)
		defer h.cache.Unpin(rec.Name)

		if err := h.fetchRemoteToFile(rec, h.store.CachePath(rec.Name), true); err != nil {
			h.writeRemoteReadError(w, r, "cache data pack", err)
			return
		}
		f, err := os.Open(h.store.CachePath(rec.Name))
		if err != nil {
			h.internalErr(w, r, "open cached data pack", err)
			return
		}
		defer func() { _ = f.Close() }()
		http.ServeContent(w, r, "", time.Unix(0, 0), f)
		return
	}

	// Large pack (> cacheMaxPackSize): direct pass-through without populating cache/.
	h.serveRemotePassThrough(w, r, rec)
}

const remoteFetchTimeout = 10 * time.Minute

func (h *Handler) fetchRemoteToFile(rec store.ObjectRecord, destPath string, addToCache bool) error {
	_, err, _ := h.sf.Do(destPath, func() (any, error) {
		if _, statErr := os.Stat(destPath); statErr == nil {
			if addToCache {
				h.cache.Touch(rec.Name, time.Now())
			}
			return nil, nil
		}

		// Detach from any single caller's request context so leader cancellation cannot abort coalesced readers.
		fetchCtx, cancel := context.WithTimeout(context.Background(), remoteFetchTimeout)
		defer cancel()

		if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
			return nil, err
		}
		tmpPath := filepath.Join(filepath.Dir(destPath), ".tmp-"+format.NewULID())
		defer func() { _ = os.Remove(tmpPath) }()

		if rec.Size == 0 {
			f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return nil, err
			}
			emptySum := sha256.Sum256(nil)
			if emptySum != rec.SHA256 {
				_ = f.Close()
				return nil, errors.New("SHA-256 mismatch for an empty object")
			}
			if err := f.Sync(); err != nil {
				_ = f.Close()
				return nil, err
			}
			if err := f.Close(); err != nil {
				return nil, err
			}
		} else {
			rc, err := h.dataRemote.GetRange(fetchCtx, "/segments/"+rec.SegID+".seg", rec.PayloadOffset, rec.PayloadOffset+rec.Size-1)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errRemoteRead, err)
			}
			f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				_ = rc.Close()
				return nil, err
			}

			hasher := sha256.New()
			bufPtr := getIOBuf()
			n, copyErr := io.CopyBuffer(io.MultiWriter(f, hasher), remoteReadErrReader{r: rc}, *bufPtr)
			putIOBuf(bufPtr)
			_ = rc.Close()

			if copyErr != nil {
				_ = f.Close()
				return nil, copyErr
			}
			if n != rec.Size {
				_ = f.Close()
				return nil, fmt.Errorf("%w: got %d bytes, want %d", errRemoteRead, n, rec.Size)
			}
			if !subtleEqualHash(hasher.Sum(nil), rec.SHA256[:]) {
				_ = f.Close()
				return nil, fmt.Errorf("SHA-256 mismatch for %s/%s read from the data remote", rec.Type, rec.Name)
			}
			if err := f.Sync(); err != nil {
				_ = f.Close()
				return nil, err
			}
			if err := f.Close(); err != nil {
				return nil, err
			}
		}

		now := time.Now()
		_ = os.Chtimes(tmpPath, now, now)
		if err := os.Rename(tmpPath, destPath); err != nil {
			return nil, err
		}
		if addToCache {
			h.cache.Put(rec.Name, rec.Size, now)
		}
		return nil, nil
	})
	return err
}

func (h *Handler) serveRemotePassThrough(w http.ResponseWriter, r *http.Request, rec store.ObjectRecord) {
	rangeHdr := r.Header.Get("Range")
	if rangeHdr == "" {
		if rec.Size == 0 {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		rc, err := h.dataRemote.GetRange(r.Context(), "/segments/"+rec.SegID+".seg", rec.PayloadOffset, rec.PayloadOffset+rec.Size-1)
		if err != nil {
			h.writeRemoteReadError(w, r, "read object from data remote", fmt.Errorf("%w: %w", errRemoteRead, err))
			return
		}
		defer func() { _ = rc.Close() }()

		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(rec.Size, 10))
		w.WriteHeader(http.StatusOK)

		bufPtr := getIOBuf()
		_, _ = io.CopyBuffer(w, rc, *bufPtr)
		putIOBuf(bufPtr)
		return
	}

	start, end, ok := parseSingleRange(rangeHdr, rec.Size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", rec.Size))
		httpError(w, http.StatusRequestedRangeNotSatisfiable)
		return
	}

	rc, err := h.dataRemote.GetRange(r.Context(), "/segments/"+rec.SegID+".seg", rec.PayloadOffset+start, rec.PayloadOffset+end)
	if err != nil {
		h.writeRemoteReadError(w, r, "read object range from data remote", fmt.Errorf("%w: %w", errRemoteRead, err))
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, rec.Size))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)

	bufPtr := getIOBuf()
	_, _ = io.CopyBuffer(w, rc, *bufPtr)
	putIOBuf(bufPtr)
}

func parseSingleRange(header string, size int64) (start, end int64, ok bool) {
	if size <= 0 || len(header) < 6 || !strings.EqualFold(header[:6], "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(header[6:])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	before, after, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, false
	}
	left := strings.TrimSpace(before)
	right := strings.TrimSpace(after)

	if left == "" {
		// Suffix range: bytes=-N
		suffix, err := strconv.ParseInt(right, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix >= size {
			return 0, size - 1, true
		}
		return size - suffix, size - 1, true
	}

	var err error
	start, err = strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if right == "" {
		return start, size - 1, true
	}
	end, err = strconv.ParseInt(right, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request, repo string, objType format.ObjectType, name string) {
	res, err := h.store.DeleteObject(r.Context(), repo, objType, name, time.Now().Unix())
	if err != nil {
		h.internalErr(w, r, "tombstone object", err)
		return
	}
	if res.Outcome == store.DeleteTombstoned && h.flusher != nil {
		h.flusher.MarkMetaDirty()
	}
	w.WriteHeader(http.StatusOK)
}

var errHashMismatch = errors.New("SHA-256 mismatch in uploaded object")

func writeVerifiedTempFile(tmpPath string, body io.Reader, expectedName string, verifyHash bool) ([32]byte, int64, error) {
	var zero [32]byte
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return zero, 0, err
	}

	hasher := sha256.New()
	bufPtr := getIOBuf()
	n, copyErr := io.CopyBuffer(io.MultiWriter(f, hasher), body, *bufPtr)
	putIOBuf(bufPtr)

	if copyErr != nil {
		_ = f.Close()
		return zero, 0, copyErr
	}

	var digest [32]byte
	copy(digest[:], hasher.Sum(nil))
	if verifyHash && hex.EncodeToString(digest[:]) != expectedName {
		_ = f.Close()
		return zero, 0, errHashMismatch
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return zero, 0, err
	}
	if err := f.Close(); err != nil {
		return zero, 0, err
	}
	return digest, n, nil
}

func linkMetaFile(stagingPath, metaPath string) error {
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o750); err != nil {
		return err
	}
	tmpMeta := metaPath + ".tmp-" + format.NewULID()
	if err := os.Link(stagingPath, tmpMeta); err != nil {
		return err
	}
	if err := os.Rename(tmpMeta, metaPath); err != nil {
		_ = os.Remove(tmpMeta)
		return err
	}
	return nil
}

func (h *Handler) writeUploadError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errHashMismatch), errors.Is(err, io.ErrUnexpectedEOF):
		httpError(w, http.StatusBadRequest)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		httpError(w, http.StatusRequestTimeout)
	default:
		h.internalErr(w, r, "receive upload", err)
	}
}

func (h *Handler) writeRemoteReadError(w http.ResponseWriter, r *http.Request, op string, err error) {
	if errors.Is(err, errRemoteRead) {
		h.logRequestFailure(slog.LevelWarn, r, op, http.StatusServiceUnavailable, err)
		w.Header().Set("Retry-After", "5")
		httpError(w, http.StatusServiceUnavailable)
		return
	}
	h.internalErr(w, r, op, err)
}

func (h *Handler) internalErr(w http.ResponseWriter, r *http.Request, op string, err error) {
	h.logRequestFailure(slog.LevelError, r, op, http.StatusInternalServerError, err)
	httpError(w, http.StatusInternalServerError)
}

// logRequestFailure records why a request was answered with a failure status;
// the response itself carries only the status text.
func (h *Handler) logRequestFailure(level slog.Level, r *http.Request, operation string, status int, err error) {
	h.logger.Log(r.Context(), level, "request failed",
		"operation", operation, "method", r.Method, "request_path", r.URL.Path, "status", status, "error", err)
}

func httpError(w http.ResponseWriter, code int) {
	http.Error(w, http.StatusText(code), code)
}

func subtleEqualHash(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

type authCacheEntry struct {
	verifier []byte
	expiry   time.Time
}

type htpasswdValidator struct {
	mu    sync.Mutex
	users map[string]string
	cache map[string]authCacheEntry
}

func loadHtpasswd(path string) (*htpasswdValidator, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	users := make(map[string]string)
	lineNo := 0
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		lineNo++
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rawUser, rawHash, ok := strings.Cut(line, ":")
		if !ok || rawUser == "" {
			return nil, fmt.Errorf("htpasswd %s:%d: malformed entry", path, lineNo)
		}
		user := strings.TrimSpace(rawUser)
		hashed := strings.TrimSpace(rawHash)
		if user == "" || hashed == "" {
			return nil, fmt.Errorf("htpasswd %s:%d: empty username or password hash", path, lineNo)
		}
		if shaPart, ok := strings.CutPrefix(hashed, "{SHA}"); ok {
			decoded, derr := base64.StdEncoding.DecodeString(shaPart)
			if derr != nil || len(decoded) != sha1.Size {
				return nil, fmt.Errorf("htpasswd %s:%d: invalid {SHA} hash for user %q", path, lineNo, user)
			}
		} else if strings.HasPrefix(hashed, "$2a$") || strings.HasPrefix(hashed, "$2b$") || strings.HasPrefix(hashed, "$2y$") {
			if _, berr := bcrypt.Cost([]byte(hashed)); berr != nil {
				return nil, fmt.Errorf("htpasswd %s:%d: invalid bcrypt hash for user %q: %w", path, lineNo, user, berr)
			}
		} else {
			return nil, fmt.Errorf("htpasswd %s:%d: unsupported password hash format for user %q (expected bcrypt or {SHA})", path, lineNo, user)
		}
		users[user] = hashed
	}
	if len(users) == 0 {
		return nil, fmt.Errorf("htpasswd %s contains no valid user entries", path)
	}
	return &htpasswdValidator{
		users: users,
		cache: make(map[string]authCacheEntry),
	}, nil
}

func (v *htpasswdValidator) Validate(user, password string) bool {
	hashed, exists := v.users[user]
	if !exists {
		return false
	}
	credDigest := sha256.Sum256([]byte(user + ":" + password))
	now := time.Now()

	v.mu.Lock()
	if ent, ok := v.cache[user]; ok && now.Before(ent.expiry) && subtle.ConstantTimeCompare(ent.verifier, credDigest[:]) == 1 {
		v.mu.Unlock()
		return true
	}
	v.mu.Unlock()

	var match bool
	if shaPart, ok := strings.CutPrefix(hashed, "{SHA}"); ok {
		sum := sha1.Sum([]byte(password))
		b64 := base64.StdEncoding.EncodeToString(sum[:])
		match = subtle.ConstantTimeCompare([]byte(shaPart), []byte(b64)) == 1
	} else if strings.HasPrefix(hashed, "$2a$") || strings.HasPrefix(hashed, "$2b$") || strings.HasPrefix(hashed, "$2y$") {
		match = bcrypt.CompareHashAndPassword([]byte(hashed), []byte(password)) == nil
	}
	if !match {
		return false
	}

	v.mu.Lock()
	v.cache[user] = authCacheEntry{
		verifier: credDigest[:],
		expiry:   now.Add(authCacheTTL),
	}
	v.mu.Unlock()
	return true
}
