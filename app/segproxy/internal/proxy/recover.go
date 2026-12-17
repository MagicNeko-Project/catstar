package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

var errRemoteRead = errors.New("read from data remote")

// StartupRecover cleans transient scratch files, rolls FLUSHING rows back to STAGED,
// enforces the single-writer fence against /meta/, reconciles staging/cache, and heals missing meta/ files.
func StartupRecover(
	ctx context.Context,
	st *store.Store,
	dataRemote remote.RemoteStore,
	metaRemote remote.RemoteStore,
	cacheMgr *CacheManager,
	staging *StagingBudget,
	logger *slog.Logger,
) error {
	if metaRemote == nil {
		metaRemote = dataRemote
	}
	if err := StartupRecoverLocalAndFence(ctx, st, metaRemote, cacheMgr, staging, logger); err != nil {
		return err
	}
	_, remErr, err := HydrateMissingPinnedMetaBestEffort(ctx, st, dataRemote, logger)
	if err != nil {
		return err
	}
	if remErr != nil {
		return fmt.Errorf("fetch pinned objects: %w", remErr)
	}
	return nil
}

// StartupRecoverLocalAndFence performs all local startup recovery and enforces the single-writer
// fence against metaRemote without touching dataRemote.
func StartupRecoverLocalAndFence(
	ctx context.Context,
	st *store.Store,
	metaRemote remote.RemoteStore,
	cacheMgr *CacheManager,
	staging *StagingBudget,
	logger *slog.Logger,
) error {
	if logger == nil {
		logger = slog.Default()
	}

	purgeTempFiles(st.TmpDir(), false)
	purgeTempFiles(st.StagingDir(), true)
	purgeTempFiles(st.CacheDir(), true)
	purgeMetaTempFiles(st.LocksDir(""))
	purgeMetaTempFiles(filepath.Join(st.DataDir(), "meta"))

	reverted, err := st.RevertAllFlushing(ctx)
	if err != nil {
		return fmt.Errorf("return an interrupted flush to staging: %w", err)
	}
	if reverted > 0 {
		logger.Info("interrupted flush returned to staging", "objects", reverted)
	}

	if err := reconcileOrphanStagingFiles(ctx, st, cacheMgr, logger); err != nil {
		return fmt.Errorf("reconcile staging with the catalog: %w", err)
	}

	stagedBytes, err := st.StagedAndFlushingDataBytes(ctx)
	if err != nil {
		return fmt.Errorf("measure staged data: %w", err)
	}
	staging.SetUsed(stagedBytes)

	if _, err := checkRemoteMetaFence(ctx, st, metaRemote); err != nil {
		if errors.Is(err, ErrSplitBrainFence) {
			logger.Error("single-writer check failed", "error", err)
		}
		return err
	}

	if err := cacheMgr.RebuildFromDisk(); err != nil {
		return err
	}
	cacheMgr.EvictIfNeeded()
	return nil
}

func purgeTempFiles(dir string, tmpPrefixOnly bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if tmpPrefixOnly && !strings.HasPrefix(ent.Name(), ".tmp-") {
			continue
		}
		_ = os.Remove(filepath.Join(dir, ent.Name()))
	}
}

func purgeMetaTempFiles(metaRoot string) {
	_ = filepath.WalkDir(metaRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.Contains(d.Name(), ".tmp-") {
			_ = os.Remove(p)
		}
		return nil
	})
}

func clearDirFiles(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		_ = os.Remove(p)
		return nil
	})
}

