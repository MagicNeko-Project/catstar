package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

const (
	defaultTombstoneGrace   = 336 * time.Hour // 14 days
	defaultCompactThreshold = 0.35
	defaultCompactInterval  = 24 * time.Hour
	defaultMinSegmentAge    = 24 * time.Hour
	defaultDrainDelay       = 1 * time.Hour
	defaultOrphanMinAge     = 24 * time.Hour
)

// CompactReadMode selects how Compactor reads retained objects from sparse source segments.
type CompactReadMode string

const (
	// CompactReadRange fetches only retained objects using gap-coalesced GetRange requests.
	CompactReadRange CompactReadMode = "range"
	// CompactReadFullStream streams each candidate segment in full via GetStream.
	CompactReadFullStream CompactReadMode = "stream"
)

// ParseCompactReadMode validates and normalizes a compaction read mode string.
func ParseCompactReadMode(raw string) (CompactReadMode, error) {
	switch CompactReadMode(strings.TrimSpace(raw)) {
	case "", CompactReadRange:
		return CompactReadRange, nil
	case CompactReadFullStream:
		return CompactReadFullStream, nil
	default:
		return "", fmt.Errorf("invalid compact read mode %q (expected %q or %q)", raw, CompactReadRange, CompactReadFullStream)
	}
}

// CompactorConfig configures background segment compaction, grace enforcement, and orphan GC.
type CompactorConfig struct {
	Store            *store.Store
	DataRemote       remote.RemoteStore
	Flusher          *Flusher
	Pins             *ReaderPins
	Staging          *StagingBudget
	SegmentMaxSize   int64
	TombstoneGrace   time.Duration
	CompactThreshold float64
	CompactInterval  time.Duration
	MinSegmentAge    time.Duration
	DrainDelay       time.Duration
	OrphanMinAge     time.Duration
	MinFreeDisk      int64
	ReadMode         CompactReadMode
	RangeMaxGap      int64
	Logger           *slog.Logger
}

// Compactor re-packs sparse segments after tombstone_grace and reclaims draining/orphan remote files.
type Compactor struct {
	store            *store.Store
	dataRemote       remote.RemoteStore
	flusher          *Flusher
	pins             *ReaderPins
	staging          *StagingBudget
	segmentMaxSize   int64
	tombstoneGrace   time.Duration
	compactThreshold float64
	compactInterval  time.Duration
	minSegmentAge    time.Duration
	drainDelay       time.Duration
	orphanMinAge     time.Duration
	minFreeDisk      int64
	readMode         CompactReadMode
	rangeMaxGap      int64
	logger           *slog.Logger

	opMu sync.Mutex
}

// NewCompactor constructs a Compactor.
func NewCompactor(cfg CompactorConfig) (*Compactor, error) {
	if cfg.Store == nil || cfg.DataRemote == nil || cfg.Flusher == nil || cfg.Pins == nil || cfg.Staging == nil {
		return nil, errors.New("compactor is missing a required component")
	}
	segMax := cfg.SegmentMaxSize
	if segMax <= 0 {
		segMax = defaultSegmentMaxSize
	}
	if cfg.TombstoneGrace < 0 {
		return nil, fmt.Errorf("tombstone grace must not be negative, got %v", cfg.TombstoneGrace)
	}
	grace := cfg.TombstoneGrace
	if grace == 0 {
		grace = defaultTombstoneGrace
	}
	if math.IsNaN(cfg.CompactThreshold) || math.IsInf(cfg.CompactThreshold, 0) || cfg.CompactThreshold < 0 || cfg.CompactThreshold >= 1 {
		return nil, fmt.Errorf("compact threshold must be at least 0 and less than 1, got %v", cfg.CompactThreshold)
	}
	thresh := cfg.CompactThreshold
	if thresh == 0 {
		thresh = defaultCompactThreshold
	}
	interval := cfg.CompactInterval
	if interval <= 0 {
		interval = defaultCompactInterval
	}
	minAge := cfg.MinSegmentAge
	if minAge <= 0 {
		minAge = defaultMinSegmentAge
	}
	drain := cfg.DrainDelay
	if drain <= 0 {
		drain = defaultDrainDelay
	}
	orphanAge := cfg.OrphanMinAge
	if orphanAge <= 0 {
		orphanAge = defaultOrphanMinAge
	}
	if cfg.MinFreeDisk < 0 {
		return nil, fmt.Errorf("minimum free disk space must not be negative, got %d", cfg.MinFreeDisk)
	}
	minFree := cfg.MinFreeDisk
	if minFree == 0 {
		minFree = minFreeDiskBytes
	}
	readMode, err := ParseCompactReadMode(string(cfg.ReadMode))
	if err != nil {
		return nil, err
	}
	if cfg.RangeMaxGap < 0 {
		return nil, fmt.Errorf("range read gap must not be negative, got %d", cfg.RangeMaxGap)
	}
	rangeMaxGap := cfg.RangeMaxGap
	if rangeMaxGap == 0 {
		rangeMaxGap = DefaultSegmentRangeMaxGap
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Compactor{
		store:            cfg.Store,
		dataRemote:       cfg.DataRemote,
		flusher:          cfg.Flusher,
		pins:             cfg.Pins,
		staging:          cfg.Staging,
		segmentMaxSize:   segMax,
		tombstoneGrace:   grace,
		compactThreshold: thresh,
		compactInterval:  interval,
		minSegmentAge:    minAge,
		drainDelay:       drain,
		orphanMinAge:     orphanAge,
		minFreeDisk:      minFree,
		readMode:         readMode,
		rangeMaxGap:      rangeMaxGap,
		logger:           logger,
	}, nil
}

// Run executes periodic compaction sweeps until ctx is cancelled.
func (c *Compactor) Run(ctx context.Context) {
	ticker := time.NewTicker(c.compactInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// A single-writer failure is logged where it is detected and stops the daemon.
			if err := c.CompactOnce(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSplitBrainFence) {
				if errors.Is(err, ErrInsufficientDisk) {
					c.logger.Warn("compaction skipped", "reason", "low disk space", "error", err)
				} else {
					c.logger.Error("compaction failed", "error", err)
				}
			}
		}
	}
}

