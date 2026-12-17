package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

// DefaultSegmentRangeMaxGap is the default maximum dead-byte gap bridged when coalescing
// nearby object reads inside a single remote segment.
const DefaultSegmentRangeMaxGap int64 = 1 << 20 // 1 MiB

var (
	// ErrSegmentDeleting indicates a remote segment is marked for deletion and cannot be pinned.
	ErrSegmentDeleting = errors.New("segment is being removed")
	// ErrPayloadChecksumMismatch indicates a streamed object payload failed SHA-256 verification.
	ErrPayloadChecksumMismatch = errors.New("SHA-256 mismatch")
)

var emptyPayloadSHA256 = sha256.Sum256(nil)

// SegmentByteRange describes a coalesced inclusive byte span [Start, End] inside a single segment
// together with the non-empty objects contained in offset order.
type SegmentByteRange struct {
	Start   int64
	End     int64
	Objects []store.ObjectRecord
}

// SegmentFetchOptions configures FetchSegmentObjects.
type SegmentFetchOptions struct {
	// MaxGapBytes caps the dead-byte gap bridged between consecutive objects.
	// Zero selects DefaultSegmentRangeMaxGap; negative values are rejected.
	MaxGapBytes int64
	// Pins optionally pins segID against concurrent DRAINING deletion for the duration of remote I/O.
	Pins *ReaderPins
}

// SegmentFetchStats summarizes remote I/O performed by FetchSegmentObjects.
type SegmentFetchStats struct {
	ObjectsFetched int
	RangeRequests  int
	BytesRequested int64
	PayloadBytes   int64
}

// PlanSegmentRanges sorts objects by PayloadOffset and greedily coalesces non-empty objects
// whose inter-object gap is at most maxGapBytes. Zero-byte objects are returned separately
// so callers can verify and deliver them without issuing remote GetRange calls.
func PlanSegmentRanges(objects []store.ObjectRecord, maxGapBytes int64) (ranges []SegmentByteRange, zeroByte []store.ObjectRecord, err error) {
	if maxGapBytes < 0 {
		return nil, nil, fmt.Errorf("range read gap must not be negative, got %d", maxGapBytes)
	}
	if len(objects) == 0 {
		return nil, nil, nil
	}

	var nonEmpty []store.ObjectRecord
	var expectedSegID string
	for _, rec := range objects {
		if rec.Size < 0 {
			return nil, nil, fmt.Errorf("object %s/%s has negative size %d", rec.Type, rec.Name, rec.Size)
		}
		if rec.PayloadOffset < 0 {
			return nil, nil, fmt.Errorf("object %s/%s has a negative offset %d", rec.Type, rec.Name, rec.PayloadOffset)
		}
		if rec.PayloadOffset > math.MaxInt64-rec.Size {
			return nil, nil, fmt.Errorf("object %s/%s byte range overflows int64", rec.Type, rec.Name)
		}
		if rec.SegID != "" {
			if expectedSegID == "" {
				expectedSegID = rec.SegID
			} else if rec.SegID != expectedSegID {
				return nil, nil, fmt.Errorf("mixed segment IDs %q and %q in range plan", expectedSegID, rec.SegID)
			}
		}
		if rec.Size == 0 {
			zeroByte = append(zeroByte, rec)
		} else {
			nonEmpty = append(nonEmpty, rec)
		}
	}

	compareObjects := func(a, b store.ObjectRecord) int {
		return cmp.Or(
			cmp.Compare(a.PayloadOffset, b.PayloadOffset),
			cmp.Compare(a.Repo, b.Repo),
			cmp.Compare(a.Type, b.Type),
			cmp.Compare(a.Name, b.Name),
		)
	}
	slices.SortFunc(zeroByte, compareObjects)
	slices.SortFunc(nonEmpty, compareObjects)

	for _, rec := range nonEmpty {
		recEnd := rec.PayloadOffset + rec.Size - 1
		if len(ranges) == 0 {
			ranges = append(ranges, SegmentByteRange{
				Start:   rec.PayloadOffset,
				End:     recEnd,
				Objects: []store.ObjectRecord{rec},
			})
			continue
		}

		curr := &ranges[len(ranges)-1]
		prevEndExclusive := curr.End + 1
		if rec.PayloadOffset < prevEndExclusive {
			return nil, nil, fmt.Errorf("overlapping object %s/%s at offset %d (previous range ends at %d)", rec.Type, rec.Name, rec.PayloadOffset, curr.End)
		}
		gap := rec.PayloadOffset - prevEndExclusive
		if gap <= maxGapBytes {
			curr.End = recEnd
			curr.Objects = append(curr.Objects, rec)
			continue
		}
		ranges = append(ranges, SegmentByteRange{
			Start:   rec.PayloadOffset,
			End:     recEnd,
			Objects: []store.ObjectRecord{rec},
		})
	}

	return ranges, zeroByte, nil
}

