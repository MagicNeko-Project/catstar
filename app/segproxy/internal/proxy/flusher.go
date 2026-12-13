package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

const (
	defaultSegmentSize       = 256 << 20 // 256 MiB
	defaultSegmentMaxSize    = 512 << 20 // 512 MiB
	defaultFlushMaxAge       = 2 * time.Hour
	defaultMetaPublishIdle   = 5 * time.Minute
	defaultMetaPublishSegs   = 16
	defaultOutageBackoffBase = 15 * time.Second
	defaultOutageBackoffMax  = 5 * time.Minute
	defaultFlushConcurrency  = 2
	keepMetaSnapshotsCount   = 5
	postUploadCommitGrace    = 30 * time.Second
)

// ErrSplitBrainFence indicates remote metadata sequence exceeded local state from another writer.
var ErrSplitBrainFence = errors.New("split-brain fence triggered: remote meta sequence exceeds local state")

// FlusherConfig configures the streaming segment flusher and decoupled metadata publisher.
type FlusherConfig struct {
	Store                   *store.Store
	DataRemote              remote.RemoteStore
	MetaRemote              remote.RemoteStore
	Cache                   *CacheManager
	Staging                 *StagingBudget
	MetaKey                 []byte
	SegmentSize             int64
	SegmentMaxSize          int64
	FlushMaxAge             time.Duration
	FlushConcurrency        int
	MetaPublishIdle         time.Duration
	MetaPublishSegThreshold int
	OutageBackoffBase       time.Duration
	OutageBackoffMax        time.Duration
	OnFatalFence            func(error)
	Logger                  *slog.Logger
}

// Flusher batches STAGED objects into immutable remote .seg files and publishes meta-{seq} snapshots.
type outageBackoff struct {
	next  time.Duration
	until time.Time
}

func (b *outageBackoff) active(now time.Time) bool {
	return !b.until.IsZero() && now.Before(b.until)
}

func (b *outageBackoff) reset() {
	b.next = 0
	b.until = time.Time{}
}

func (b *outageBackoff) record(err error, base, maxDelay time.Duration) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrSplitBrainFence) {
		return
	}
	delay := b.next
	if delay <= 0 {
		delay = base
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	b.until = time.Now().Add(delay)
	if delay >= maxDelay/2 {
		b.next = maxDelay
	} else {
		b.next = delay * 2
	}
}

type Flusher struct {
	store             *store.Store
	dataRemote        remote.RemoteStore
	metaRemote        remote.RemoteStore
	cache             *CacheManager
	staging           *StagingBudget
	metaKey           []byte
	segmentSize       int64
	segmentMaxSize    int64
	flushMaxAge       time.Duration
	flushConcurrency  int
	metaIdle          time.Duration
	metaSegThresh     int
	outageBackoffBase time.Duration
	outageBackoffMax  time.Duration
	onFatalFence      func(error)
	logger            *slog.Logger

	opMu        sync.Mutex
	fenceErr    error
	dataBackoff outageBackoff
	metaBackoff outageBackoff
	triggerCh   chan struct{}

	stateMu          sync.Mutex
	metaDirtyGen     uint64
	publishedGen     uint64
	segsSincePublish int
	lastActivity     time.Time

	fenceNotified atomic.Bool
	pressure      atomic.Bool
}

