package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"sync/atomic"
	"testing"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

type countingRangeRemote struct {
	*fullMemRemote
	getRangeCalls  atomic.Int64
	getStreamCalls atomic.Int64
	rangeBytes     atomic.Int64
	streamBytes    atomic.Int64
}

func newCountingRangeRemote() *countingRangeRemote {
	return &countingRangeRemote{fullMemRemote: newFullMemRemote()}
}

func (r *countingRangeRemote) GetRange(ctx context.Context, remotePath string, start, end int64) (io.ReadCloser, error) {
	r.getRangeCalls.Add(1)
	rc, err := r.fullMemRemote.GetRange(ctx, remotePath, start, end)
	if err != nil {
		return nil, err
	}
	r.rangeBytes.Add(end - start + 1)
	return rc, nil
}

func (r *countingRangeRemote) GetStream(ctx context.Context, remotePath string) (io.ReadCloser, int64, error) {
	r.getStreamCalls.Add(1)
	rc, sz, err := r.fullMemRemote.GetStream(ctx, remotePath)
	if err != nil {
		return nil, 0, err
	}
	if sz > 0 {
		r.streamBytes.Add(sz)
	}
	return rc, sz, nil
}

func makeTestSegmentWithRecords(t *testing.T, segID string, payloads [][]byte) ([]byte, []store.ObjectRecord) {
	t.Helper()
	var buf bytes.Buffer
	recs := make([]store.ObjectRecord, 0, len(payloads))
	for _, data := range payloads {
		sum := sha256.Sum256(data)
		hdr := format.RSEGHeader{
			Type:       format.TypeData,
			SHA256:     sum,
			PayloadLen: uint64(len(data)),
		}
		hdrBytes, err := hdr.EncodeBytes()
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(hdrBytes)
		payloadOffset := int64(buf.Len())
		buf.Write(data)
		recs = append(recs, store.ObjectRecord{
			Type:          format.TypeData,
			Name:          format.ObjectNameFromDigest(format.TypeData, sum),
			Size:          int64(len(data)),
			SHA256:        sum,
			SegID:         segID,
			PayloadOffset: payloadOffset,
		})
	}
	return buf.Bytes(), recs
}