// FetchSegmentObjects streams a set of objects belonging to segID using gap-coalesced GetRange calls,
// verifying each payload's SHA-256 before delivering io.EOF to consume.
func FetchSegmentObjects(
	ctx context.Context,
	dataRemote remote.RemoteStore,
	segID string,
	objects []store.ObjectRecord,
	opts SegmentFetchOptions,
	consume func(rec store.ObjectRecord, payload io.Reader) error,
) (SegmentFetchStats, error) {
	var stats SegmentFetchStats
	if segID == "" {
		return stats, errors.New("segment ID must not be empty")
	}
	if dataRemote == nil {
		return stats, errors.New("no data remote given")
	}
	if consume == nil {
		return stats, errors.New("no object handler given")
	}
	if opts.MaxGapBytes < 0 {
		return stats, fmt.Errorf("range read gap must not be negative, got %d", opts.MaxGapBytes)
	}
	maxGap := opts.MaxGapBytes
	if maxGap == 0 {
		maxGap = DefaultSegmentRangeMaxGap
	}

	for _, rec := range objects {
		if rec.SegID != "" && rec.SegID != segID {
			return stats, fmt.Errorf("object %s/%s belongs to segment %q, want %q", rec.Type, rec.Name, rec.SegID, segID)
		}
	}

	ranges, zeroByte, err := PlanSegmentRanges(objects, maxGap)
	if err != nil {
		return stats, err
	}

	if len(ranges) > 0 && opts.Pins != nil {
		if !opts.Pins.Acquire(segID) {
			return stats, fmt.Errorf("%w: %s", ErrSegmentDeleting, segID)
		}
		defer opts.Pins.Release(segID)
	}

	for _, rec := range zeroByte {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if rec.SHA256 != emptyPayloadSHA256 {
			return stats, fmt.Errorf("empty object %s/%s in segment %s: %w", rec.Type, rec.Name, segID, ErrPayloadChecksumMismatch)
		}
		if err := consume(rec, bytes.NewReader(nil)); err != nil {
			return stats, err
		}
		stats.ObjectsFetched++
	}

	if len(ranges) == 0 {
		return stats, nil
	}

	remotePath := "/segments/" + segID + ".seg"
	for _, span := range ranges {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := fetchSegmentSpan(ctx, dataRemote, remotePath, segID, span, &stats, consume); err != nil {
			return stats, err
		}
	}

	return stats, nil
}

func fetchSegmentSpan(
	ctx context.Context,
	dataRemote remote.RemoteStore,
	remotePath string,
	segID string,
	span SegmentByteRange,
	stats *SegmentFetchStats,
	consume func(rec store.ObjectRecord, payload io.Reader) error,
) error {
	rc, err := dataRemote.GetRange(ctx, remotePath, span.Start, span.End)
	if err != nil {
		return fmt.Errorf("%w: %w", errRemoteRead, err)
	}
	defer func() { _ = rc.Close() }()

	stats.RangeRequests++
	stats.BytesRequested += span.End - span.Start + 1

	cursor := span.Start
	for _, rec := range span.Objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if gap := rec.PayloadOffset - cursor; gap > 0 {
			if err := discardRemoteBytes(rc, gap); err != nil {
				return fmt.Errorf("skip %d bytes before object %s/%s in segment %s: %w", gap, rec.Type, rec.Name, segID, err)
			}
			cursor += gap
		}

		vpr := newVerifyingPayloadReader(rc, rec.Size, rec.SHA256, true)
		if err := consume(rec, vpr); err != nil {
			return err
		}
		if err := vpr.DrainAndVerify(); err != nil {
			return fmt.Errorf("check object %s/%s in segment %s: %w", rec.Type, rec.Name, segID, err)
		}

		cursor += rec.Size
		stats.ObjectsFetched++
		stats.PayloadBytes += rec.Size
	}
	return nil
}

func discardRemoteBytes(r io.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	bufPtr := getIOBuf()
	copied, err := io.CopyBuffer(io.Discard, io.LimitReader(r, n), *bufPtr)
	putIOBuf(bufPtr)
	if err != nil {
		return fmt.Errorf("%w: %w", errRemoteRead, err)
	}
	if copied != n {
		return fmt.Errorf("%w: %w", errRemoteRead, io.ErrUnexpectedEOF)
	}
	return nil
}