// NewFlusher constructs a Flusher.
func NewFlusher(cfg FlusherConfig) (*Flusher, error) {
	if cfg.Store == nil || cfg.DataRemote == nil || cfg.Cache == nil || cfg.Staging == nil {
		return nil, errors.New("FlusherConfig missing required dependencies")
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}
	segSize := cfg.SegmentSize
	if segSize <= 0 {
		segSize = defaultSegmentSize
	}
	segMax := cfg.SegmentMaxSize
	if segMax <= 0 {
		segMax = defaultSegmentMaxSize
	}
	if segMax < segSize {
		segMax = segSize
	}
	maxAge := cfg.FlushMaxAge
	if maxAge <= 0 {
		maxAge = defaultFlushMaxAge
	}
	if cfg.FlushConcurrency < 0 {
		return nil, fmt.Errorf("FlushConcurrency must be non-negative, got %d", cfg.FlushConcurrency)
	}
	concurrency := cfg.FlushConcurrency
	if concurrency == 0 {
		concurrency = defaultFlushConcurrency
	}
	idle := cfg.MetaPublishIdle
	if idle <= 0 {
		idle = defaultMetaPublishIdle
	}
	segThresh := cfg.MetaPublishSegThreshold
	if segThresh <= 0 {
		segThresh = defaultMetaPublishSegs
	}
	backoffBase := cfg.OutageBackoffBase
	if backoffBase <= 0 {
		backoffBase = defaultOutageBackoffBase
	}
	backoffMax := cfg.OutageBackoffMax
	if backoffMax <= 0 {
		backoffMax = defaultOutageBackoffMax
	}
	if backoffMax < backoffBase {
		backoffMax = backoffBase
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	fl := &Flusher{
		store:             cfg.Store,
		dataRemote:        cfg.DataRemote,
		metaRemote:        metaRemote,
		cache:             cfg.Cache,
		staging:           cfg.Staging,
		metaKey:           append([]byte(nil), cfg.MetaKey...),
		segmentSize:       segSize,
		segmentMaxSize:    segMax,
		flushMaxAge:       maxAge,
		flushConcurrency:  concurrency,
		metaIdle:          idle,
		metaSegThresh:     segThresh,
		outageBackoffBase: backoffBase,
		outageBackoffMax:  backoffMax,
		onFatalFence:      cfg.OnFatalFence,
		logger:            logger,
		triggerCh:         make(chan struct{}, 1),
		lastActivity:      time.Now(),
	}
	dirty, err := cfg.Store.IsMetaDirty(context.Background())
	if err != nil {
		return nil, fmt.Errorf("read initial meta_dirty state: %w", err)
	}
	if dirty {
		fl.metaDirtyGen = 1
	}
	return fl, nil
}

// Trigger wakes the background flusher loop without blocking.
func (f *Flusher) Trigger() {
	select {
	case f.triggerCh <- struct{}{}:
	default:
	}
}

// TriggerPressure requests an immediate flush of staged objects regardless of segmentSize threshold.
func (f *Flusher) TriggerPressure() {
	f.pressure.Store(true)
	f.Trigger()
}

// MarkMetaDirty marks metadata state dirty and refreshes the idle publish timer.
func (f *Flusher) MarkMetaDirty() {
	f.stateMu.Lock()
	f.metaDirtyGen++
	f.lastActivity = time.Now()
	f.stateMu.Unlock()
}

// Run executes the background flush and idle metadata publish loop until ctx is cancelled.
func (f *Flusher) Run(ctx context.Context) {
	pollInterval := 15 * time.Second
	if f.flushMaxAge/4 < pollInterval {
		pollInterval = max(50*time.Millisecond, f.flushMaxAge/4)
	}
	if f.metaIdle/4 < pollInterval {
		pollInterval = max(50*time.Millisecond, f.metaIdle/4)
	}
	if f.outageBackoffBase < pollInterval {
		pollInterval = max(10*time.Millisecond, f.outageBackoffBase)
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-f.triggerCh:
			if err := f.flushIfTriggered(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
				f.logger.Error("triggered flush failed", "err", err)
			}
		case <-ticker.C:
			if err := f.flushIfTriggered(ctx, true); err != nil && !errors.Is(err, context.Canceled) {
				f.logger.Error("periodic flush check failed", "err", err)
			}
		}
	}
}

func (f *Flusher) notifyFence(err error) {
	if errors.Is(err, ErrSplitBrainFence) && f.onFatalFence != nil && f.fenceNotified.CompareAndSwap(false, true) {
		f.onFatalFence(err)
	}
}