func reconcileOrphanStagingFiles(ctx context.Context, st *store.Store, cacheMgr *CacheManager, logger *slog.Logger) error {
	activeStaging, err := st.ActiveStagingNames(ctx)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(st.StagingDir())
	if err != nil {
		return err
	}
	now := time.Now()
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if _, ok := activeStaging[name]; ok {
			continue
		}
		// File in staging/ is not referenced by any STAGED/FLUSHING row.
		// Check if it was just committed to REMOTE right before crash.
		stagingPath := st.StagingPath(name)
		repo, objType, objName, parsed := parseStagingFilename(name)
		if parsed {
			rec, found, lerr := st.LookupObjectAnyState(ctx, repo, objType, objName)
			if lerr != nil {
				return fmt.Errorf("look up staging file %s: %w", name, lerr)
			}
			if found && rec.SyncState == "REMOTE" {
				if objType == format.TypeData && rec.LiveState == "ACTIVE" {
					cachePath := st.CachePath(objName)
					if _, serr := os.Stat(cachePath); errors.Is(serr, os.ErrNotExist) {
						_ = os.Chtimes(stagingPath, now, now)
						if os.Rename(stagingPath, cachePath) == nil {
							cacheMgr.Put(objName, rec.Size, now)
							continue
						}
					}
				} else if format.IsPinnedMetadata(objType) && rec.LiveState == "ACTIVE" {
					metaPath := st.MetaPath(repo, objType, rec.SHA256)
					if _, serr := os.Stat(metaPath); errors.Is(serr, os.ErrNotExist) {
						if objType != format.TypeConfig || stagingDigestMatches(stagingPath, rec.SHA256) {
							_ = linkMetaFile(stagingPath, metaPath)
						}
					}
				}
			}
		}
		_ = os.Remove(stagingPath)
		logger.Debug("unreferenced staging file removed", "path", stagingPath)
	}
	return nil
}

func formatStagingFilename(repo string, objType format.ObjectType, name string) string {
	base := fmt.Sprintf("%s-%s.%s", objType, name, format.NewULID())
	if repo == "" {
		return base
	}
	return strings.ReplaceAll(repo, "/", "@") + "~" + base
}

func parseStagingFilename(stagingName string) (string, format.ObjectType, string, bool) {
	var repo string
	restName := stagingName
	if encodedRepo, after, ok := strings.Cut(stagingName, "~"); ok && encodedRepo != "" {
		repo = strings.ReplaceAll(encodedRepo, "@", "/")
		if err := format.ValidateRepoName(repo); err != nil {
			return "", "", "", false
		}
		restName = after
	}
	typeStr, rest, ok := strings.Cut(restName, "-")
	if !ok || typeStr == "" {
		return "", "", "", false
	}
	objType, err := format.ParseObjectType(typeStr)
	if err != nil {
		return "", "", "", false
	}
	name, _, ok := strings.Cut(rest, ".")
	if !ok || name == "" {
		return "", "", "", false
	}
	return repo, objType, name, true
}

type fenceCheckResult struct {
	parsedMeta     []MetaSnapshotEntry
	localSeq       uint64
	remoteMaxSeq   uint64
	writerID       string
	metaDirMissing bool
}

func checkRemoteMetaFence(ctx context.Context, st *store.Store, metaRemote remote.RemoteStore) (fenceCheckResult, error) {
	return checkRemoteMetaFenceWithOpts(ctx, st, metaRemote, false)
}

type remoteMetaHeaderState int

const (
	metaHeaderValid remoteMetaHeaderState = iota
	metaHeaderPartial
	metaHeaderUnsupported
)

func readRemoteMetaHeader(ctx context.Context, metaRemote remote.RemoteStore, e MetaSnapshotEntry) (format.RMETHeader, remoteMetaHeaderState, error) {
	if e.Size >= 0 && e.Size < int64(format.RMETHeaderSize) {
		return format.RMETHeader{}, metaHeaderPartial, nil
	}
	rc, err := metaRemote.GetRange(ctx, "/meta/"+e.Name, 0, int64(format.RMETHeaderSize-1))
	if err != nil {
		if ctx.Err() != nil {
			return format.RMETHeader{}, 0, ctx.Err()
		}
		if errors.Is(err, remote.ErrRangeUnsatisfiable) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return format.RMETHeader{}, metaHeaderPartial, nil
		}
		return format.RMETHeader{}, 0, fmt.Errorf("read catalog backup %s: %w", e.Name, err)
	}
	var raw [format.RMETHeaderSize]byte
	_, rerr := io.ReadFull(rc, raw[:])
	_ = rc.Close()
	if rerr != nil {
		if ctx.Err() != nil {
			return format.RMETHeader{}, 0, ctx.Err()
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			return format.RMETHeader{}, metaHeaderPartial, nil
		}
		return format.RMETHeader{}, 0, fmt.Errorf("read catalog backup header %s: %w", e.Name, rerr)
	}
	hdr, herr := format.DecodeRMETHeader(raw[:])
	if herr != nil {
		if errors.Is(herr, format.ErrInvalidRMETMagic) {
			return format.RMETHeader{}, metaHeaderPartial, nil
		}
		return format.RMETHeader{}, metaHeaderUnsupported, nil
	}
	return hdr, metaHeaderValid, nil
}