// CompactReport summarizes work performed and segments held back by safety gates during one compaction cycle.
type CompactReport struct {
	CandidatesFound       int `json:"segments_eligible"`
	SegmentsRepacked      int `json:"segments_compacted"`
	NewSegments           int `json:"segments_written"`
	TombstonesPurged      int `json:"objects_purged"`
	DrainingDeleted       int `json:"draining_segments_removed"`
	OrphansDeleted        int `json:"orphan_segments_removed"`
	SkippedMinSegmentAge  int `json:"segments_skipped_min_segment_age"`
	SkippedTombstoneGrace int `json:"segments_skipped_tombstone_grace"`
	SkippedDrainDelay     int `json:"draining_segments_skipped_drain_delay"`
	SkippedPinnedDraining int `json:"draining_segments_skipped_in_use"`
	SkippedOrphanMinAge   int `json:"orphan_segments_skipped_min_age"`
}

// CompactOnce runs one full compaction, draining cleanup, and orphan .seg sweep cycle.
func (c *Compactor) CompactOnce(ctx context.Context) error {
	_, err := c.CompactOnceReport(ctx)
	return err
}

// CompactOnceReport runs one full compaction, draining cleanup, and orphan .seg sweep cycle and returns a structured report.
func (c *Compactor) CompactOnceReport(ctx context.Context) (CompactReport, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	var report CompactReport

	// Enforce single-writer fence before repacking or uploading any new segments.
	if err := c.flusher.CheckFence(ctx); err != nil {
		return report, fmt.Errorf("before compaction: %w", err)
	}

	now := time.Now()
	graceCutoff := now.Add(-c.tombstoneGrace).Unix()
	minSegCreatedAt := now.Add(-c.minSegmentAge).Unix()

	candidates, err := c.store.CompactCandidates(ctx, minSegCreatedAt, graceCutoff, c.compactThreshold)
	if err != nil {
		return report, fmt.Errorf("find segments to compact: %w", err)
	}
	report.CandidatesFound = len(candidates)

	var (
		newSegments  []store.SegmentRecord
		moves        []store.CompactMove
		sourceSegIDs []string
		repackStats  compactRepackStats
	)

	if len(candidates) > 0 {
		newSegments, moves, sourceSegIDs, repackStats, err = c.repackCandidates(ctx, candidates, graceCutoff)
		if err != nil {
			return report, err
		}
	}

	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postUploadCommitGrace)
	purged, err := c.store.CommitCompaction(commitCtx, newSegments, moves, sourceSegIDs, graceCutoff, now.Add(c.drainDelay).Unix())
	cancel()
	if err != nil {
		return report, fmt.Errorf("commit compaction: %w", err)
	}
	report.SegmentsRepacked = len(sourceSegIDs)
	report.NewSegments = len(newSegments)
	report.TombstonesPurged = len(purged)

	for _, ref := range purged {
		if ref.PinnedLocal {
			_ = os.Remove(c.store.MetaPath(ref.Repo, ref.Type, ref.SHA256))
		}
		if ref.StagingName != "" {
			_ = os.Remove(c.store.StagingPath(ref.StagingName))
			if ref.Type == format.TypeData {
				c.staging.Release(ref.Size)
			}
		}
	}

	if len(newSegments) > 0 || len(sourceSegIDs) > 0 || len(purged) > 0 {
		c.flusher.MarkMetaDirty()
	}
	// Always flush any pending persisted/in-memory meta snapshot BEFORE deleting DRAINING remote segments.
	if err := c.flusher.PublishMetaIfDirty(ctx); err != nil {
		return report, fmt.Errorf("publish catalog backup before removing draining segments: %w", err)
	}

	drainNow := time.Now().Unix()
	drainingDeleted, pinnedSkipped, err := c.deleteReadyDrainingSegments(ctx, drainNow)
	if err != nil {
		return report, err
	}
	report.DrainingDeleted = drainingDeleted
	report.SkippedPinnedDraining = pinnedSkipped

	orphansDeleted, orphansSkippedAge, err := c.sweepOrphanSegments(ctx, now)
	if err != nil {
		return report, err
	}
	report.OrphansDeleted = orphansDeleted
	report.SkippedOrphanMinAge = orphansSkippedAge

	if err := c.flusher.PublishMetaIfDirty(ctx); err != nil {
		return report, err
	}

	skipped, err := c.store.CountCompactSkipped(ctx, minSegCreatedAt, graceCutoff, c.compactThreshold, drainNow)
	if err != nil {
		c.logger.Warn("compaction skip count failed", "error", err)
	} else {
		report.SkippedMinSegmentAge = skipped.MinSegmentAge
		report.SkippedTombstoneGrace = skipped.TombstoneGrace
		report.SkippedDrainDelay = skipped.DrainDelay
	}

	c.logger.Info(
		"compaction finished",
		"read_mode", string(c.readMode),
		"segments_eligible", report.CandidatesFound,
		"segments_compacted", report.SegmentsRepacked,
		"segments_written", report.NewSegments,
		"objects_purged", report.TombstonesPurged,
		"draining_segments_removed", report.DrainingDeleted,
		"orphan_segments_removed", report.OrphansDeleted,
		"segments_skipped_min_segment_age", report.SkippedMinSegmentAge,
		"segments_skipped_tombstone_grace", report.SkippedTombstoneGrace,
		"draining_segments_skipped_drain_delay", report.SkippedDrainDelay,
		"draining_segments_skipped_in_use", report.SkippedPinnedDraining,
		"orphan_segments_skipped_min_age", report.SkippedOrphanMinAge,
		"range_requests", repackStats.rangeRequests,
		"bytes_downloaded", repackStats.bytesDownloaded,
	)
	return report, nil
}