func (f *Flusher) flushIfTriggered(ctx context.Context, checkIdle bool) error {
	f.opMu.Lock()
	err := f.flushIfTriggeredLocked(ctx, checkIdle)
	f.opMu.Unlock()
	f.notifyFence(err)
	return err
}

func (f *Flusher) flushIfTriggeredLocked(ctx context.Context, checkIdle bool) error {
	if f.fenceErr != nil {
		return f.fenceErr
	}
	now := time.Now()

	var highPriMeta bool
	if !f.dataBackoff.active(now) {
		totalSegBytes, oldestUnix, hasAny, _, err := f.store.StagedStats(ctx)
		if err != nil {
			return err
		}

		needFlush := false
		forceAll := false
		underPressure := f.pressure.Swap(false)
		if hasAny {
			if underPressure || (checkIdle && oldestUnix > 0 && time.Since(time.Unix(oldestUnix, 0)) >= f.flushMaxAge) {
				needFlush = true
				forceAll = true
			} else if totalSegBytes >= f.segmentSize {
				needFlush = true
			}
		}

		if needFlush {
			var flushedAny bool
			highPriMeta, flushedAny, err = f.flushBatchesLocked(ctx, forceAll, false)
			if err != nil {
				if underPressure {
					f.pressure.Store(true)
				}
				f.dataBackoff.record(err, f.outageBackoffBase, f.outageBackoffMax)
				return err
			}
			if flushedAny {
				f.dataBackoff.reset()
			}
		}
	}

	if f.shouldPublishMeta(highPriMeta, checkIdle) && !f.metaBackoff.active(time.Now()) {
		_, _, _, hasMeta, merr := f.store.StagedStats(ctx)
		if merr != nil {
			return merr
		}
		if hasMeta {
			if f.dataBackoff.active(time.Now()) {
				return nil
			}
			if _, flushedAny, ferr := f.flushBatchesLocked(ctx, true, true); ferr != nil {
				f.dataBackoff.record(ferr, f.outageBackoffBase, f.outageBackoffMax)
				return ferr
			} else if flushedAny {
				f.dataBackoff.reset()
			}
		}
		if err := f.publishMetaLocked(ctx, false); err != nil {
			f.metaBackoff.record(err, f.outageBackoffBase, f.outageBackoffMax)
			return err
		}
		f.metaBackoff.reset()
	}

	return nil
}

// FlushAndPublish immediately flushes all staged objects and publishes a meta-{seq} snapshot.
func (f *Flusher) FlushAndPublish(ctx context.Context) error {
	f.opMu.Lock()
	var err error
	if f.fenceErr != nil {
		err = f.fenceErr
	} else {
		if _, _, err = f.flushBatchesLocked(ctx, true, false); err != nil {
			f.dataBackoff.record(err, f.outageBackoffBase, f.outageBackoffMax)
		} else {
			f.dataBackoff.reset()
			if err = f.publishMetaLocked(ctx, false); err != nil {
				f.metaBackoff.record(err, f.outageBackoffBase, f.outageBackoffMax)
			} else {
				f.metaBackoff.reset()
			}
		}
	}
	f.opMu.Unlock()

	f.notifyFence(err)
	return err
}

// PublishMetaIfDirty flushes any remaining staged metadata and publishes a snapshot if metadata is dirty.
func (f *Flusher) PublishMetaIfDirty(ctx context.Context) error {
	f.opMu.Lock()
	err := f.publishMetaIfDirtyLocked(ctx, false)
	f.opMu.Unlock()

	f.notifyFence(err)
	return err
}

// PublishMetaTakeover publishes the initial snapshot after Bootstrap or RebuildFromSegments rotates writer_id.
func (f *Flusher) PublishMetaTakeover(ctx context.Context) error {
	f.opMu.Lock()
	err := f.publishMetaIfDirtyLocked(ctx, true)
	f.opMu.Unlock()

	f.notifyFence(err)
	return err
}