// checkRemoteMetaFenceWithOpts lists /meta, enforces single-writer sequence and writer_id fencing,
// and recovers an interrupted in-flight publish owned by this writer. Transport/context errors are
// returned without wrapping ErrSplitBrainFence so callers can retry safely.
func checkRemoteMetaFenceWithOpts(ctx context.Context, st *store.Store, metaRemote remote.RemoteStore, allowSameSeqOwnerMismatch bool) (fenceCheckResult, error) {
	localSeq, err := st.MetaSeq(ctx)
	if err != nil {
		return fenceCheckResult{}, err
	}
	inflightSeq, err := st.InflightMetaSeq(ctx)
	if err != nil {
		return fenceCheckResult{}, err
	}
	writerID, err := st.WriterID(ctx)
	if err != nil {
		return fenceCheckResult{}, err
	}

	entries, err := metaRemote.List(ctx, "/meta")
	if errors.Is(err, remote.ErrNotFound) {
		return fenceCheckResult{localSeq: localSeq, writerID: writerID, metaDirMissing: true}, nil
	}
	if err != nil {
		return fenceCheckResult{}, fmt.Errorf("list catalog backups: %w", err)
	}
	parsed := ParseMetaEntries(entries)
	if len(parsed) == 0 {
		return fenceCheckResult{localSeq: localSeq, writerID: writerID}, nil
	}

	remoteMaxSeq := parsed[len(parsed)-1].Seq
	if remoteMaxSeq < localSeq {
		return fenceCheckResult{
			parsedMeta:   parsed,
			localSeq:     localSeq,
			remoteMaxSeq: remoteMaxSeq,
			writerID:     writerID,
		}, nil
	}

	if remoteMaxSeq == localSeq {
		if localSeq > 0 && !allowSameSeqOwnerMismatch {
			for _, e := range parsed {
				if e.Seq != remoteMaxSeq {
					continue
				}
				hdr, state, err := readRemoteMetaHeader(ctx, metaRemote, e)
				if err != nil {
					return fenceCheckResult{}, err
				}
				switch state {
				case metaHeaderPartial:
					return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d and its catalog backup %s has a corrupt or truncated header", ErrSplitBrainFence, remoteMaxSeq, e.Name)
				case metaHeaderUnsupported:
					return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d and its catalog backup %s has an unsupported format", ErrSplitBrainFence, remoteMaxSeq, e.Name)
				case metaHeaderValid:
					if hdr.WriterID != writerID || hdr.MetaSeq != remoteMaxSeq {
						return fenceCheckResult{}, fmt.Errorf("%w: the catalog backup at sequence %d (%s) does not carry this writer's ID and sequence", ErrSplitBrainFence, remoteMaxSeq, e.Name)
					}
				}
			}
		}
		return fenceCheckResult{
			parsedMeta:   parsed,
			localSeq:     localSeq,
			remoteMaxSeq: remoteMaxSeq,
			writerID:     writerID,
		}, nil
	}

	if inflightSeq != remoteMaxSeq {
		return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d, this catalog is at %d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
	}

	matched := 0
	var brokenNames []string
	for _, e := range parsed {
		if e.Seq != remoteMaxSeq {
			continue
		}
		hdr, state, err := readRemoteMetaHeader(ctx, metaRemote, e)
		if err != nil {
			return fenceCheckResult{}, err
		}
		switch state {
		case metaHeaderPartial:
			brokenNames = append(brokenNames, e.Name)
		case metaHeaderUnsupported:
			return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d, this catalog is at %d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
		case metaHeaderValid:
			if hdr.WriterID != writerID || hdr.MetaSeq != remoteMaxSeq {
				return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d, this catalog is at %d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
			}
			matched++
		}
	}
	if matched == 0 && len(brokenNames) == 0 {
		return fenceCheckResult{}, fmt.Errorf("%w: catalog remote is at sequence %d, this catalog is at %d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
	}

	if len(brokenNames) > 0 {
		brokenSet := make(map[string]struct{}, len(brokenNames))
		for _, name := range brokenNames {
			if delErr := metaRemote.Delete(ctx, "/meta/"+name); delErr != nil {
				return fenceCheckResult{}, fmt.Errorf("remove partly uploaded catalog backup %s: %w", name, delErr)
			}
			brokenSet[name] = struct{}{}
		}
		filtered := make([]MetaSnapshotEntry, 0, len(parsed))
		for _, e := range parsed {
			if _, drop := brokenSet[e.Name]; !drop {
				filtered = append(filtered, e)
			}
		}
		parsed = filtered
	}

	if err := st.AdvanceMetaSeq(ctx, remoteMaxSeq); err != nil {
		return fenceCheckResult{}, err
	}
	effectiveRemoteMax := uint64(0)
	if len(parsed) > 0 {
		effectiveRemoteMax = parsed[len(parsed)-1].Seq
	}
	return fenceCheckResult{
		parsedMeta:   parsed,
		localSeq:     remoteMaxSeq,
		remoteMaxSeq: effectiveRemoteMax,
		writerID:     writerID,
	}, nil
}

type restoredMetaSnapshot struct {
	MaxSeenSeq uint64
	BadNames   []string
}

// ErrNoCatalogBackup indicates the catalog remote holds no catalog backup to restore from.
var ErrNoCatalogBackup = errors.New("no catalog backup found on the catalog remote")

func restoreLatestMetaSnapshot(
	ctx context.Context,
	metaRemote remote.RemoteStore,
	tmpDir string,
	destDBPath string,
	metaKey []byte,
	logger *slog.Logger,
) (restoredMetaSnapshot, error) {
	entries, err := metaRemote.List(ctx, "/meta")
	if errors.Is(err, remote.ErrNotFound) {
		return restoredMetaSnapshot{}, ErrNoCatalogBackup
	}
	if err != nil {
		return restoredMetaSnapshot{}, fmt.Errorf("list catalog backups: %w", err)
	}
	parsed := ParseMetaEntries(entries)
	if len(parsed) == 0 {
		return restoredMetaSnapshot{}, ErrNoCatalogBackup
	}

	res := restoredMetaSnapshot{
		MaxSeenSeq: parsed[len(parsed)-1].Seq,
	}
	for _, cand := range slices.Backward(parsed) {
		if ctx.Err() != nil {
			return restoredMetaSnapshot{}, ctx.Err()
		}

		tmpMeta := filepath.Join(tmpDir, "restore-"+format.NewULID()+"-"+cand.Name)
		if err := downloadToFile(ctx, metaRemote, "/meta/"+cand.Name, tmpMeta); err != nil {
			_ = os.Remove(tmpMeta)
			if ctx.Err() != nil {
				return restoredMetaSnapshot{}, ctx.Err()
			}
			logger.Warn("catalog backup download failed", "file", cand.Name, "error", err)
			continue
		}
		_, err := store.ImportSnapshot(ctx, tmpMeta, cand.Name, destDBPath, metaKey)
		_ = os.Remove(tmpMeta)
		if err != nil {
			if ctx.Err() != nil {
				return restoredMetaSnapshot{}, ctx.Err()
			}
			if errors.Is(err, store.ErrKeyRequired) || errors.Is(err, store.ErrUnencryptedSnapshot) {
				return restoredMetaSnapshot{}, fmt.Errorf("%s: %w", cand.Name, err)
			}
			logger.Warn("catalog backup unreadable", "file", cand.Name, "error", err)
			res.BadNames = append(res.BadNames, cand.Name)
			continue
		}
		logger.Info("catalog backup loaded", "file", cand.Name, "catalog_backup_sequence", cand.Seq)
		if len(res.BadNames) > 0 {
			logger.Warn("older catalog backup used", "reason", "newer catalog backups are unreadable, so objects deleted after this one reappear", "unreadable_files", strings.Join(res.BadNames, ","))
		}
		return res, nil
	}
	return restoredMetaSnapshot{}, errors.New("no catalog backup on the catalog remote could be restored")
}

func stagingDigestMatches(filePath string, expected [32]byte) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	var got [32]byte
	h.Sum(got[:0])
	return got == expected
}