type compactOutSegment struct {
	segID    string
	filePath string
	file     *os.File
	size     int64
}

type compactRepackStats struct {
	rangeRequests   int
	bytesDownloaded int64
}

func (c *Compactor) repackCandidates(ctx context.Context, candidates []store.CompactCandidate, graceCutoff int64) ([]store.SegmentRecord, []store.CompactMove, []string, compactRepackStats, error) {
	var (
		newSegments  []store.SegmentRecord
		moves        []store.CompactMove
		sourceSegIDs []string
		stats        compactRepackStats
		currOut      *compactOutSegment
	)

	cleanupCurr := func() {
		if currOut != nil {
			if currOut.file != nil {
				_ = currOut.file.Close()
			}
			_ = os.Remove(currOut.filePath)
			currOut = nil
		}
	}
	defer cleanupCurr()

	flushCurrOut := func() error {
		if currOut == nil {
			return nil
		}
		if err := currOut.file.Sync(); err != nil {
			return err
		}
		if err := currOut.file.Close(); err != nil {
			currOut.file = nil
			return err
		}
		currOut.file = nil

		remotePath := "/segments/" + currOut.segID + ".seg"
		filePath := currOut.filePath
		totalSize := currOut.size
		if err := c.flusher.EnsureSegmentsDir(ctx); err != nil {
			_ = os.Remove(filePath)
			currOut = nil
			return err
		}
		err := c.dataRemote.Put(ctx, remotePath, totalSize, func() (io.ReadCloser, error) {
			return os.Open(filePath)
		})
		_ = os.Remove(filePath)
		if err != nil {
			c.flusher.InvalidateSegmentsDir()
			currOut = nil
			return fmt.Errorf("upload compacted segment %s: %w", remotePath, err)
		}
		newSegments = append(newSegments, store.SegmentRecord{
			SegID:      currOut.segID,
			TotalBytes: totalSize,
			State:      "ACTIVE",
			CreatedAt:  segmentCreatedAtUnix(currOut.segID),
		})
		currOut = nil
		return nil
	}

	checkScratchHeadroom := func() error {
		requiredFree := c.segmentMaxSize + c.minFreeDisk
		if c.minFreeDisk > math.MaxInt64-c.segmentMaxSize {
			requiredFree = math.MaxInt64
		}
		if err := CheckFreeDisk(c.store.DataDir(), requiredFree); err != nil {
			return fmt.Errorf("check free space for compaction: %w", err)
		}
		return nil
	}

	openNextOut := func() error {
		if err := checkScratchHeadroom(); err != nil {
			return err
		}
		segID := c.store.NewSegmentID()
		fp := filepath.Join(c.store.TmpDir(), "compact-"+segID+".seg")
		f, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		currOut = &compactOutSegment{segID: segID, filePath: fp, file: f}
		return nil
	}

	writeRetained := func(oldSegID string, hdr format.RSEGHeader, name string, payload io.Reader) error {
		hdrBytes, err := hdr.EncodeBytes()
		if err != nil {
			return err
		}
		if hdr.PayloadLen > math.MaxInt64-uint64(len(hdrBytes)) {
			return fmt.Errorf("object %s/%s in segment %s is too large", hdr.Type, name, oldSegID)
		}
		recTotal := int64(len(hdrBytes)) + int64(hdr.PayloadLen)
		if currOut != nil && currOut.size > 0 && currOut.size+recTotal > c.segmentMaxSize {
			if err := flushCurrOut(); err != nil {
				return err
			}
		}
		if currOut == nil {
			if err := openNextOut(); err != nil {
				return err
			}
		}

		if _, err := currOut.file.Write(hdrBytes); err != nil {
			return err
		}
		payloadOffset := currOut.size + int64(len(hdrBytes))
		bufPtr := getIOBuf()
		copied, copyErr := io.CopyBuffer(currOut.file, payload, *bufPtr)
		putIOBuf(bufPtr)
		if copyErr != nil {
			return fmt.Errorf("copy object %s from segment %s: %w", store.ObjectLabel(hdr.Repo, hdr.Type, name), oldSegID, copyErr)
		}
		if uint64(copied) != hdr.PayloadLen {
			return fmt.Errorf("object %s in segment %s is short: got %d bytes, want %d", store.ObjectLabel(hdr.Repo, hdr.Type, name), oldSegID, copied, hdr.PayloadLen)
		}
		currOut.size += recTotal

		moves = append(moves, store.CompactMove{
			Repo:             hdr.Repo,
			Type:             hdr.Type,
			Name:             name,
			OldSegID:         oldSegID,
			NewSegID:         currOut.segID,
			NewPayloadOffset: payloadOffset,
		})
		return nil
	}

	for _, cand := range candidates {
		retained, err := c.store.SegmentRetainedObjects(ctx, cand.SegID, graceCutoff)
		if err != nil {
			return nil, nil, nil, stats, err
		}
		if len(retained) == 0 {
			sourceSegIDs = append(sourceSegIDs, cand.SegID)
			continue
		}
		if currOut == nil {
			if err := checkScratchHeadroom(); err != nil {
				return nil, nil, nil, stats, err
			}
		}

		if c.readMode == CompactReadFullStream {
			if err := c.repackCandidateFullStream(ctx, cand, retained, &stats, writeRetained); err != nil {
				return nil, nil, nil, stats, err
			}
		} else {
			if err := c.repackCandidateRange(ctx, cand, retained, &stats, writeRetained); err != nil {
				return nil, nil, nil, stats, err
			}
		}
		sourceSegIDs = append(sourceSegIDs, cand.SegID)
	}

	if err := flushCurrOut(); err != nil {
		return nil, nil, nil, stats, err
	}
	return newSegments, moves, sourceSegIDs, stats, nil
}