func TestPlanSegmentRangesCoalescingBoundariesAndValidation(t *testing.T) {
	mkObj := func(name string, offset, size int64) store.ObjectRecord {
		return store.ObjectRecord{
			Type:          format.TypeData,
			Name:          name,
			SegID:         "seg-1",
			PayloadOffset: offset,
			Size:          size,
		}
	}

	// Out-of-order input with 0-byte objects and exact gap boundaries (gap == 100 merges; gap == 101 splits).
	input := []store.ObjectRecord{
		mkObj("c", 311, 50), // gap from b (end=209, next=210) is 101 -> new span
		mkObj("z2", 400, 0), // zero-byte
		mkObj("b", 160, 50), // gap from a (end=59, next=60) is 100 -> merges
		mkObj("z1", 5, 0),   // zero-byte
		mkObj("a", 10, 50),
	}
	origOrder := []string{input[0].Name, input[1].Name, input[2].Name, input[3].Name, input[4].Name}

	ranges, zeroByte, err := PlanSegmentRanges(input, 100)
	if err != nil {
		t.Fatalf("PlanSegmentRanges failed: %v", err)
	}
	// Verify caller slice was not mutated.
	for i, want := range origOrder {
		if input[i].Name != want {
			t.Fatalf("PlanSegmentRanges mutated caller slice at index %d: got %q, want %q", i, input[i].Name, want)
		}
	}

	if len(zeroByte) != 2 || zeroByte[0].Name != "z1" || zeroByte[1].Name != "z2" {
		t.Fatalf("unexpected zeroByte = %+v", zeroByte)
	}
	if len(ranges) != 2 {
		t.Fatalf("expected 2 coalesced ranges, got %d: %+v", len(ranges), ranges)
	}
	if ranges[0].Start != 10 || ranges[0].End != 209 || len(ranges[0].Objects) != 2 || ranges[0].Objects[0].Name != "a" || ranges[0].Objects[1].Name != "b" {
		t.Fatalf("unexpected range[0]: %+v", ranges[0])
	}
	if ranges[1].Start != 311 || ranges[1].End != 360 || len(ranges[1].Objects) != 1 || ranges[1].Objects[0].Name != "c" {
		t.Fatalf("unexpected range[1]: %+v", ranges[1])
	}

	// Zero maxGapBytes merges only strictly contiguous objects (gap == 0).
	contiguous := []store.ObjectRecord{mkObj("x", 0, 10), mkObj("y", 10, 5), mkObj("z", 16, 4)}
	rangesZeroGap, _, err := PlanSegmentRanges(contiguous, 0)
	if err != nil {
		t.Fatalf("PlanSegmentRanges(maxGap=0) failed: %v", err)
	}
	if len(rangesZeroGap) != 2 || rangesZeroGap[0].Start != 0 || rangesZeroGap[0].End != 14 || rangesZeroGap[1].Start != 16 || rangesZeroGap[1].End != 19 {
		t.Fatalf("unexpected zero-gap ranges: %+v", rangesZeroGap)
	}

	invalidCases := []struct {
		name   string
		objs   []store.ObjectRecord
		maxGap int64
	}{
		{"negative maxGap", []store.ObjectRecord{mkObj("a", 0, 10)}, -1},
		{"negative size", []store.ObjectRecord{mkObj("a", 0, -1)}, 0},
		{"negative offset", []store.ObjectRecord{mkObj("a", -5, 10)}, 0},
		{"offset+size overflow", []store.ObjectRecord{mkObj("a", math.MaxInt64-5, 10)}, 0},
		{"overlapping objects", []store.ObjectRecord{mkObj("a", 10, 20), mkObj("b", 25, 10)}, 0},
		{"mixed segment IDs", []store.ObjectRecord{
			{Type: format.TypeData, Name: "a", SegID: "seg-1", PayloadOffset: 0, Size: 10},
			{Type: format.TypeData, Name: "b", SegID: "seg-2", PayloadOffset: 20, Size: 10},
		}, 100},
	}
	for _, tc := range invalidCases {
		if _, _, err := PlanSegmentRanges(tc.objs, tc.maxGap); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestFetchSegmentObjectsCoalescesGapsAndVerifiesPayloads(t *testing.T) {
	ctx := context.Background()
	segID := format.NewULID()

	// Layout: [keepA 1KB] [deadSmall 2KB] [keepB 1KB] [deadHuge 32KB] [keepC 1KB] [zeroKeep 0B]
	// With MaxGapBytes = 4KB: keepA + keepB merge (gap ~2KB+48B), deadHuge is skipped, keepC is a 2nd range, zeroKeep uses 0 remote I/O.
	keepA := bytes.Repeat([]byte("A"), 1024)
	deadSmall := bytes.Repeat([]byte("x"), 2048)
	keepB := bytes.Repeat([]byte("B"), 1024)
	deadHuge := bytes.Repeat([]byte("y"), 32*1024)
	keepC := bytes.Repeat([]byte("C"), 1024)
	zeroKeep := []byte{}

	segBytes, recs := makeTestSegmentWithRecords(t, segID, [][]byte{keepA, deadSmall, keepB, deadHuge, keepC, zeroKeep})
	rem := newCountingRangeRemote()
	if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBytes)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segBytes)), nil
	}); err != nil {
		t.Fatal(err)
	}

	wantObjs := []store.ObjectRecord{recs[4], recs[0], recs[5], recs[2]} // intentionally unsorted
	got := make(map[string][]byte)
	pins := NewReaderPins()

	stats, err := FetchSegmentObjects(ctx, rem, segID, wantObjs, SegmentFetchOptions{
		MaxGapBytes: 4096,
		Pins:        pins,
	}, func(rec store.ObjectRecord, payload io.Reader) error {
		data, rerr := io.ReadAll(payload)
		if rerr != nil {
			return rerr
		}
		got[rec.Name] = data
		return nil
	})
	if err != nil {
		t.Fatalf("FetchSegmentObjects failed: %v", err)
	}

	if stats.ObjectsFetched != 4 || stats.RangeRequests != 2 || stats.PayloadBytes != 3072 {
		t.Fatalf("unexpected stats = %+v", stats)
	}
	if rem.getRangeCalls.Load() != 2 || rem.getStreamCalls.Load() != 0 {
		t.Fatalf("remote calls: GetRange=%d GetStream=%d, want 2 and 0", rem.getRangeCalls.Load(), rem.getStreamCalls.Load())
	}
	if rem.rangeBytes.Load() >= int64(len(segBytes))/2 {
		t.Fatalf("expected range bytes (%d) well below full segment size (%d)", rem.rangeBytes.Load(), len(segBytes))
	}
	if !bytes.Equal(got[recs[0].Name], keepA) || !bytes.Equal(got[recs[2].Name], keepB) || !bytes.Equal(got[recs[4].Name], keepC) || len(got[recs[5].Name]) != 0 {
		t.Fatalf("fetched payloads did not match expected data")
	}
	// Pin must be released after fetch.
	if !pins.TryMarkDeleting(segID) {
		t.Fatal("expected ReaderPins to be released after FetchSegmentObjects")
	}
}