// HydrateMissingPinnedMetaBestEffort links any locally staged pinned metadata into meta/ and
// attempts to fetch missing REMOTE pinned metadata from dataRemote. Remote transport/timeout errors
// are returned via (unhydrated, firstRemoteErr, nil) instead of aborting startup; local SQLite,
// filesystem, integrity, or context.Canceled errors return a non-nil err.
func HydrateMissingPinnedMetaBestEffort(
	ctx context.Context,
	st *store.Store,
	dataRemote remote.RemoteStore,
	logger *slog.Logger,
) (unhydrated int, firstRemoteErr error, err error) {
	if logger == nil {
		logger = slog.Default()
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return 0, nil, ctx.Err()
	}
	// Detach the local SQLite query from remote probe deadlines so local staging->meta links
	// still run even if a preceding data-remote probe already timed out.
	pinned, err := st.ActivePinnedObjects(context.WithoutCancel(ctx))
	if err != nil {
		return 0, nil, fmt.Errorf("list pinned objects: %w", err)
	}
	var missingRemote []store.ObjectRecord
	for _, rec := range pinned {
		metaPath := st.MetaPath(rec.Repo, rec.Type, rec.SHA256)
		if _, statErr := os.Stat(metaPath); statErr == nil {
			continue
		}
		if rec.StagingName != "" {
			stagingPath := st.StagingPath(rec.StagingName)
			if _, serr := os.Stat(stagingPath); serr == nil {
				_ = linkMetaFile(stagingPath, metaPath)
				continue
			}
		}
		if rec.SyncState != "REMOTE" || rec.SegID == "" {
			continue
		}
		missingRemote = append(missingRemote, rec)
	}
	hydrated := 0
	for start := 0; start < len(missingRemote); {
		if errors.Is(ctx.Err(), context.Canceled) {
			return unhydrated, firstRemoteErr, ctx.Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if firstRemoteErr == nil {
				firstRemoteErr = ctx.Err()
			}
			remaining := len(missingRemote) - hydrated
			logger.Warn("pinned object fetch deferred", "pinned_objects_missing", remaining, "error", ctx.Err())
			return remaining, firstRemoteErr, nil
		}

		segID := missingRemote[start].SegID
		end := start + 1
		for end < len(missingRemote) && missingRemote[end].SegID == segID {
			end++
		}
		group := missingRemote[start:end]
		start = end

		_, ferr := FetchSegmentObjects(ctx, dataRemote, segID, group, SegmentFetchOptions{}, func(rec store.ObjectRecord, payload io.Reader) error {
			metaPath := st.MetaPath(rec.Repo, rec.Type, rec.SHA256)
			if err := writeAtomicPayloadFile(metaPath, payload); err != nil {
				return err
			}
			hydrated++
			logger.Debug("pinned object fetched", "repo", rec.Repo, "type", string(rec.Type), "name", rec.Name)
			return nil
		})
		if ferr != nil {
			if errors.Is(ferr, context.Canceled) {
				return unhydrated, firstRemoteErr, ferr
			}
			if errors.Is(ferr, errRemoteRead) || errors.Is(ferr, context.DeadlineExceeded) {
				if firstRemoteErr == nil {
					firstRemoteErr = ferr
				}
				remaining := len(missingRemote) - hydrated
				logger.Warn("pinned object fetch deferred", "segment", segID, "pinned_objects_missing", remaining, "error", ferr)
				return remaining, firstRemoteErr, nil
			}
			return unhydrated, firstRemoteErr, fmt.Errorf("fetch pinned objects from segment %s: %w", segID, ferr)
		}
	}
	return 0, nil, nil
}