func (c *Compactor) repackCandidateRange(
	ctx context.Context,
	cand store.CompactCandidate,
	retained map[string]store.ObjectRecord,
	stats *compactRepackStats,
	writeRetained func(oldSegID string, hdr format.RSEGHeader, name string, payload io.Reader) error,
) error {
	objects := make([]store.ObjectRecord, 0, len(retained))
	for _, rec := range retained {
		objects = append(objects, rec)
	}
	fetchStats, err := FetchSegmentObjects(ctx, c.dataRemote, cand.SegID, objects, SegmentFetchOptions{
		MaxGapBytes: c.rangeMaxGap,
	}, func(rec store.ObjectRecord, payload io.Reader) error {
		hdr := format.RSEGHeader{
			Type:       rec.Type,
			Repo:       rec.Repo,
			SHA256:     rec.SHA256,
			PayloadLen: uint64(rec.Size),
		}
		return writeRetained(cand.SegID, hdr, rec.Name, payload)
	})
	stats.rangeRequests += fetchStats.RangeRequests
	stats.bytesDownloaded += fetchStats.BytesRequested
	if err != nil {
		return fmt.Errorf("compact segment %s: %w", cand.SegID, err)
	}
	return nil
}

func (c *Compactor) repackCandidateFullStream(
	ctx context.Context,
	cand store.CompactCandidate,
	retained map[string]store.ObjectRecord,
	stats *compactRepackStats,
	writeRetained func(oldSegID string, hdr format.RSEGHeader, name string, payload io.Reader) error,
) error {
	scanStats, err := ScanSegment(ctx, c.dataRemote, cand.SegID, SegmentScanOptions{StopOnCorrupt: false}, func(rec SegmentRecord, payload io.Reader) error {
		key := store.ObjectKey(rec.Repo, rec.Type, rec.Name)
		if _, keep := retained[key]; !keep {
			if derr := drainPayload(payload); derr != nil {
				return fmt.Errorf("check object %s in segment %s: %w", store.ObjectLabel(rec.Repo, rec.Type, rec.Name), cand.SegID, derr)
			}
			return nil
		}
		hdr := format.RSEGHeader{
			Type:       rec.Type,
			Repo:       rec.Repo,
			SHA256:     rec.SHA256,
			PayloadLen: uint64(rec.Size),
		}
		return writeRetained(cand.SegID, hdr, rec.Name, payload)
	})
	if scanStats.ContentLength > 0 {
		stats.bytesDownloaded += scanStats.ContentLength
	} else if err == nil {
		stats.bytesDownloaded += cand.TotalBytes
	}
	return err
}