func TestFetchSegmentObjectsZeroByteSkipsRemoteAndPins(t *testing.T) {
	ctx := context.Background()
	segID := format.NewULID()
	rem := newCountingRangeRemote()
	pins := NewReaderPins()
	// Mark segment deleting; 0-byte objects should still succeed without touching remote or pins.
	if !pins.TryMarkDeleting(segID) {
		t.Fatal("TryMarkDeleting failed")
	}

	zeroRec := store.ObjectRecord{
		Type:          format.TypeData,
		Name:          format.ObjectNameFromDigest(format.TypeData, emptyPayloadSHA256),
		Size:          0,
		SHA256:        emptyPayloadSHA256,
		SegID:         segID,
		PayloadOffset: 48,
	}

	called := 0
	stats, err := FetchSegmentObjects(ctx, rem, segID, []store.ObjectRecord{zeroRec}, SegmentFetchOptions{Pins: pins}, func(_ store.ObjectRecord, r io.Reader) error {
		called++
		b, err := io.ReadAll(r)
		if err != nil || len(b) != 0 {
			t.Fatalf("zero-byte read got len=%d err=%v", len(b), err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FetchSegmentObjects(zero-byte) failed: %v", err)
	}
	if called != 1 || stats.ObjectsFetched != 1 || stats.RangeRequests != 0 || rem.getRangeCalls.Load() != 0 {
		t.Fatalf("unexpected zero-byte fetch result: called=%d stats=%+v getRange=%d", called, stats, rem.getRangeCalls.Load())
	}

	// Bad zero-byte checksum must fail.
	badZero := zeroRec
	badZero.SHA256[0] ^= 0xff
	if _, err := FetchSegmentObjects(ctx, rem, segID, []store.ObjectRecord{badZero}, SegmentFetchOptions{}, func(_ store.ObjectRecord, _ io.Reader) error {
		return nil
	}); !errors.Is(err, ErrPayloadChecksumMismatch) {
		t.Fatalf("bad zero-byte err = %v, want ErrPayloadChecksumMismatch", err)
	}
}

func TestFetchSegmentObjectsRejectsDeletingSegmentAndCorruptPayload(t *testing.T) {
	ctx := context.Background()
	segID := format.NewULID()
	payload := bytes.Repeat([]byte("Z"), 2048)
	segBytes, recs := makeTestSegmentWithRecords(t, segID, [][]byte{payload})

	rem := newCountingRangeRemote()
	if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBytes)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segBytes)), nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Segment already marked deleting returns ErrSegmentDeleting without remote I/O or partial zero-byte delivery.
	pins := NewReaderPins()
	pins.TryMarkDeleting(segID)
	mixedWithZero := append([]store.ObjectRecord{{
		Type:          format.TypeData,
		Name:          format.ObjectNameFromDigest(format.TypeData, emptyPayloadSHA256),
		Size:          0,
		SHA256:        emptyPayloadSHA256,
		SegID:         segID,
		PayloadOffset: 0,
	}}, recs...)
	consumeCalls := 0
	if _, err := FetchSegmentObjects(ctx, rem, segID, mixedWithZero, SegmentFetchOptions{Pins: pins}, func(_ store.ObjectRecord, _ io.Reader) error {
		consumeCalls++
		return nil
	}); !errors.Is(err, ErrSegmentDeleting) {
		t.Fatalf("deleting segment err = %v, want ErrSegmentDeleting", err)
	}
	if consumeCalls != 0 || rem.getRangeCalls.Load() != 0 {
		t.Fatalf("expected 0 consume and 0 GetRange calls when segment is deleting, got consume=%d getRange=%d", consumeCalls, rem.getRangeCalls.Load())
	}

	// 2. Corrupt remote payload fails SHA-256 BEFORE consume observes io.EOF.
	corruptBytes := append([]byte(nil), segBytes...)
	corruptBytes[len(corruptBytes)-1] ^= 0x01
	if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(corruptBytes)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(corruptBytes)), nil
	}); err != nil {
		t.Fatal(err)
	}

	var consumeErr error
	_, err := FetchSegmentObjects(ctx, rem, segID, recs, SegmentFetchOptions{}, func(_ store.ObjectRecord, r io.Reader) error {
		_, consumeErr = io.ReadAll(r)
		return consumeErr
	})
	if !errors.Is(consumeErr, ErrPayloadChecksumMismatch) || !errors.Is(err, ErrPayloadChecksumMismatch) {
		t.Fatalf("corrupt payload consumeErr=%v err=%v, want ErrPayloadChecksumMismatch", consumeErr, err)
	}

	// 3. Even if consume returns nil without reading payload, DrainAndVerify still catches corruption.
	_, err = FetchSegmentObjects(ctx, rem, segID, recs, SegmentFetchOptions{}, func(_ store.ObjectRecord, _ io.Reader) error {
		return nil
	})
	if !errors.Is(err, ErrPayloadChecksumMismatch) {
		t.Fatalf("early-return consume corrupt payload err=%v, want ErrPayloadChecksumMismatch", err)
	}
}