// CheckFence verifies that no other writer has advanced remote meta-{seq} ahead of local state.
func (f *Flusher) CheckFence(ctx context.Context) error {
	f.opMu.Lock()
	err := f.fenceErr
	if err == nil {
		if _, ferr := checkRemoteMetaFence(ctx, f.store, f.metaRemote); ferr != nil {
			if errors.Is(ferr, ErrSplitBrainFence) {
				f.fenceErr = ferr
				f.logger.Error("split-brain fence triggered", "err", ferr)
			}
			err = ferr
		}
	}
	f.opMu.Unlock()

	f.notifyFence(err)
	return err
}

func (f *Flusher) publishMetaIfDirtyLocked(ctx context.Context, allowSameSeqOwnerMismatch bool) error {
	if f.fenceErr != nil {
		return f.fenceErr
	}

	f.stateMu.Lock()
	dirty := f.metaDirtyGen != f.publishedGen
	f.stateMu.Unlock()
	if !dirty {
		dbDirty, derr := f.store.IsMetaDirty(ctx)
		if derr != nil {
			return derr
		}
		dirty = dbDirty
	}
	if !dirty {
		return nil
	}

	_, _, _, hasMeta, err := f.store.StagedStats(ctx)
	if err != nil {
		return err
	}
	if hasMeta {
		if _, flushedAny, ferr := f.flushBatchesLocked(ctx, true, true); ferr != nil {
			f.dataBackoff.record(ferr, f.outageBackoffBase, f.outageBackoffMax)
			return ferr
		} else if flushedAny {
			f.dataBackoff.reset()
		}
	}
	if err := f.publishMetaLocked(ctx, allowSameSeqOwnerMismatch); err != nil {
		f.metaBackoff.record(err, f.outageBackoffBase, f.outageBackoffMax)
		return err
	}
	f.metaBackoff.reset()
	return nil
}

func (f *Flusher) shouldPublishMeta(highPriMeta bool, checkIdle bool) bool {
	f.stateMu.Lock()
	defer f.stateMu.Unlock()
	if f.metaDirtyGen == f.publishedGen {
		return false
	}
	if highPriMeta || f.segsSincePublish >= f.metaSegThresh {
		return true
	}
	if checkIdle && time.Since(f.lastActivity) >= f.metaIdle {
		return true
	}
	return false
}

type flushWorkerResult struct {
	segID       string
	batch       []store.ObjectRecord
	hadHighPri  bool
	needsRevert bool
	err         error
}

func (f *Flusher) flushBatchesLocked(ctx context.Context, forceAll bool, metadataOnly bool) (bool, bool, error) {
	var (
		sawHighPriMeta bool
		flushedAny     bool
		firstErr       error
		pressured      bool
	)

	doneCh := make(chan flushWorkerResult, f.flushConcurrency)
	inFlight := 0

	claimNext := func() ([]store.ObjectRecord, error) {
		minSegBytes := int64(0)
		if !forceAll && !metadataOnly {
			minSegBytes = f.segmentSize
			totalSegBytes, _, hasAny, _, err := f.store.StagedStats(ctx)
			if err != nil {
				return nil, err
			}
			if !hasAny || totalSegBytes < minSegBytes {
				return nil, nil
			}
		}
		return f.store.ClaimStagedBatch(ctx, minSegBytes, f.segmentMaxSize, metadataOnly)
	}

	recordResult := func(res flushWorkerResult) {
		inFlight--
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			if res.needsRevert {
				f.revertFailedBatch(res.segID, res.batch)
			}
			return
		}
		flushedAny = true
		if res.hadHighPri {
			sawHighPriMeta = true
		}
	}

	for {
		for inFlight < f.flushConcurrency && firstErr == nil {
			if err := ctx.Err(); err != nil {
				firstErr = err
				break
			}
			batch, err := claimNext()
			if err != nil {
				firstErr = err
				break
			}
			if len(batch) == 0 {
				break
			}
			inFlight++
			go func(b []store.ObjectRecord) {
				segID, hadHighPri, needsRevert, uerr := f.uploadAndCommitBatchCore(ctx, b)
				doneCh <- flushWorkerResult{
					segID:       segID,
					batch:       b,
					hadHighPri:  hadHighPri,
					needsRevert: needsRevert,
					err:         uerr,
				}
			}(batch)
		}

		if inFlight == 0 {
			break
		}

		if !forceAll && !metadataOnly && inFlight < f.flushConcurrency && firstErr == nil && ctx.Err() == nil {
			select {
			case res := <-doneCh:
				recordResult(res)
			case <-f.triggerCh:
				if f.pressure.Swap(false) {
					forceAll = true
					pressured = true
				}
			}
		} else {
			recordResult(<-doneCh)
		}
	}

	if pressured && firstErr != nil {
		f.pressure.Store(true)
	}
	return sawHighPriMeta, flushedAny, firstErr
}