// SegmentRecord describes a single RSEG record header discovered while sequentially scanning a segment.
type SegmentRecord struct {
	SegID         string
	Repo          string
	Type          format.ObjectType
	Name          string
	Size          int64
	SHA256        [32]byte
	RecordOffset  int64
	PayloadOffset int64
}

// SegmentScanOptions configures ScanSegment.
type SegmentScanOptions struct {
	// StopOnCorrupt converts mid-stream header/payload corruption or truncation into
	// SegmentScanStats.Warning and returns a nil error instead of failing the scan.
	// Stream-open errors, context cancellation, and caller-originated errors always fail.
	StopOnCorrupt bool
}

// SegmentScanStats summarizes a sequential ScanSegment pass.
type SegmentScanStats struct {
	RecordsVisited int
	ValidBytes     int64
	ContentLength  int64
	Warning        error
}

// ListSegmentIDs lists remote /segments/ and returns valid ULID segment IDs sorted chronologically.
func ListSegmentIDs(ctx context.Context, dataRemote remote.RemoteStore, logger *slog.Logger) ([]string, error) {
	if dataRemote == nil {
		return nil, errors.New("no data remote given")
	}
	entries, err := dataRemote.List(ctx, "/segments")
	if errors.Is(err, remote.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list segments on the data remote: %w", err)
	}
	return sortedRemoteSegmentIDs(entries, logger), nil
}

// ScanSegment streams /segments/<segID>.seg sequentially via GetStream, parsing RSEG headers
// and invoking visit for each record with a SHA-256 verifying payload reader.
//
// Skip vs. verify contract for visit:
//   - Reading payload to EOF (or calling drainPayload(payload)) verifies SHA-256.
//   - Returning nil without reading payload fast-discards the payload bytes without hashing.
//   - Partial reads followed by nil are drained and verified before advancing to the next record.
func ScanSegment(
	ctx context.Context,
	dataRemote remote.RemoteStore,
	segID string,
	opts SegmentScanOptions,
	visit func(rec SegmentRecord, payload io.Reader) error,
) (SegmentScanStats, error) {
	var stats SegmentScanStats
	if segID == "" {
		return stats, errors.New("segment ID must not be empty")
	}
	if dataRemote == nil {
		return stats, errors.New("no data remote given")
	}
	if visit == nil {
		return stats, errors.New("no object handler given")
	}

	rc, contentLen, err := dataRemote.GetStream(ctx, "/segments/"+segID+".seg")
	if err != nil {
		return stats, fmt.Errorf("read segment %s: %w", segID, err)
	}
	defer func() { _ = rc.Close() }()
	stats.ContentLength = contentLen

	handleWireErr := func(wireErr error) (SegmentScanStats, error) {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if opts.StopOnCorrupt {
			stats.Warning = wireErr
			return stats, nil
		}
		return stats, wireErr
	}

	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		hdr, rerr := format.ReadRSEGHeader(rc)
		if errors.Is(rerr, io.EOF) {
			return stats, nil
		}
		if rerr != nil {
			return handleWireErr(fmt.Errorf("corrupt or truncated record header in segment %s at offset %d: %w", segID, offset, rerr))
		}
		hdrSize := int64(hdr.HeaderSize())
		if hdr.PayloadLen > math.MaxInt64 || offset > math.MaxInt64-hdrSize || offset+hdrSize > math.MaxInt64-int64(hdr.PayloadLen) {
			return handleWireErr(fmt.Errorf("invalid object length %d in segment %s at offset %d", hdr.PayloadLen, segID, offset))
		}

		payloadLen := int64(hdr.PayloadLen)
		payloadOffset := offset + hdrSize
		rec := SegmentRecord{
			SegID:         segID,
			Repo:          hdr.Repo,
			Type:          hdr.Type,
			Name:          format.ObjectNameFromDigest(hdr.Type, hdr.SHA256),
			Size:          payloadLen,
			SHA256:        hdr.SHA256,
			RecordOffset:  offset,
			PayloadOffset: payloadOffset,
		}

		vpr := newVerifyingPayloadReader(rc, payloadLen, hdr.SHA256, true)
		visitErr := visit(rec, vpr)
		if visitErr != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			if payloadErr := vpr.Err(); payloadErr != nil && errors.Is(visitErr, payloadErr) {
				return handleWireErr(fmt.Errorf("corrupt or truncated object %s/%s in segment %s at offset %d: %w", rec.Type, rec.Name, segID, payloadOffset, visitErr))
			}
			return stats, visitErr
		}

		if !vpr.Touched() {
			if payloadLen > 0 {
				if derr := discardRemoteBytes(rc, payloadLen); derr != nil {
					return handleWireErr(fmt.Errorf("truncated object %s/%s in segment %s at offset %d: %w", rec.Type, rec.Name, segID, payloadOffset, derr))
				}
			}
		} else if derr := vpr.DrainAndVerify(); derr != nil {
			return handleWireErr(fmt.Errorf("corrupt or truncated object %s/%s in segment %s at offset %d: %w", rec.Type, rec.Name, segID, payloadOffset, derr))
		}

		offset = payloadOffset + payloadLen
		stats.RecordsVisited++
		stats.ValidBytes = offset
	}
}