func TestScanSegmentSkipVerifyCorruptionAndFatalCallbackErrors(t *testing.T) {
	ctx := context.Background()
	segID := format.NewULID()
	p1 := bytes.Repeat([]byte("A"), 1024)
	p2 := bytes.Repeat([]byte("B"), 2048)
	p3 := bytes.Repeat([]byte("C"), 512)
	segBytes, recs := makeTestSegmentWithRecords(t, segID, [][]byte{p1, p2, p3})

	rem := newFullMemRemote()
	if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBytes)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segBytes)), nil
	}); err != nil {
		t.Fatal(err)
	}
	// Non-ULID file should be ignored by ListSegmentIDs.
	_ = rem.Put(ctx, "/segments/not-a-ulid.seg", 3, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("xyz"))), nil
	})

	ids, err := ListSegmentIDs(ctx, rem, nil)
	if err != nil || len(ids) != 1 || ids[0] != segID {
		t.Fatalf("ListSegmentIDs = (%v, %v), want [%s]", ids, err, segID)
	}

	// 1. Fast-skip (return nil without reading) vs read-and-verify vs drainPayload.
	var readP2 []byte
	stats, err := ScanSegment(ctx, rem, segID, SegmentScanOptions{}, func(rec SegmentRecord, payload io.Reader) error {
		switch rec.Name {
		case recs[0].Name:
			return nil // unverified fast-skip
		case recs[1].Name:
			b, rerr := io.ReadAll(payload)
			if rerr != nil {
				return rerr
			}
			readP2 = b
			return nil
		default:
			return drainPayload(payload) // verified skip
		}
	})
	if err != nil || stats.Warning != nil || stats.RecordsVisited != 3 || stats.ValidBytes != int64(len(segBytes)) {
		t.Fatalf("ScanSegment clean = (%+v, %v), want 3 records, %d bytes, nil warn/err", stats, err, len(segBytes))
	}
	if !bytes.Equal(readP2, p2) {
		t.Fatal("ScanSegment readP2 mismatch")
	}

	// 2. Corrupt 2nd payload: StopOnCorrupt=true returns Warning and ValidBytes up to record 1;
	// StopOnCorrupt=false returns fatal ErrPayloadChecksumMismatch.
	corrupt := append([]byte(nil), segBytes...)
	corrupt[recs[1].PayloadOffset] ^= 0xff
	if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(corrupt)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(corrupt)), nil
	}); err != nil {
		t.Fatal(err)
	}

	softStats, err := ScanSegment(ctx, rem, segID, SegmentScanOptions{StopOnCorrupt: true}, func(_ SegmentRecord, payload io.Reader) error {
		return drainPayload(payload)
	})
	if err != nil || softStats.Warning == nil || softStats.RecordsVisited != 1 || softStats.ValidBytes != recs[0].PayloadOffset+recs[0].Size {
		t.Fatalf("ScanSegment(StopOnCorrupt=true) = (%+v, %v), want warning after 1st record", softStats, err)
	}

	if _, err := ScanSegment(ctx, rem, segID, SegmentScanOptions{StopOnCorrupt: false}, func(_ SegmentRecord, payload io.Reader) error {
		return drainPayload(payload)
	}); !errors.Is(err, ErrPayloadChecksumMismatch) {
		t.Fatalf("ScanSegment(StopOnCorrupt=false) err = %v, want ErrPayloadChecksumMismatch", err)
	}

	// 3. Caller-originated error is ALWAYS fatal even when StopOnCorrupt=true.
	sentinel := errors.New("destination disk full")
	if _, err := ScanSegment(ctx, rem, segID, SegmentScanOptions{StopOnCorrupt: true}, func(_ SegmentRecord, _ io.Reader) error {
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("ScanSegment caller error = %v, want %v", err, sentinel)
	}
}