func (f *Flusher) revertFailedBatch(segID string, batch []store.ObjectRecord) {
	commitCtx, cancel := context.WithTimeout(context.Background(), postUploadCommitGrace)
	superseded, rerr := f.store.RevertFlushingToStaged(commitCtx, batch)
	cancel()
	if rerr != nil {
		f.logger.Error("revert FLUSHING to STAGED failed", "seg_id", segID, "err", rerr)
		return
	}
	for _, sup := range superseded {
		_ = os.Remove(f.store.StagingPath(sup.StagingName))
		if sup.Type == format.TypeData {
			f.staging.Release(sup.Size)
		}
	}
}

func (f *Flusher) uploadAndCommitBatch(ctx context.Context, batch []store.ObjectRecord) (bool, error) {
	segID, hadHighPri, needsRevert, err := f.uploadAndCommitBatchCore(ctx, batch)
	if err != nil && needsRevert {
		f.revertFailedBatch(segID, batch)
	}
	return hadHighPri, err
}

func (f *Flusher) uploadAndCommitBatchCore(ctx context.Context, batch []store.ObjectRecord) (string, bool, bool, error) {
	segID := f.store.NewSegmentID()
	entries := make([]segmentStreamEntry, 0, len(batch))
	placements := make([]store.FlushedItemPlacement, 0, len(batch))
	sizeByKey := make(map[string]int64, len(batch))

	var totalBytes int64
	var hadHighPri bool
	for _, rec := range batch {
		hdr := format.RSEGHeader{
			Type:       rec.Type,
			Repo:       rec.Repo,
			SHA256:     rec.SHA256,
			PayloadLen: uint64(rec.Size),
		}
		hdrBytes, err := hdr.EncodeBytes()
		if err != nil {
			return segID, false, true, err
		}
		payloadOffset := totalBytes + int64(len(hdrBytes))
		entries = append(entries, segmentStreamEntry{
			header:      hdrBytes,
			stagingPath: f.store.StagingPath(rec.StagingName),
			size:        rec.Size,
		})
		placements = append(placements, store.FlushedItemPlacement{
			Repo:          rec.Repo,
			Type:          rec.Type,
			Name:          rec.Name,
			Gen:           rec.Gen,
			StagingName:   rec.StagingName,
			PayloadOffset: payloadOffset,
		})
		sizeByKey[store.ObjectKey(rec.Repo, rec.Type, rec.Name)] = rec.Size
		totalBytes += int64(len(hdrBytes)) + rec.Size

		if rec.Type == format.TypeSnapshots || rec.Type == format.TypeConfig || rec.Type == format.TypeKeys {
			hadHighPri = true
		}
	}

	remotePath := "/segments/" + segID + ".seg"
	err := f.dataRemote.Put(ctx, remotePath, totalBytes, func() (io.ReadCloser, error) {
		return newSegmentStreamReader(entries), nil
	})
	if err != nil {
		return segID, false, true, fmt.Errorf("upload segment %s: %w", segID, err)
	}

	// Detach SQLite commit from caller cancellation once the remote upload has succeeded.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postUploadCommitGrace)
	defer cancel()

	createdAt := segmentCreatedAtUnix(segID)
	outcomes, err := f.store.CommitFlushedSegment(commitCtx, segID, totalBytes, createdAt, placements)
	if err != nil {
		return segID, false, true, fmt.Errorf("commit flushed segment %s: %w", segID, err)
	}

	// Post-commit local transitions: handle active, tombstoned, and superseded placements.
	now := time.Now()
	committedCount := 0
	for _, out := range outcomes {
		stagingPath := f.store.StagingPath(out.StagingName)
		sz := sizeByKey[store.ObjectKey(out.Repo, out.Type, out.Name)]

		if out.Superseded {
			_ = os.Remove(stagingPath)
			if out.Type == format.TypeData {
				f.staging.Release(sz)
			}
			continue
		}
		committedCount++

		if out.Type == format.TypeData {
			if out.LiveState == "ACTIVE" {
				f.cache.Pin(out.Name)
				cachePath := f.store.CachePath(out.Name)
				_ = os.Chtimes(stagingPath, now, now)
				if err := os.Rename(stagingPath, cachePath); err != nil {
					f.cache.Unpin(out.Name)
					f.logger.Warn("failed to promote flushed data pack to cache", "name", out.Name, "err", err)
					_ = os.Remove(stagingPath)
					f.staging.Release(sz)
				} else {
					f.staging.Release(sz)
					f.cache.Put(out.Name, sz, now)
					f.cache.Unpin(out.Name)
				}
			} else {
				_ = os.Remove(stagingPath)
				f.staging.Release(sz)
			}
			continue
		}

		// Ensure pinned meta hardlink exists before removing staging copy.
		// Always replace meta/config since config is mutable across delete+re-upload.
		metaPath := f.store.MetaPath(out.Repo, out.Type, out.Name)
		if out.Type == format.TypeConfig {
			_ = linkMetaFile(stagingPath, metaPath)
		} else if _, statErr := os.Stat(metaPath); errors.Is(statErr, os.ErrNotExist) {
			_ = linkMetaFile(stagingPath, metaPath)
		}
		_ = os.Remove(stagingPath)
	}

	f.stateMu.Lock()
	f.metaDirtyGen++
	f.segsSincePublish++
	f.lastActivity = now
	f.stateMu.Unlock()

	f.logger.Info("flushed segment", "seg_id", segID, "objects", committedCount, "bytes", totalBytes)
	return segID, hadHighPri, false, nil
}

