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
	"sort"
	"strings"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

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
	if logger == nil {
		logger = slog.Default()
	}
	if metaRemote == nil {
		metaRemote = dataRemote
	}

	purgeTempFiles(st.TmpDir(), false)
	purgeTempFiles(st.StagingDir(), true)
	purgeTempFiles(st.CacheDir(), true)
	purgeTempFiles(st.LocksDir(), true)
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

	if err := checkStartupFence(ctx, st, metaRemote); err != nil {
		return err
	}

	if err := cacheMgr.RebuildFromDisk(); err != nil {
		return err
	}
	cacheMgr.EvictIfNeeded()

	if err := hydrateMissingPinnedMeta(ctx, st, dataRemote, logger); err != nil {
		return fmt.Errorf("hydrate pinned metadata: %w", err)
	}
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
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") || strings.Contains(name, ".tmp-") {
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
		objType, objName, parsed := parseStagingFilename(name)
		if parsed {
			rec, found, lerr := st.LookupObjectAnyState(ctx, objType, objName)
			if lerr == nil && found && rec.SyncState == "REMOTE" {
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
					metaPath := st.MetaPath(objType, objName)
					if _, serr := os.Stat(metaPath); errors.Is(serr, os.ErrNotExist) {
						_ = linkMetaFile(stagingPath, metaPath)
					}
				}
			}
		}
		logger.Debug("removing unreferenced staging file", "file", name)
		_ = os.Remove(stagingPath)
	}
	return nil
}

func parseStagingFilename(stagingName string) (format.ObjectType, string, bool) {
	dash := strings.IndexByte(stagingName, '-')
	if dash <= 0 {
		return "", "", false
	}
	objType, err := format.ParseObjectType(stagingName[:dash])
	if err != nil {
		return "", "", false
	}
	rest := stagingName[dash+1:]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return "", "", false
	}
	return objType, rest[:dot], true
}

func checkStartupFence(ctx context.Context, st *store.Store, metaRemote remote.RemoteStore) error {
	entries, err := metaRemote.List(ctx, "/meta")
	if errors.Is(err, remote.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("startup fence check list /meta/: %w", err)
	}
	parsed := ParseMetaEntries(entries)
	if len(parsed) == 0 {
		return nil
	}

	localSeq, err := st.MetaSeq(ctx)
	if err != nil {
		return err
	}
	inflightSeq, err := st.InflightMetaSeq(ctx)
	if err != nil {
		return err
	}
	writerID, err := st.WriterID(ctx)
	if err != nil {
		return err
	}

	remoteMaxSeq := parsed[len(parsed)-1].Seq
	if remoteMaxSeq <= localSeq {
		return nil
	}
	if inflightSeq == remoteMaxSeq {
		for _, e := range parsed {
			if e.Seq != remoteMaxSeq {
				continue
			}
			rc, err := metaRemote.GetRange(ctx, "/meta/"+e.Name, 0, int64(format.RMETHeaderSize-1))
			if err != nil {
				return fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
			}
			hdr, herr := store.InspectSnapshotHeader(rc)
			_ = rc.Close()
			if herr != nil || hdr.WriterID != writerID || hdr.MetaSeq != remoteMaxSeq {
				return fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
			}
		}
		return st.AdvanceMetaSeq(ctx, remoteMaxSeq)
	}
	return fmt.Errorf("%w: remote=%d > local=%d", ErrSplitBrainFence, remoteMaxSeq, localSeq)
}