type remoteReadErrReader struct {
	r io.Reader
}

func (rr remoteReadErrReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && err != io.EOF {
		return n, fmt.Errorf("%w: %w", errRemoteRead, err)
	}
	return n, err
}

func writeAtomicPayloadFile(destPath string, payload io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(destPath), ".tmp-"+format.NewULID())
	defer func() { _ = os.Remove(tmpPath) }()

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	bufPtr := getIOBuf()
	_, copyErr := io.CopyBuffer(f, payload, *bufPtr)
	putIOBuf(bufPtr)
	if copyErr != nil {
		_ = f.Close()
		return copyErr
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, destPath)
}

// BootstrapConfig configures cold disaster recovery from remote meta-{seq} snapshots.
type BootstrapConfig struct {
	DataDir    string
	DataRemote remote.RemoteStore
	MetaRemote remote.RemoteStore
	MetaKey    []byte
	Logger     *slog.Logger
}

// Bootstrap rebuilds an empty or wiped dataDir from the highest valid remote meta-{seq} snapshot,
// replays any newer tail .seg files, rotates writer_id, and publishes meta-(max_seen+1).
// Local meta/ files hydrate lazily on serve startup, in the background, or on read.
func Bootstrap(ctx context.Context, cfg BootstrapConfig) (BootstrapReport, error) {
	if cfg.DataDir == "" || cfg.DataRemote == nil {
		return BootstrapReport{}, errors.New("bootstrap needs a data directory and a data remote")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return BootstrapReport{}, fmt.Errorf("catalog backup key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return BootstrapReport{}, err
	}
	defer func() { _ = lock.Release() }()

	if err := store.EnsureLayout(cfg.DataDir); err != nil {
		return BootstrapReport{}, err
	}

	tmpDir := filepath.Join(cfg.DataDir, "tmp")
	stagedDB := filepath.Join(tmpDir, "boot-restore-"+format.NewULID()+".db")
	defer func() { _ = os.Remove(stagedDB) }()

	// Download and verify a valid snapshot and pre-flight both remotes BEFORE wiping local state.
	restoredMeta, err := restoreLatestMetaSnapshot(ctx, metaRemote, tmpDir, stagedDB, cfg.MetaKey, logger)
	if err != nil {
		return BootstrapReport{}, err
	}
	if _, err := cfg.DataRemote.List(ctx, "/segments"); err != nil && !errors.Is(err, remote.ErrNotFound) {
		return BootstrapReport{}, fmt.Errorf("list segments on the data remote: %w", err)
	}
	if err := metaRemote.EnsureDirs(ctx, "meta"); err != nil {
		return BootstrapReport{}, fmt.Errorf("prepare catalog remote: %w", err)
	}

	clearDirFiles(filepath.Join(cfg.DataDir, "meta"))
	clearDirFiles(filepath.Join(cfg.DataDir, "staging"))
	clearDirFiles(filepath.Join(cfg.DataDir, "cache"))

	dbPath := store.CatalogPath(cfg.DataDir)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	if err := os.Rename(stagedDB, dbPath); err != nil {
		return BootstrapReport{}, fmt.Errorf("install restored catalog: %w", err)
	}
	purgeTempFiles(tmpDir, false)
	maxSeenSeq := restoredMeta.MaxSeenSeq
	badMetaName := restoredMeta.BadNames

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return BootstrapReport{}, err
	}
	defer func() { _ = st.Close() }()

	if purged, err := st.PurgeUnuploadedOnBootstrap(ctx); err != nil {
		return BootstrapReport{}, fmt.Errorf("drop staged objects that were never flushed: %w", err)
	} else if purged > 0 {
		logger.Warn("unflushed objects dropped", "objects", purged)
	}

	// Replay any tail .seg files not yet indexed in the restored snapshot.
	segmentsWithWarnings, err := replayTailSegments(ctx, st, cfg.DataRemote, logger)
	if err != nil {
		return BootstrapReport{}, fmt.Errorf("add segments newer than the catalog backup: %w", err)
	}

	// Rotate writer_id and publish meta-(maxSeenSeq+1) to fence any stale zombie writer.
	if _, err := st.RotateWriterID(ctx); err != nil {
		return BootstrapReport{}, err
	}
	if err := st.AdvanceMetaSeq(ctx, maxSeenSeq); err != nil {
		return BootstrapReport{}, err
	}

	// The flusher here only publishes a catalog backup, which uses neither budget.
	sb := NewStagingBudget(0, 0)
	cm, err := NewCacheManager(st, 0, sb)
	if err != nil {
		return BootstrapReport{}, err
	}
	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: cfg.DataRemote,
		MetaRemote: metaRemote,
		Cache:      cm,
		Staging:    sb,
		MetaKey:    cfg.MetaKey,
		Logger:     logger,
	})
	if err != nil {
		return BootstrapReport{}, err
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaTakeover(ctx); err != nil {
		return BootstrapReport{}, fmt.Errorf("publish catalog backup: %w", err)
	}

	// Clean up any corrupt trailing snapshots identified during fallback.
	for _, bad := range badMetaName {
		_ = metaRemote.Delete(ctx, "/meta/"+bad)
	}
	return readBootstrapReport(ctx, st, segmentsWithWarnings)
}