func segmentCreatedAtUnix(segID string) int64 {
	if ts, err := format.ParseULIDTime(segID); err == nil {
		return ts.Unix()
	}
	return time.Now().Unix()
}

func (f *Flusher) publishMetaLocked(ctx context.Context, allowSameSeqOwnerMismatch bool) error {
	fc, err := checkRemoteMetaFenceWithOpts(ctx, f.store, f.metaRemote, allowSameSeqOwnerMismatch)
	if err != nil {
		if errors.Is(err, ErrSplitBrainFence) {
			f.fenceErr = err
			f.logger.Error("split-brain fence triggered", "err", err)
		}
		return err
	}
	if fc.metaDirMissing {
		if err := f.metaRemote.EnsureDirs(ctx, "meta"); err != nil {
			return fmt.Errorf("ensure remote /meta/: %w", err)
		}
	}

	// Capture dirty generations before ExportSnapshot so concurrent writes are never lost.
	dbDirtyGen, err := f.store.MetaDirtyGen(ctx)
	if err != nil {
		return err
	}
	f.stateMu.Lock()
	snapshotGen := f.metaDirtyGen
	segsAtSnapshot := f.segsSincePublish
	f.stateMu.Unlock()

	newSeq := max(fc.localSeq, fc.remoteMaxSeq) + 1
	remoteFilename := MetaSnapshotFilename(newSeq, len(f.metaKey) == store.MetaKeySize)
	tmpSnapPath := f.store.TmpDir() + "/pub-" + format.NewULID() + ".meta"
	defer func() { _ = os.Remove(tmpSnapPath) }()

	if err := f.store.BeginMetaPublish(ctx, newSeq); err != nil {
		return err
	}
	if err := f.store.ExportSnapshot(ctx, tmpSnapPath, remoteFilename, newSeq, f.metaKey); err != nil {
		_ = f.store.AbortMetaPublish(context.Background())
		return err
	}
	info, err := os.Stat(tmpSnapPath)
	if err != nil {
		_ = f.store.AbortMetaPublish(context.Background())
		return err
	}

	// Keep inflight_meta_seq persisted across Put errors in case the server committed the upload before timeout.
	err = f.metaRemote.Put(ctx, "/meta/"+remoteFilename, info.Size(), func() (io.ReadCloser, error) {
		return os.Open(tmpSnapPath)
	})
	if err != nil {
		return fmt.Errorf("upload %s: %w", remoteFilename, err)
	}

	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postUploadCommitGrace)
	defer cancel()

	if err := f.store.CommitMetaPublish(commitCtx, newSeq, dbDirtyGen, time.Now().Unix()); err != nil {
		return err
	}

	f.stateMu.Lock()
	f.publishedGen = snapshotGen
	f.segsSincePublish = max(0, f.segsSincePublish-segsAtSnapshot)
	f.stateMu.Unlock()

	f.pruneOldRemoteMeta(commitCtx, fc.parsedMeta, newSeq, remoteFilename)

	if err := f.store.CheckpointWAL(commitCtx); err != nil {
		f.logger.Warn("wal_checkpoint after meta publish failed", "err", err)
	}
	f.logger.Info("published metadata snapshot", "seq", newSeq, "file", remoteFilename, "bytes", info.Size())
	return nil
}