func hydrateMissingPinnedMeta(ctx context.Context, st *store.Store, dataRemote remote.RemoteStore, logger *slog.Logger) error {
	pinned, err := st.ActivePinnedObjects(ctx)
	if err != nil {
		return err
	}
	for _, rec := range pinned {
		metaPath := st.MetaPath(rec.Type, rec.Name)
		if _, err := os.Stat(metaPath); err == nil {
			continue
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
			return err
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
	purgeTempFiles(filepath.Join(cfg.DataDir, "tmp"), false)
	clearDirFiles(filepath.Join(cfg.DataDir, "meta"))
	clearDirFiles(filepath.Join(cfg.DataDir, "staging"))
	clearDirFiles(filepath.Join(cfg.DataDir, "cache"))

	entries, err := metaRemote.List(ctx, "/meta")
	if err != nil {
		return fmt.Errorf("list remote /meta/: %w", err)
	}
	parsed := ParseMetaEntries(entries)
	if len(parsed) == 0 {
		return errors.New("no remote meta snapshots found")
	}

	tmpDir := filepath.Join(cfg.DataDir, "tmp")
	dbPath := filepath.Join(cfg.DataDir, "meta.db")

	var (
		restored    bool
		maxSeenSeq  = parsed[len(parsed)-1].Seq
		badMetaName []string
	)
	for i := len(parsed) - 1; i >= 0; i-- {
		cand := parsed[i]
		tmpMeta := filepath.Join(tmpDir, "boot-"+format.NewULID()+"-"+cand.Name)
		if err := downloadToFile(ctx, metaRemote, "/meta/"+cand.Name, tmpMeta); err != nil {
			_ = os.Remove(tmpMeta)
			logger.Warn("failed to download meta snapshot candidate", "file", cand.Name, "err", err)
			continue
		}
		_, err := store.ImportSnapshot(ctx, tmpMeta, cand.Name, dbPath, cfg.MetaKey)
		_ = os.Remove(tmpMeta)
		if err != nil {
			logger.Warn("corrupt or unreadable meta snapshot; falling back", "file", cand.Name, "err", err)
			badMetaName = append(badMetaName, cand.Name)
			continue
		}
		restored = true
		logger.Info("restored meta.db from snapshot", "file", cand.Name, "seq", cand.Seq)
		break
	}
	if !restored {
		return errors.New("no valid meta snapshot could be restored; run rebuild-from-segments")
	}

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
	if err := st.CommitMetaPublish(ctx, maxSeenSeq, time.Now().Unix()); err != nil {
		return err
	}

	if err := hydrateMissingPinnedMeta(ctx, st, cfg.DataRemote, logger); err != nil {
		return fmt.Errorf("hydrate meta/: %w", err)
	}

	cm, err := NewCacheManager(st, cfg.DiskCap)
	if err != nil {
		return err
	}
	sb := NewStagingBudget(cfg.StagingCap, 0)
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
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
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

	entries, err := cfg.DataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("list remote /segments/: %w", err)
	}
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

	if err := st.SetRepoInitialized(ctx); err != nil {
		return err
	}

	// Ensure meta_seq stays ahead of any surviving remote meta-* entries.
	var maxRemoteSeq uint64
	metaEntries, err := metaRemote.List(ctx, "/meta")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("list remote /meta/: %w", err)
	}
	if parsed := ParseMetaEntries(metaEntries); len(parsed) > 0 {
		maxRemoteSeq = parsed[len(parsed)-1].Seq
	}
	if _, err := st.RotateWriterID(ctx); err != nil {
		return err
	}
	if err := st.CommitMetaPublish(ctx, maxRemoteSeq, time.Now().Unix()); err != nil {
		return err
	}

	cm, err := NewCacheManager(st, cfg.DiskCap)
	if err != nil {
		return err
	}
	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: cfg.DataRemote,
		MetaRemote: metaRemote,
		Cache:      cm,
		Staging:    NewStagingBudget(cfg.StagingCap, 0),
		MetaKey:    cfg.MetaKey,
		Logger:     logger,
	})
	if err != nil {
		return err
	}
	fl.MarkMetaDirty()
	return fl.PublishMetaIfDirty(ctx)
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
		payloadOffset := offset + int64(format.RSEGHeaderSize)

		var dst io.Writer = io.Discard
		var tmpMeta string
		var metaFile *os.File
		if writePinnedMeta && format.IsPinnedMetadata(hdr.Type) {
			metaPath := st.MetaPath(hdr.Type, name)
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
				if rerr := os.Rename(tmpMeta, st.MetaPath(hdr.Type, name)); rerr != nil {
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
			Type:          hdr.Type,
			Name:          name,
			Size:          int64(hdr.PayloadLen),
			SHA256:        hdr.SHA256,
			PayloadOffset: payloadOffset,
		})
		offset += int64(format.RSEGHeaderSize) + int64(hdr.PayloadLen)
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
	SamplePercent float64
	SampleCount   int
}

// VerifyReport summarizes remote consistency and sample verification results.
type VerifyReport struct {
	ActiveSegments   int
	MissingSegments  []string
	SizeMismatches   []string
	LatestMetaFile   string
	MetaVerified     bool
	MetaError        string
	SamplesAttempted int
	SamplesFailed    []string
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
		if strings.HasSuffix(e.Name, ".seg") {
			remoteByID[strings.TrimSuffix(e.Name, ".seg")] = e
		}
	}

	for _, seg := range activeSegs {
		ent, ok := remoteByID[seg.SegID]
		if !ok {
			report.MissingSegments = append(report.MissingSegments, seg.SegID)
			continue
		}
		if ent.Size != seg.TotalBytes {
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
		objs, err := cfg.Store.ActiveRemoteObjects(ctx)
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
				report.SamplesAttempted++
				if err := verifyRemoteObjectRange(ctx, cfg.DataRemote, obj); err != nil {
					report.SamplesFailed = append(report.SamplesFailed, fmt.Sprintf("%s/%s: %v", obj.Type, obj.Name, err))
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