// BootstrapReport summarizes a data directory rebuilt from the remotes.
// SegmentsWithWarnings counts segments that were corrupt or truncated partway
// and were used only up to the damage.
type BootstrapReport struct {
	Segments              int    `json:"segments"`
	SegmentsWithWarnings  int    `json:"segments_with_warnings"`
	CatalogBackupSequence uint64 `json:"catalog_backup_sequence"`
}

// readBootstrapReport runs after the rebuild has been published, so it does
// not honour cancellation: an interrupt at that point must not report a
// finished rebuild as failed.
func readBootstrapReport(ctx context.Context, st *store.Store, segmentsWithWarnings int) (BootstrapReport, error) {
	ctx = context.WithoutCancel(ctx)
	segments, err := st.ActiveSegments(ctx)
	if err != nil {
		return BootstrapReport{}, err
	}
	sequence, err := st.MetaSeq(ctx)
	if err != nil {
		return BootstrapReport{}, err
	}
	return BootstrapReport{Segments: len(segments), SegmentsWithWarnings: segmentsWithWarnings, CatalogBackupSequence: sequence}, nil
}

func downloadToFile(ctx context.Context, r remote.RemoteStore, remotePath, dstPath string) error {
	rc, _, err := r.GetStream(ctx, remotePath)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	bufPtr := getIOBuf()
	_, err = io.CopyBuffer(f, rc, *bufPtr)
	putIOBuf(bufPtr)
	if err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// replayTailSegments adds the segments newer than the catalog knows and
// reports how many of them could only be read partway.
func replayTailSegments(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, logger *slog.Logger) (segmentsWithWarnings int, err error) {
	entries, err := dataRemote.List(ctx, "/segments")
	if errors.Is(err, remote.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("list segments on the data remote: %w", err)
	}
	known, err := st.KnownSegmentIDs(ctx)
	if err != nil {
		return 0, err
	}

	var tailSegs []string
	var maxKnownID string
	for id := range known {
		if id > maxKnownID {
			maxKnownID = id
		}
	}
	for _, ent := range entries {
		segID, ok := strings.CutSuffix(ent.Name, ".seg")
		if !ok {
			continue
		}
		if _, ok := known[segID]; ok {
			continue
		}
		if _, err := format.ParseULIDTime(segID); err != nil {
			continue
		}
		if segID > maxKnownID {
			tailSegs = append(tailSegs, segID)
		}
	}
	slices.Sort(tailSegs)

	for _, segID := range tailSegs {
		warn, err := scanAndApplySegment(ctx, st, dataRemote, segID, false, logger)
		if err != nil {
			return segmentsWithWarnings, err
		}
		if warn != nil {
			segmentsWithWarnings++
			logger.Warn("segment partly read", "segment", segID, "error", warn)
		}
	}
	return segmentsWithWarnings, nil
}

// RebuildFromSegments performs catastrophic recovery by scanning raw 48-byte RSEG headers across all remote .seg files.
func RebuildFromSegments(ctx context.Context, cfg BootstrapConfig) (BootstrapReport, error) {
	if cfg.DataDir == "" || cfg.DataRemote == nil {
		return BootstrapReport{}, errors.New("bootstrap needs a data directory and a data remote")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return BootstrapReport{}, fmt.Errorf("catalog backup key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("tombstones unavailable", "reason", "a rebuild from segments reads no catalog backup, so deleted objects reappear")

	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return BootstrapReport{}, err
	}
	defer func() { _ = lock.Release() }()

	// Pre-flight remote endpoints before wiping any existing local state.
	entries, err := cfg.DataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return BootstrapReport{}, fmt.Errorf("list segments on the data remote: %w", err)
	}
	if err := metaRemote.EnsureDirs(ctx, "meta"); err != nil {
		return BootstrapReport{}, fmt.Errorf("prepare catalog remote: %w", err)
	}
	metaEntries, err := metaRemote.List(ctx, "/meta")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return BootstrapReport{}, fmt.Errorf("list catalog backups: %w", err)
	}

	if err := store.EnsureLayout(cfg.DataDir); err != nil {
		return BootstrapReport{}, err
	}
	clearDirFiles(filepath.Join(cfg.DataDir, "meta"))
	clearDirFiles(filepath.Join(cfg.DataDir, "staging"))
	clearDirFiles(filepath.Join(cfg.DataDir, "cache"))
	// Reset meta.db for clean catastrophic rebuild.
	dbPath := store.CatalogPath(cfg.DataDir)
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return BootstrapReport{}, err
	}
	defer func() { _ = st.Close() }()

	segIDs := sortedRemoteSegmentIDs(entries, logger)

	segmentsWithWarnings := 0
	for _, segID := range segIDs {
		warn, err := scanAndApplySegment(ctx, st, cfg.DataRemote, segID, true, logger)
		if err != nil {
			return BootstrapReport{}, err
		}
		if warn != nil {
			segmentsWithWarnings++
			logger.Warn("segment partly read", "segment", segID, "error", warn)
		}
	}

	// Ensure meta_seq stays ahead of any surviving remote meta-* entries.
	var maxRemoteSeq uint64
	if parsed := ParseMetaEntries(metaEntries); len(parsed) > 0 {
		maxRemoteSeq = parsed[len(parsed)-1].Seq
	}
	if _, err := st.RotateWriterID(ctx); err != nil {
		return BootstrapReport{}, err
	}
	if err := st.AdvanceMetaSeq(ctx, maxRemoteSeq); err != nil {
		return BootstrapReport{}, err
	}

	// The flusher here only publishes a catalog backup, which uses neither budget.
	sb := NewStagingBudget(0, 0)
	cm, err := NewCacheManager(st, 0, sb)
	if err != nil {
		return BootstrapReport{}, err
	}
	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: cfg.DataRemote,
		MetaRemote: metaRemote,
		Cache:      cm,
		Staging:    sb,
		MetaKey:    cfg.MetaKey,
		Logger:     logger,
	})
	if err != nil {
		return BootstrapReport{}, err
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaTakeover(ctx); err != nil {
		return BootstrapReport{}, fmt.Errorf("publish catalog backup: %w", err)
	}
	return readBootstrapReport(ctx, st, segmentsWithWarnings)
}