func (f *Flusher) pruneOldRemoteMeta(ctx context.Context, existing []MetaSnapshotEntry, newSeq uint64, newFilename string) {
	// Delete any colliding alternate-named snapshot at newSeq, and keep only newest keepMetaSnapshotsCount distinct sequences.
	distinctSeqs := make([]uint64, 0, len(existing)+1)
	seen := make(map[uint64]struct{}, len(existing)+1)
	for _, e := range existing {
		if e.Seq == newSeq {
			if e.Name != newFilename {
				if err := f.metaRemote.Delete(ctx, "/meta/"+e.Name); err != nil {
					f.logger.Warn("failed to delete duplicate meta snapshot", "file", e.Name, "err", err)
				}
			}
			continue
		}
		if _, ok := seen[e.Seq]; !ok {
			seen[e.Seq] = struct{}{}
			distinctSeqs = append(distinctSeqs, e.Seq)
		}
	}
	distinctSeqs = append(distinctSeqs, newSeq)
	sort.Slice(distinctSeqs, func(i, j int) bool { return distinctSeqs[i] < distinctSeqs[j] })

	if len(distinctSeqs) <= keepMetaSnapshotsCount {
		return
	}
	minKeepSeq := distinctSeqs[len(distinctSeqs)-keepMetaSnapshotsCount]
	for _, e := range existing {
		if e.Seq < minKeepSeq {
			if err := f.metaRemote.Delete(ctx, "/meta/"+e.Name); err != nil {
				f.logger.Warn("failed to prune old meta snapshot", "file", e.Name, "err", err)
			}
		}
	}
}