func copyAndVerifyPayload(dst io.Writer, src io.Reader, length uint64, expected [32]byte) error {
	hasher := sha256.New()
	bufPtr := getIOBuf()
	n, err := io.CopyBuffer(io.MultiWriter(dst, hasher), io.LimitReader(src, int64(length)), *bufPtr)
	putIOBuf(bufPtr)
	if err != nil {
		return err
	}
	if uint64(n) != length {
		return io.ErrUnexpectedEOF
	}
	if !subtleEqualHash(hasher.Sum(nil), expected[:]) {
		return ErrPayloadChecksumMismatch
	}
	return nil
}

func (c *Compactor) deleteReadyDrainingSegments(ctx context.Context, nowUnix int64) (deleted int, pinnedSkipped int, err error) {
	ready, err := c.store.DrainingSegmentsReady(ctx, nowUnix)
	if err != nil {
		return 0, 0, err
	}
	for _, segID := range ready {
		if !c.pins.TryMarkDeleting(segID) {
			pinnedSkipped++
			continue
		}
		if err := c.dataRemote.Delete(ctx, "/segments/"+segID+".seg"); err != nil {
			c.pins.UnmarkDeleting(segID)
			c.logger.Warn("draining segment removal failed", "segment", segID, "error", err)
			continue
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postUploadCommitGrace)
		merr := c.store.MarkSegmentDeleted(commitCtx, segID)
		cancel()
		c.pins.UnmarkDeleting(segID)
		if merr != nil {
			return deleted, pinnedSkipped, merr
		}
		c.flusher.MarkMetaDirty()
		deleted++
		c.logger.Info("draining segment removed", "segment", segID)
	}
	return deleted, pinnedSkipped, nil
}

func (c *Compactor) sweepOrphanSegments(ctx context.Context, now time.Time) (deleted int, skippedAge int, err error) {
	entries, err := c.dataRemote.List(ctx, "/segments")
	if errors.Is(err, remote.ErrNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("list segments on the data remote: %w", err)
	}
	known, err := c.store.KnownSegmentIDs(ctx)
	if err != nil {
		return 0, 0, err
	}

	for _, ent := range entries {
		segID, ok := strings.CutSuffix(ent.Name, ".seg")
		if !ok {
			continue
		}
		if _, ok := known[segID]; ok {
			continue
		}
		ts, err := format.ParseULIDTime(segID)
		if err != nil {
			continue
		}
		if now.Sub(ts) < c.orphanMinAge {
			skippedAge++
			continue
		}
		if err := c.dataRemote.Delete(ctx, "/segments/"+ent.Name); err != nil {
			c.logger.Warn("orphan segment removal failed", "file", ent.Name, "error", err)
			continue
		}
		deleted++
		c.logger.Info("orphan segment removed", "file", ent.Name)
	}
	return deleted, skippedAge, nil
}
