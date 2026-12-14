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
		return nil, errors.New("CompactorConfig missing required dependencies")
	}
	segMax := cfg.SegmentMaxSize
	if segMax <= 0 {
		segMax = defaultSegmentMaxSize
	}
	if cfg.TombstoneGrace < 0 {
		return nil, fmt.Errorf("TombstoneGrace must be non-negative, got %v", cfg.TombstoneGrace)
	}
	grace := cfg.TombstoneGrace
	if grace == 0 {
		grace = defaultTombstoneGrace
	}
	if math.IsNaN(cfg.CompactThreshold) || math.IsInf(cfg.CompactThreshold, 0) || cfg.CompactThreshold < 0 || cfg.CompactThreshold >= 1 {
		return nil, fmt.Errorf("CompactThreshold must be in [0, 1), got %v", cfg.CompactThreshold)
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
		return nil, fmt.Errorf("MinFreeDisk must be non-negative, got %d", cfg.MinFreeDisk)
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
		return nil, fmt.Errorf("RangeMaxGap must be non-negative, got %d", cfg.RangeMaxGap)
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
			if err := c.CompactOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				if errors.Is(err, ErrInsufficientDisk) {
					c.logger.Warn("periodic compaction skipped due to low disk headroom", "err", err)
				} else {
					c.logger.Error("periodic compaction failed", "err", err)
				}
			}
		}
	}
}

// CompactReport summarizes work performed and segments held back by safety gates during one compaction cycle.
type CompactReport struct {
	CandidatesFound       int `json:"candidates_found"`
	SegmentsRepacked      int `json:"segments_repacked"`
	NewSegments           int `json:"new_segments"`
	TombstonesPurged      int `json:"tombstones_purged"`
	DrainingDeleted       int `json:"draining_deleted"`
	OrphansDeleted        int `json:"orphans_deleted"`
	SkippedMinSegmentAge  int `json:"skipped_min_segment_age"`
	SkippedTombstoneGrace int `json:"skipped_tombstone_grace"`
	SkippedDrainDelay     int `json:"skipped_drain_delay"`
	SkippedPinnedDraining int `json:"skipped_pinned_draining"`
	SkippedOrphanMinAge   int `json:"skipped_orphan_min_age"`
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
		return report, fmt.Errorf("fence check before compaction: %w", err)
	}

	now := time.Now()
	graceCutoff := now.Add(-c.tombstoneGrace).Unix()
	minSegCreatedAt := now.Add(-c.minSegmentAge).Unix()

	candidates, err := c.store.CompactCandidates(ctx, minSegCreatedAt, graceCutoff, c.compactThreshold)
	if err != nil {
		return report, fmt.Errorf("query compact candidates: %w", err)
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
		return report, fmt.Errorf("publish meta before drain delete: %w", err)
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
		c.logger.Warn("count skipped compaction segments failed", "err", err)
	} else {
		report.SkippedMinSegmentAge = skipped.MinSegmentAge
		report.SkippedTombstoneGrace = skipped.TombstoneGrace
		report.SkippedDrainDelay = skipped.DrainDelay
	}

	c.logger.Info(
		"compaction sweep complete",
		"read_mode", c.readMode,
		"candidates", report.CandidatesFound,
		"repacked", report.SegmentsRepacked,
		"range_requests", repackStats.rangeRequests,
		"bytes_downloaded", repackStats.bytesDownloaded,
		"draining_deleted", report.DrainingDeleted,
		"orphans_deleted", report.OrphansDeleted,
		"skipped_min_age", report.SkippedMinSegmentAge,
		"skipped_tombstone_grace", report.SkippedTombstoneGrace,
		"skipped_drain_delay", report.SkippedDrainDelay,
		"skipped_orphan_age", report.SkippedOrphanMinAge,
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
			return fmt.Errorf("compaction scratch headroom check: %w", err)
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
			return fmt.Errorf("retained record %s/%s in %s exceeds int64 length", hdr.Type, name, oldSegID)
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
			return fmt.Errorf("copy/verify retained payload %s in %s: %w", store.ObjectKey(hdr.Repo, hdr.Type, name), oldSegID, copyErr)
		}
		if uint64(copied) != hdr.PayloadLen {
			return fmt.Errorf("short retained payload %s in %s: got %d bytes, want %d", store.ObjectKey(hdr.Repo, hdr.Type, name), oldSegID, copied, hdr.PayloadLen)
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
		return fmt.Errorf("range-fetch candidate segment %s: %w", cand.SegID, err)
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
	rc, contentLen, err := c.dataRemote.GetStream(ctx, "/segments/"+cand.SegID+".seg")
	if err != nil {
		return fmt.Errorf("stream candidate segment %s: %w", cand.SegID, err)
	}
	defer func() { _ = rc.Close() }()
	if contentLen > 0 {
		stats.bytesDownloaded += contentLen
	} else {
		stats.bytesDownloaded += cand.TotalBytes
	}

	for {
		hdr, err := format.ReadRSEGHeader(rc)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read RSEG header in %s: %w", cand.SegID, err)
		}
		if hdr.PayloadLen > math.MaxInt64 {
			return fmt.Errorf("record payload length %d overflows int64 in %s", hdr.PayloadLen, cand.SegID)
		}
		name := format.ObjectNameFromDigest(hdr.Type, hdr.SHA256)
		key := store.ObjectKey(hdr.Repo, hdr.Type, name)
		_, keep := retained[key]

		if !keep {
			if err := skipAndVerifyPayload(rc, hdr.PayloadLen, hdr.SHA256); err != nil {
				return fmt.Errorf("verify skipped payload %s in %s: %w", key, cand.SegID, err)
			}
			continue
		}

		vpr := newVerifyingPayloadReader(rc, int64(hdr.PayloadLen), hdr.SHA256, false)
		if err := writeRetained(cand.SegID, hdr, name, vpr); err != nil {
			return err
		}
		if err := vpr.DrainAndVerify(); err != nil {
			return fmt.Errorf("verify retained payload %s in %s: %w", key, cand.SegID, err)
		}
	}
}

func skipAndVerifyPayload(r io.Reader, length uint64, expected [32]byte) error {
	return copyAndVerifyPayload(io.Discard, r, length, expected)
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
			c.logger.Warn("failed to delete draining segment", "seg_id", segID, "err", err)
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
		c.logger.Info("deleted drained segment", "seg_id", segID)
	}
	return deleted, pinnedSkipped, nil
}

func (c *Compactor) sweepOrphanSegments(ctx context.Context, now time.Time) (deleted int, skippedAge int, err error) {
	entries, err := c.dataRemote.List(ctx, "/segments")
	if errors.Is(err, remote.ErrNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("list remote segments for orphan sweep: %w", err)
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
			c.logger.Warn("failed to delete orphan segment", "file", ent.Name, "err", err)
			continue
		}
		deleted++
		c.logger.Info("deleted crash-orphan segment", "file", ent.Name)
	}
	return deleted, skippedAge, nil
}