// MetaSnapshotFilename returns the canonical remote filename for seq.
func MetaSnapshotFilename(seq uint64, encrypted bool) string {
	ext := ".db.zst"
	if encrypted {
		ext = ".db.zst.enc"
	}
	return fmt.Sprintf("meta-%012d%s", seq, ext)
}

// MetaSnapshotEntry pairs a parsed remote snapshot sequence number with its filename and size.
type MetaSnapshotEntry struct {
	Seq  uint64
	Name string
	Size int64
}

// ParseMetaEntries extracts and sorts meta-{seq}.db.zst[.enc] entries in ascending sequence order.
func ParseMetaEntries(entries []remote.RemoteEntry) []MetaSnapshotEntry {
	out := make([]MetaSnapshotEntry, 0, len(entries))
	for _, e := range entries {
		seq, ok := ParseMetaSeqFilename(e.Name)
		if !ok {
			continue
		}
		out = append(out, MetaSnapshotEntry{Seq: seq, Name: e.Name, Size: e.Size})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ParseMetaSeqFilename parses seq from meta-000000000001.db.zst[.enc].
func ParseMetaSeqFilename(name string) (uint64, bool) {
	if !strings.HasPrefix(name, "meta-") {
		return 0, false
	}
	rest := strings.TrimPrefix(name, "meta-")
	switch {
	case strings.HasSuffix(rest, ".db.zst.enc"):
		rest = strings.TrimSuffix(rest, ".db.zst.enc")
	case strings.HasSuffix(rest, ".db.zst"):
		rest = strings.TrimSuffix(rest, ".db.zst")
	default:
		return 0, false
	}
	if len(rest) == 0 {
		return 0, false
	}
	seq, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return seq, true
}

type segmentStreamEntry struct {
	header      []byte
	stagingPath string
	size        int64
}

// segmentStreamReader streams alternating RSEG headers and lazily-opened payload files.
type segmentStreamReader struct {
	entries   []segmentStreamEntry
	idx       int
	hdrRd     *bytes.Reader
	file      *os.File
	remaining int64
	inBody    bool
	closed    bool
}

func newSegmentStreamReader(entries []segmentStreamEntry) *segmentStreamReader {
	return &segmentStreamReader{entries: entries}
}

func (s *segmentStreamReader) Read(p []byte) (int, error) {
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	for {
		if s.idx >= len(s.entries) {
			return 0, io.EOF
		}
		ent := &s.entries[s.idx]
		if !s.inBody {
			if s.hdrRd == nil {
				s.hdrRd = bytes.NewReader(ent.header)
			}
			n, err := s.hdrRd.Read(p)
			if n > 0 {
				return n, nil
			}
			if err == io.EOF {
				s.hdrRd = nil
				s.inBody = true
				s.remaining = ent.size
				continue
			}
			return 0, err
		}

		if s.remaining == 0 {
			if s.file != nil {
				_ = s.file.Close()
				s.file = nil
			}
			s.inBody = false
			s.idx++
			continue
		}
		if s.file == nil {
			f, err := os.Open(ent.stagingPath)
			if err != nil {
				return 0, err
			}
			s.file = f
		}
		readBuf := p
		if int64(len(readBuf)) > s.remaining {
			readBuf = p[:s.remaining]
		}
		n, err := s.file.Read(readBuf)
		if n > 0 {
			s.remaining -= int64(n)
			return n, nil
		}
		if err == io.EOF {
			_ = s.file.Close()
			s.file = nil
			if s.remaining > 0 {
				return 0, io.ErrUnexpectedEOF
			}
			s.inBody = false
			s.idx++
			continue
		}
		_ = s.file.Close()
		s.file = nil
		return 0, err
	}
}

func (s *segmentStreamReader) Close() error {
	s.closed = true
	if s.file != nil {
		err := s.file.Close()
		s.file = nil
		return err
	}
	return nil
}
