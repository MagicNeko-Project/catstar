package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

var errRemoteRead = errors.New("remote data read failed")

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
	if err := hydrateMissingPinnedMeta(ctx, st, dataRemote, logger); err != nil {
		return fmt.Errorf("hydrate pinned metadata: %w", err)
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
		return fmt.Errorf("revert flushing objects: %w", err)
	}
	if reverted > 0 {
		logger.Info("reverted interrupted FLUSHING objects to STAGED", "count", reverted)
	}

	if err := reconcileOrphanStagingFiles(ctx, st, cacheMgr, logger); err != nil {
		return fmt.Errorf("reconcile staging files: %w", err)
	}

	stagedBytes, err := st.StagedAndFlushingDataBytes(ctx)
	if err != nil {
		return fmt.Errorf("compute staged data bytes: %w", err)
	}
	staging.SetUsed(stagedBytes)

	if _, err := checkRemoteMetaFence(ctx, st, metaRemote); err != nil {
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
				return fmt.Errorf("lookup unreferenced staging file %s: %w", name, lerr)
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
		logger.Debug("removing unreferenced staging file", "file", name)
		_ = os.Remove(stagingPath)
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
	if tilde := strings.IndexByte(stagingName, '~'); tilde > 0 {
		repo = strings.ReplaceAll(stagingName[:tilde], "@", "/")
		if err := format.ValidateRepoName(repo); err != nil {
			return "", "", "", false
		}
		restName = stagingName[tilde+1:]
	}
	dash := strings.IndexByte(restName, '-')
	if dash <= 0 {
		return "", "", "", false
	}
	objType, err := format.ParseObjectType(restName[:dash])
	if err != nil {
		return "", "", "", false
	}
	rest := restName[dash+1:]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return "", "", "", false
	}
	return repo, objType, rest[:dot], true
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
		return format.RMETHeader{}, 0, fmt.Errorf("read remote snapshot %s: %w", e.Name, err)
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
		return format.RMETHeader{}, 0, fmt.Errorf("read snapshot header %s: %w", e.Name, rerr)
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
		return fenceCheckResult{}, fmt.Errorf("fence check list /meta/: %w", err)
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
					return fenceCheckResult{}, fmt.Errorf("%w: remote=%d corrupt or truncated header on %s (verify single-writer isolation, then run 'segproxy bootstrap' to recover)", ErrSplitBrainFence, remoteMaxSeq, e.Name)
				case metaHeaderUnsupported:
					return fenceCheckResult{}, fmt.Errorf("%w: remote=%d unsupported header on %s", ErrSplitBrainFence, remoteMaxSeq, e.Name)
				case metaHeaderValid:
					if hdr.WriterID != writerID || hdr.MetaSeq != remoteMaxSeq {
						return fenceCheckResult{}, fmt.Errorf("%w: remote=%d writer mismatch on %s", ErrSplitBrainFence, remoteMaxSeq, e.Name)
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
		return fenceCheckResult{}, fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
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
			return fenceCheckResult{}, fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
		case metaHeaderValid:
			if hdr.WriterID != writerID || hdr.MetaSeq != remoteMaxSeq {
				return fenceCheckResult{}, fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
			}
			matched++
		}
	}
	if matched == 0 && len(brokenNames) == 0 {
		return fenceCheckResult{}, fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
	}

	if len(brokenNames) > 0 {
		brokenSet := make(map[string]struct{}, len(brokenNames))
		for _, name := range brokenNames {
			if delErr := metaRemote.Delete(ctx, "/meta/"+name); delErr != nil {
				return fenceCheckResult{}, fmt.Errorf("delete partial inflight snapshot %s: %w", name, delErr)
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

func restoreLatestMetaSnapshot(
	ctx context.Context,
	metaRemote remote.RemoteStore,
	tmpDir string,
	destDBPath string,
	metaKey []byte,
	logger *slog.Logger,
) (restoredMetaSnapshot, error) {
	entries, err := metaRemote.List(ctx, "/meta")
	if err != nil {
		return restoredMetaSnapshot{}, fmt.Errorf("list remote /meta/: %w", err)
	}
	parsed := ParseMetaEntries(entries)
	if len(parsed) == 0 {
		return restoredMetaSnapshot{}, errors.New("no remote meta snapshots found")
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
			logger.Warn("failed to download meta snapshot candidate", "file", cand.Name, "err", err)
			continue
		}
		_, err := store.ImportSnapshot(ctx, tmpMeta, cand.Name, destDBPath, metaKey)
		_ = os.Remove(tmpMeta)
		if err != nil {
			if ctx.Err() != nil {
				return restoredMetaSnapshot{}, ctx.Err()
			}
			if errors.Is(err, store.ErrKeyRequired) || errors.Is(err, store.ErrUnencryptedSnapshot) {
				return restoredMetaSnapshot{}, fmt.Errorf("snapshot %s: %w", cand.Name, err)
			}
			logger.Warn("corrupt or unreadable meta snapshot; falling back", "file", cand.Name, "err", err)
			res.BadNames = append(res.BadNames, cand.Name)
			continue
		}
		logger.Info("restored meta.db from snapshot", "file", cand.Name, "seq", cand.Seq)
		if len(res.BadNames) > 0 {
			logger.Warn("fell back to an older metadata snapshot; deletions recorded only in corrupt trailing snapshot(s) may reappear", "corrupt_snapshots", res.BadNames)
		}
		return res, nil
	}
	return restoredMetaSnapshot{}, errors.New("no valid meta snapshot could be restored")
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

func hydrateMissingPinnedMeta(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	pinned, err := st.ActivePinnedObjects(ctx)
	if err != nil {
		return err
	}
	for _, rec := range pinned {
		metaPath := st.MetaPath(rec.Repo, rec.Type, rec.SHA256)
		if _, err := os.Stat(metaPath); err == nil {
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
		if err := fetchAndVerifyToPath(ctx, dataRemote, rec, metaPath); err != nil {
			return fmt.Errorf("hydrate %s/%s from %s: %w", rec.Type, rec.Name, rec.SegID, err)
		}
		logger.Debug("hydrated pinned metadata object", "type", rec.Type, "name", rec.Name)
	}
	return nil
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
		return 0, nil, err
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
	for i, rec := range missingRemote {
		if errors.Is(ctx.Err(), context.Canceled) {
			return unhydrated, firstRemoteErr, ctx.Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if firstRemoteErr == nil {
				firstRemoteErr = ctx.Err()
			}
			unhydrated += len(missingRemote) - i
			logger.Warn("deferred pinned metadata hydration after data-remote probe deadline",
				"remaining", len(missingRemote)-i, "err", ctx.Err())
			return unhydrated, firstRemoteErr, nil
		}
		metaPath := st.MetaPath(rec.Repo, rec.Type, rec.SHA256)
		if ferr := fetchAndVerifyToPath(ctx, dataRemote, rec, metaPath); ferr != nil {
			if errors.Is(ferr, context.Canceled) {
				return unhydrated, firstRemoteErr, ferr
			}
			if errors.Is(ferr, errRemoteRead) || errors.Is(ferr, context.DeadlineExceeded) {
				if firstRemoteErr == nil {
					firstRemoteErr = ferr
				}
				unhydrated += len(missingRemote) - i
				logger.Warn("deferred pinned metadata hydration during data-remote outage",
					"remaining", len(missingRemote)-i, "err", ferr)
				return unhydrated, firstRemoteErr, nil
			}
			return unhydrated, firstRemoteErr, fmt.Errorf("hydrate %s/%s from %s: %w", rec.Type, rec.Name, rec.SegID, ferr)
		}
		logger.Debug("hydrated pinned metadata object", "type", rec.Type, "name", rec.Name)
	}
	return 0, nil, nil
}

func fetchAndVerifyToPath(ctx context.Context, dataRemote remote.RemoteStore, rec store.ObjectRecord, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(destPath), ".tmp-"+format.NewULID())
	defer func() { _ = os.Remove(tmpPath) }()

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	if rec.Size == 0 {
		if sha256.Sum256(nil) != rec.SHA256 {
			_ = f.Close()
			return errors.New("zero-byte digest mismatch")
		}
	} else {
		rc, err := dataRemote.GetRange(ctx, "/segments/"+rec.SegID+".seg", rec.PayloadOffset, rec.PayloadOffset+rec.Size-1)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("%w: %w", errRemoteRead, err)
		}
		err = copyAndVerifyPayload(f, rc, uint64(rec.Size), rec.SHA256)
		_ = rc.Close()
		if err != nil {
			_ = f.Close()
			return err
		}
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
	DiskCap    int64
	StagingCap int64
	Logger     *slog.Logger
}

// Bootstrap rebuilds an empty or wiped dataDir from the highest valid remote meta-{seq} snapshot,
// replays any newer tail .seg files, rotates writer_id, publishes meta-(max_seen+1), and hydrates meta/.
func Bootstrap(ctx context.Context, cfg BootstrapConfig) error {
	if cfg.DataDir == "" || cfg.DataRemote == nil {
		return errors.New("BootstrapConfig missing DataDir or DataRemote")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return fmt.Errorf("meta key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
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
		return err
	}
	defer func() { _ = lock.Release() }()

	if err := store.EnsureLayout(cfg.DataDir); err != nil {
		return err
	}

	tmpDir := filepath.Join(cfg.DataDir, "tmp")
	stagedDB := filepath.Join(tmpDir, "boot-restore-"+format.NewULID()+".db")
	defer func() { _ = os.Remove(stagedDB) }()

	// Download and verify a valid snapshot and pre-flight both remotes BEFORE wiping local state.
	restoredMeta, err := restoreLatestMetaSnapshot(ctx, metaRemote, tmpDir, stagedDB, cfg.MetaKey, logger)
	if err != nil {
		return err
	}
	if _, err := cfg.DataRemote.List(ctx, "/segments"); err != nil && !errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("list remote /segments/: %w", err)
	}
	if err := metaRemote.EnsureDirs(ctx, "meta"); err != nil {
		return fmt.Errorf("ensure remote /meta/: %w", err)
	}

	clearDirFiles(filepath.Join(cfg.DataDir, "meta"))
	clearDirFiles(filepath.Join(cfg.DataDir, "staging"))
	clearDirFiles(filepath.Join(cfg.DataDir, "cache"))

	dbPath := filepath.Join(cfg.DataDir, "meta.db")
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	if err := os.Rename(stagedDB, dbPath); err != nil {
		return fmt.Errorf("install restored meta.db: %w", err)
	}
	purgeTempFiles(tmpDir, false)
	maxSeenSeq := restoredMeta.MaxSeenSeq
	badMetaName := restoredMeta.BadNames

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if purged, err := st.PurgeUnuploadedOnBootstrap(ctx); err != nil {
		return fmt.Errorf("purge unuploaded staged rows: %w", err)
	} else if purged > 0 {
		logger.Info("purged un-uploaded staged rows from restored snapshot", "count", purged)
	}

	// Replay any tail .seg files not yet indexed in the restored snapshot.
	if err := replayTailSegments(ctx, st, cfg.DataRemote, logger); err != nil {
		return fmt.Errorf("replay tail segments: %w", err)
	}

	// Rotate writer_id and publish meta-(maxSeenSeq+1) to fence any stale zombie writer.
	if _, err := st.RotateWriterID(ctx); err != nil {
		return err
	}
	if err := st.AdvanceMetaSeq(ctx, maxSeenSeq); err != nil {
		return err
	}

	if err := hydrateMissingPinnedMeta(ctx, st, cfg.DataRemote, logger); err != nil {
		return fmt.Errorf("hydrate meta/: %w", err)
	}

	sb := NewStagingBudget(cfg.StagingCap, 0)
	cm, err := NewCacheManager(st, cfg.DiskCap, sb)
	if err != nil {
		return err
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
		return err
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaTakeover(ctx); err != nil {
		return fmt.Errorf("publish post-bootstrap snapshot: %w", err)
	}

	// Clean up any corrupt trailing snapshots identified during fallback.
	for _, bad := range badMetaName {
		_ = metaRemote.Delete(ctx, "/meta/"+bad)
	}
	return nil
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

func replayTailSegments(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, logger *slog.Logger) error {
	entries, err := dataRemote.List(ctx, "/segments")
	if errors.Is(err, remote.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	known, err := st.KnownSegmentIDs(ctx)
	if err != nil {
		return err
	}

	var tailSegs []string
	var maxKnownID string
	for id := range known {
		if id > maxKnownID {
			maxKnownID = id
		}
	}
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name, ".seg") {
			continue
		}
		segID := strings.TrimSuffix(ent.Name, ".seg")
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
	sort.Strings(tailSegs)

	for _, segID := range tailSegs {
		warn, err := scanAndApplySegment(ctx, st, dataRemote, segID, false, logger)
		if err != nil {
			return fmt.Errorf("replay tail segment %s: %w", segID, err)
		}
		if warn != nil {
			logger.Warn("tail segment scan ended with warning", "seg_id", segID, "err", warn)
		} else {
			logger.Info("replayed post-snapshot tail segment", "seg_id", segID)
		}
	}
	return nil
}

// RebuildFromSegments performs catastrophic recovery by scanning raw 48-byte RSEG headers across all remote .seg files.
func RebuildFromSegments(ctx context.Context, cfg BootstrapConfig) error {
	if cfg.DataDir == "" || cfg.DataRemote == nil {
		return errors.New("RebuildFromSegments missing DataDir or DataRemote")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return fmt.Errorf("meta key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("rebuilding from raw segments cannot observe metadata tombstones; previously deleted snapshots and objects in uncompacted segments may reappear")

	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	// Pre-flight remote endpoints before wiping any existing local state.
	entries, err := cfg.DataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("list remote /segments/: %w", err)
	}
	if err := metaRemote.EnsureDirs(ctx, "meta"); err != nil {
		return fmt.Errorf("ensure remote /meta/: %w", err)
	}
	metaEntries, err := metaRemote.List(ctx, "/meta")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("list remote /meta/: %w", err)
	}

	if err := store.EnsureLayout(cfg.DataDir); err != nil {
		return err
	}
	clearDirFiles(filepath.Join(cfg.DataDir, "meta"))
	clearDirFiles(filepath.Join(cfg.DataDir, "staging"))
	clearDirFiles(filepath.Join(cfg.DataDir, "cache"))
	// Reset meta.db for clean catastrophic rebuild.
	dbPath := filepath.Join(cfg.DataDir, "meta.db")
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	var segIDs []string
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name, ".seg") {
			continue
		}
		segID := strings.TrimSuffix(ent.Name, ".seg")
		if _, err := format.ParseULIDTime(segID); err != nil {
			logger.Warn("skipping non-ULID segment file", "file", ent.Name)
			continue
		}
		segIDs = append(segIDs, segID)
	}
	sort.Strings(segIDs)

	for _, segID := range segIDs {
		warn, err := scanAndApplySegment(ctx, st, cfg.DataRemote, segID, true, logger)
		if err != nil {
			return fmt.Errorf("scan segment %s: %w", segID, err)
		}
		if warn != nil {
			logger.Warn("segment scan ended with warning", "seg_id", segID, "err", warn)
		}
	}

	// Ensure meta_seq stays ahead of any surviving remote meta-* entries.
	var maxRemoteSeq uint64
	if parsed := ParseMetaEntries(metaEntries); len(parsed) > 0 {
		maxRemoteSeq = parsed[len(parsed)-1].Seq
	}
	if _, err := st.RotateWriterID(ctx); err != nil {
		return err
	}
	if err := st.AdvanceMetaSeq(ctx, maxRemoteSeq); err != nil {
		return err
	}

	sb := NewStagingBudget(cfg.StagingCap, 0)
	cm, err := NewCacheManager(st, cfg.DiskCap, sb)
	if err != nil {
		return err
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
		return err
	}
	fl.MarkMetaDirty()
	return fl.PublishMetaTakeover(ctx)
}

func scanAndApplySegment(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, segID string, writePinnedMeta bool, logger *slog.Logger) (warn error, err error) {
	ts, err := format.ParseULIDTime(segID)
	if err != nil {
		return nil, err
	}
	rc, _, err := dataRemote.GetStream(ctx, "/segments/"+segID+".seg")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	var (
		offset   int64
		items    []store.RecoveredSegmentObject
		scanWarn error
	)

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		hdr, rerr := format.ReadRSEGHeader(rc)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			scanWarn = fmt.Errorf("truncated/corrupt RSEG header at offset %d: %w", offset, rerr)
			break
		}

		name := format.ObjectNameFromDigest(hdr.Type, hdr.SHA256)
		hdrSize := int64(hdr.HeaderSize())
		payloadOffset := offset + hdrSize

		var dst io.Writer = io.Discard
		var tmpMeta string
		var metaFile *os.File
		if writePinnedMeta && format.IsPinnedMetadata(hdr.Type) {
			metaPath := st.MetaPath(hdr.Repo, hdr.Type, hdr.SHA256)
			if merr := os.MkdirAll(filepath.Dir(metaPath), 0o750); merr != nil {
				return nil, merr
			}
			tmpMeta = filepath.Join(filepath.Dir(metaPath), ".tmp-"+format.NewULID())
			mf, ferr := os.OpenFile(tmpMeta, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if ferr != nil {
				return nil, ferr
			}
			metaFile = mf
			dst = mf
		}

		verifyErr := copyAndVerifyPayload(dst, rc, hdr.PayloadLen, hdr.SHA256)
		if metaFile != nil {
			if verifyErr == nil {
				verifyErr = metaFile.Sync()
			}
			_ = metaFile.Close()
			if verifyErr == nil {
				if rerr := os.Rename(tmpMeta, st.MetaPath(hdr.Repo, hdr.Type, hdr.SHA256)); rerr != nil {
					_ = os.Remove(tmpMeta)
					return nil, rerr
				}
			} else {
				_ = os.Remove(tmpMeta)
			}
		}

		if verifyErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			scanWarn = fmt.Errorf("corrupt/truncated payload %s/%s at offset %d: %w", hdr.Type, name, payloadOffset, verifyErr)
			break
		}

		items = append(items, store.RecoveredSegmentObject{
			Repo:          hdr.Repo,
			Type:          hdr.Type,
			Name:          name,
			Size:          int64(hdr.PayloadLen),
			SHA256:        hdr.SHA256,
			PayloadOffset: payloadOffset,
		})
		offset += hdrSize + int64(hdr.PayloadLen)
	}

	if len(items) > 0 {
		if err := st.ApplyRecoveredSegment(ctx, segID, offset, ts.Unix(), items); err != nil {
			return nil, err
		}
		logger.Info("recovered segment records", "seg_id", segID, "objects", len(items), "bytes", offset)
	}
	return scanWarn, nil
}

// VerifyConfig configures read-only remote inventory and random SHA-256 byte-range sampling.
type VerifyConfig struct {
	Store         *store.Store
	DataRemote    remote.RemoteStore
	MetaRemote    remote.RemoteStore
	MetaKey       []byte
	Pins          *ReaderPins
	SamplePercent float64
	SampleCount   int
}

// VerifyReport summarizes remote consistency and sample verification results.
type VerifyReport struct {
	ActiveSegments   int      `json:"active_segments"`
	MissingSegments  []string `json:"missing_segments,omitempty"`
	SizeMismatches   []string `json:"size_mismatches,omitempty"`
	LatestMetaFile   string   `json:"latest_meta_file,omitempty"`
	MetaVerified     bool     `json:"meta_verified"`
	MetaError        string   `json:"meta_error,omitempty"`
	SamplesAttempted int      `json:"samples_attempted"`
	SamplesFailed    []string `json:"samples_failed,omitempty"`
}

// Verify performs read-only remote inventory verification and optional SHA-256 range sampling.
func Verify(ctx context.Context, cfg VerifyConfig) (VerifyReport, error) {
	if cfg.Store == nil || cfg.DataRemote == nil {
		return VerifyReport{}, errors.New("VerifyConfig missing Store or DataRemote")
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}

	var report VerifyReport

	activeSegs, err := cfg.Store.ActiveSegments(ctx)
	if err != nil {
		return report, err
	}
	report.ActiveSegments = len(activeSegs)

	remoteSegEntries, err := cfg.DataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return report, fmt.Errorf("list remote /segments/: %w", err)
	}
	remoteByID := make(map[string]remote.RemoteEntry, len(remoteSegEntries))
	for _, e := range remoteSegEntries {
		if before, ok := strings.CutSuffix(e.Name, ".seg"); ok {
			remoteByID[before] = e
		}
	}

	for _, seg := range activeSegs {
		ent, ok := remoteByID[seg.SegID]
		if !ok {
			report.MissingSegments = append(report.MissingSegments, seg.SegID)
			continue
		}
		if ent.Size >= 0 && ent.Size != seg.TotalBytes {
			report.SizeMismatches = append(report.SizeMismatches, fmt.Sprintf("%s (local=%d remote=%d)", seg.SegID, seg.TotalBytes, ent.Size))
		}
	}

	// Verify latest remote meta snapshot readability/integrity (strictly read-only).
	metaEntries, merr := metaRemote.List(ctx, "/meta")
	if merr != nil && !errors.Is(merr, remote.ErrNotFound) {
		report.MetaError = merr.Error()
	} else if parsed := ParseMetaEntries(metaEntries); len(parsed) > 0 {
		latest := parsed[len(parsed)-1]
		report.LatestMetaFile = latest.Name
		tmpMeta := filepath.Join(cfg.Store.TmpDir(), "verify-"+format.NewULID()+"-"+latest.Name)
		tmpDB := filepath.Join(cfg.Store.TmpDir(), "verify-"+format.NewULID()+".db")
		defer func() {
			_ = os.Remove(tmpMeta)
			_ = os.Remove(tmpDB)
		}()
		if derr := downloadToFile(ctx, metaRemote, "/meta/"+latest.Name, tmpMeta); derr != nil {
			report.MetaError = derr.Error()
		} else if _, ierr := store.ImportSnapshot(ctx, tmpMeta, latest.Name, tmpDB, cfg.MetaKey); ierr != nil {
			report.MetaError = ierr.Error()
		} else {
			report.MetaVerified = true
		}
	}

	// Sample ACTIVE REMOTE objects directly from dataRemote bypassing local cache.
	if cfg.SampleCount > 0 || cfg.SamplePercent > 0 {
		objs, err := cfg.Store.ActiveRemoteObjects(ctx, nil)
		if err != nil {
			return report, err
		}
		k := cfg.SampleCount
		if cfg.SamplePercent > 0 {
			pctCount := int((float64(len(objs)) * cfg.SamplePercent) / 100.0)
			if pctCount < 1 && len(objs) > 0 {
				pctCount = 1
			}
			k = max(k, pctCount)
		}
		if k > len(objs) {
			k = len(objs)
		}
		if k > 0 {
			perm := rand.Perm(len(objs))
			for i := 0; i < k; i++ {
				obj := objs[perm[i]]
				pinnedSegID := ""
				if cfg.Pins != nil && obj.Size > 0 {
					if cfg.Pins.Acquire(obj.SegID) {
						pinnedSegID = obj.SegID
					} else {
						refreshed, ok, lerr := cfg.Store.LookupActiveObject(ctx, obj.Repo, obj.Type, obj.Name)
						if lerr != nil || !ok || refreshed.SyncState != "REMOTE" || refreshed.SegID == "" {
							continue
						}
						obj = refreshed
						if obj.Size > 0 {
							if !cfg.Pins.Acquire(obj.SegID) {
								continue
							}
							pinnedSegID = obj.SegID
						}
					}
				}
				report.SamplesAttempted++
				verr := verifyRemoteObjectRange(ctx, cfg.DataRemote, obj)
				if pinnedSegID != "" {
					cfg.Pins.Release(pinnedSegID)
				}
				if verr != nil {
					report.SamplesFailed = append(report.SamplesFailed, fmt.Sprintf("%s/%s: %v", obj.Type, obj.Name, verr))
				}
			}
		}
	}

	return report, nil
}

func verifyRemoteObjectRange(ctx context.Context, dataRemote remote.RemoteStore, obj store.ObjectRecord) error {
	if obj.Size == 0 {
		if sha256.Sum256(nil) != obj.SHA256 {
			return errors.New("zero-byte sha256 mismatch")
		}
		return nil
	}
	rc, err := dataRemote.GetRange(ctx, "/segments/"+obj.SegID+".seg", obj.PayloadOffset, obj.PayloadOffset+obj.Size-1)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return copyAndVerifyPayload(io.Discard, rc, uint64(obj.Size), obj.SHA256)
}