func scanAndApplySegment(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, segID string, writePinnedMeta bool, logger *slog.Logger) (warn error, err error) {
	ts, err := format.ParseULIDTime(segID)
	if err != nil {
		return nil, fmt.Errorf("segment %s: %w", segID, err)
	}

	var items []store.RecoveredSegmentObject
	scanStats, err := ScanSegment(ctx, dataRemote, segID, SegmentScanOptions{StopOnCorrupt: true}, func(rec SegmentRecord, payload io.Reader) error {
		if writePinnedMeta && format.IsPinnedMetadata(rec.Type) {
			metaPath := st.MetaPath(rec.Repo, rec.Type, rec.SHA256)
			if werr := writeAtomicPayloadFile(metaPath, payload); werr != nil {
				return werr
			}
		} else {
			if derr := drainPayload(payload); derr != nil {
				return derr
			}
		}
		items = append(items, store.RecoveredSegmentObject{
			Repo:          rec.Repo,
			Type:          rec.Type,
			Name:          rec.Name,
			Size:          rec.Size,
			SHA256:        rec.SHA256,
			PayloadOffset: rec.PayloadOffset,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(items) > 0 {
		if err := st.ApplyRecoveredSegment(ctx, segID, scanStats.ValidBytes, ts.Unix(), items); err != nil {
			return nil, fmt.Errorf("record segment %s in the catalog: %w", segID, err)
		}
		logger.Info("segment added", "segment", segID, "objects", len(items), "bytes", scanStats.ValidBytes)
	}
	return scanStats.Warning, nil
}