func drainPayload(r io.Reader) error {
	bufPtr := getIOBuf()
	_, err := io.CopyBuffer(io.Discard, r, *bufPtr)
	putIOBuf(bufPtr)
	return err
}

func sortedRemoteSegmentIDs(entries []remote.RemoteEntry, logger *slog.Logger) []string {
	var segIDs []string
	for _, ent := range entries {
		segID, ok := strings.CutSuffix(ent.Name, ".seg")
		if !ok {
			continue
		}
		if _, err := format.ParseULIDTime(segID); err != nil {
			if logger != nil {
				logger.Warn("unrecognized segment file skipped", "file", ent.Name)
			}
			continue
		}
		segIDs = append(segIDs, segID)
	}
	slices.Sort(segIDs)
	return segIDs
}

// verifyingPayloadReader reads exactly size bytes from r, computing SHA-256 incrementally
// and verifying against expected before returning io.EOF.
type verifyingPayloadReader struct {
	r             io.Reader
	hasher        hash.Hash
	expected      [32]byte
	remaining     int64
	wrapRemoteErr bool
	touched       bool
	done          bool
	finalErr      error
}

func newVerifyingPayloadReader(r io.Reader, size int64, expected [32]byte, wrapRemoteErr bool) *verifyingPayloadReader {
	return &verifyingPayloadReader{
		r:             r,
		hasher:        sha256.New(),
		expected:      expected,
		remaining:     size,
		wrapRemoteErr: wrapRemoteErr,
	}
}

func (v *verifyingPayloadReader) Touched() bool {
	return v.touched
}

func (v *verifyingPayloadReader) Err() error {
	if !v.done || errors.Is(v.finalErr, io.EOF) {
		return nil
	}
	return v.finalErr
}

func (v *verifyingPayloadReader) Read(p []byte) (int, error) {
	v.touched = true
	if v.done {
		return 0, v.finalErr
	}
	if v.remaining == 0 {
		return 0, v.finalize()
	}

	readBuf := p
	if int64(len(readBuf)) > v.remaining {
		readBuf = p[:v.remaining]
	}

	n, err := v.r.Read(readBuf)
	if n > 0 {
		_, _ = v.hasher.Write(readBuf[:n])
		v.remaining -= int64(n)
	}

	if v.remaining == 0 {
		return n, v.finalize()
	}

	if err != nil {
		v.done = true
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		if v.wrapRemoteErr {
			err = fmt.Errorf("%w: %w", errRemoteRead, err)
		}
		v.finalErr = err
		return n, err
	}

	return n, nil
}

func (v *verifyingPayloadReader) finalize() error {
	v.done = true
	if !subtleEqualHash(v.hasher.Sum(nil), v.expected[:]) {
		v.finalErr = ErrPayloadChecksumMismatch
		return v.finalErr
	}
	v.finalErr = io.EOF
	return io.EOF
}

// DrainAndVerify drains any unread payload bytes and ensures SHA-256 verification succeeded.
func (v *verifyingPayloadReader) DrainAndVerify() error {
	if v.done {
		if errors.Is(v.finalErr, io.EOF) {
			return nil
		}
		return v.finalErr
	}
	bufPtr := getIOBuf()
	_, err := io.CopyBuffer(io.Discard, v, *bufPtr)
	putIOBuf(bufPtr)
	if err != nil {
		return err
	}
	if !v.done {
		if ferr := v.finalize(); !errors.Is(ferr, io.EOF) {
			return ferr
		}
	}
	if errors.Is(v.finalErr, io.EOF) {
		return nil
	}
	return v.finalErr
}
