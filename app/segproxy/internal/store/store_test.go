package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

func TestStoreOpenPragmasAndLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := AcquireLock(dir)
	if err != nil {
		t.Fatalf("AcquireLock failed: %v", err)
	}
	defer func() { _ = lock.Release() }()

	if _, err := AcquireLock(dir); err == nil {
		t.Fatal("expected second AcquireLock on same dir to fail")
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	for i := range 6 {
		var queryOnly int
		if err := st.reader.QueryRowContext(ctx, `PRAGMA query_only;`).Scan(&queryOnly); err != nil {
			t.Fatalf("PRAGMA query_only failed: %v", err)
		}
		if queryOnly != 1 {
			t.Fatalf("reader conn %d query_only = %d, want 1", i, queryOnly)
		}
		if _, err := st.reader.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('bad', '1')`); err == nil {
			t.Fatal("expected write on query_only reader pool to fail")
		}
	}
}

func TestStoreObjectLifecycleAndDeleteWhileFlushing(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	h1 := sha256.Sum256([]byte("pack-1"))
	n1 := hex.EncodeToString(h1[:])

	res, err := st.UpsertStagedObject(ctx, "", format.TypeData, n1, 6, h1, "data-"+n1+".1", 100)
	if err != nil || res.Status != UpsertStaged || res.Gen != 1 {
		t.Fatalf("UpsertStagedObject = %+v, err=%v", res, err)
	}

	// Idempotent re-POST of identical hash while ACTIVE.
	res2, err := st.UpsertStagedObject(ctx, "", format.TypeData, n1, 6, h1, "data-"+n1+".tmp", 101)
	if err != nil || res2.Status != UpsertIdempotent {
		t.Fatalf("idempotent re-POST = %+v, err=%v", res2, err)
	}

	// Conflict when config already exists and is ACTIVE.
	cfgSum := sha256.Sum256([]byte("cfg1"))
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeConfig, "config", 4, cfgSum, "config.1", 100); err != nil {
		t.Fatal(err)
	}
	cfgSum2 := sha256.Sum256([]byte("cfg2"))
	if resCfg, err := st.UpsertStagedObject(ctx, "", format.TypeConfig, "config", 4, cfgSum2, "config.2", 102); err != nil || resCfg.Status != UpsertConflict {
		t.Fatalf("duplicate config = %+v, err=%v", resCfg, err)
	}

	// Claim batch for flush (moves STAGED -> FLUSHING).
	batch, err := st.ClaimStagedBatch(ctx, 0, 1024*1024, false)
	if err != nil || len(batch) != 2 {
		t.Fatalf("ClaimStagedBatch = %d, err=%v", len(batch), err)
	}
	if batch[0].Type != format.TypeConfig || batch[1].Type != format.TypeData {
		t.Fatalf("unexpected RSEG batch order: %+v", batch)
	}

	// Delete data pack WHILE FLUSHING -> becomes TOMBSTONED, sync_state stays FLUSHING.
	delRes, err := st.DeleteObject(ctx, "", format.TypeData, n1, 150)
	if err != nil || delRes.Outcome != DeleteTombstoned {
		t.Fatalf("DeleteObject while flushing = %+v, err=%v", delRes, err)
	}

	// Re-POST while FLUSHING & TOMBSTONED bumps gen and supersedes in-flight flush.
	h1b := sha256.Sum256([]byte("pack-1"))
	resSupersede, err := st.UpsertStagedObject(ctx, "", format.TypeData, n1, 6, h1b, "data-"+n1+".2", 155)
	if err != nil || resSupersede.Status != UpsertStaged || resSupersede.Gen != 2 {
		t.Fatalf("supersede while flushing = %+v, err=%v", resSupersede, err)
	}

	// Old flush commits gen=1: must update config (gen=1), NOT touch n1 (gen=2)!
	segID := format.NewULID()
	outcomes, err := st.CommitFlushedSegment(ctx, segID, 200, 160, []FlushedItemPlacement{
		{Type: format.TypeConfig, Name: "config", Gen: 1, StagingName: "config.1", PayloadOffset: 48},
		{Type: format.TypeData, Name: n1, Gen: 1, StagingName: "data-" + n1 + ".1", PayloadOffset: 100},
	})
	if len(outcomes) != 2 || outcomes[0].Name != "config" || outcomes[0].Superseded || !outcomes[1].Superseded {
		t.Fatalf("CommitFlushedSegment outcomes = %+v, err=%v", outcomes, err)
	}
	rec1, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, n1)
	if err != nil || !ok || rec1.SyncState != "STAGED" || rec1.Gen != 2 {
		t.Fatalf("expected superseded n1 to stay STAGED gen=2, got %+v ok=%v err=%v", rec1, ok, err)
	}

	// Delete STAGED data and STAGED metadata both mark TOMBSTONED while preserving staging state.
	delStaged, err := st.DeleteObject(ctx, "", format.TypeData, n1, 165)
	if err != nil || delStaged.Outcome != DeleteTombstoned || delStaged.Size != 6 {
		t.Fatalf("Delete STAGED data = %+v, err=%v", delStaged, err)
	}
	if _, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, n1); err != nil || ok {
		t.Fatalf("tombstoned STAGED data should not be active: ok=%v err=%v", ok, err)
	}
	tombDataRec, ok, err := st.LookupObjectAnyState(ctx, "", format.TypeData, n1)
	if err != nil || !ok || tombDataRec.LiveState != "TOMBSTONED" || tombDataRec.SyncState != "STAGED" || tombDataRec.StagingName != "data-"+n1+".2" {
		t.Fatalf("tombstoned STAGED data record = %+v ok=%v err=%v", tombDataRec, ok, err)
	}
	if revivedData, err := st.Undelete(ctx, nil, 160, []format.ObjectType{format.TypeData}); err != nil || revivedData != 1 {
		t.Fatalf("Undelete STAGED data = %d, err=%v", revivedData, err)
	}
	revivedDataRec, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, n1)
	if err != nil || !ok || revivedDataRec.SyncState != "STAGED" || revivedDataRec.StagingName != "data-"+n1+".2" {
		t.Fatalf("revived STAGED data record = %+v ok=%v err=%v", revivedDataRec, ok, err)
	}
	snapSum := sha256.Sum256([]byte("snap-1"))
	snapName := hex.EncodeToString(snapSum[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeSnapshots, snapName, 6, snapSum, "snapshots-"+snapName+".1", 166); err != nil {
		t.Fatal(err)
	}
	delMeta, err := st.DeleteObject(ctx, "", format.TypeSnapshots, snapName, 167)
	if err != nil || delMeta.Outcome != DeleteTombstoned {
		t.Fatalf("Delete STAGED snapshot = %+v, err=%v", delMeta, err)
	}

	// Flush gen=1 snapshot tombstone to REMOTE and verify Undelete revives it.
	snapBatch, err := st.ClaimStagedBatch(ctx, 0, 1024*1024, true)
	if err != nil || len(snapBatch) != 1 {
		t.Fatalf("ClaimStagedBatch(meta) = %d, err=%v", len(snapBatch), err)
	}
	segID2 := format.NewULID()
	snapOutcomes, err := st.CommitFlushedSegment(ctx, segID2, 100, 170, []FlushedItemPlacement{
		{Type: format.TypeSnapshots, Name: snapName, Gen: 1, StagingName: "snapshots-" + snapName + ".1", PayloadOffset: 48},
	})
	if err != nil || len(snapOutcomes) != 1 || snapOutcomes[0].LiveState != "TOMBSTONED" {
		t.Fatalf("flush tombstoned snap = %+v, err=%v", snapOutcomes, err)
	}
	revived, err := st.Undelete(ctx, nil, 160, []format.ObjectType{format.TypeSnapshots})
	if err != nil || revived != 1 {
		t.Fatalf("Undelete = %d, err=%v", revived, err)
	}
}

func TestStoreCompactionResurrectionGuardAndRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	hKeep := sha256.Sum256([]byte("keep"))
	nKeep := hex.EncodeToString(hKeep[:])
	hDrop := sha256.Sum256([]byte("drop"))
	nDrop := hex.EncodeToString(hDrop[:])
	hResurrect := sha256.Sum256([]byte("resurrect-late"))
	nResurrect := hex.EncodeToString(hResurrect[:])

	for _, item := range []struct {
		name string
		sum  [32]byte
	}{
		{nKeep, hKeep},
		{nDrop, hDrop},
		{nResurrect, hResurrect},
	} {
		if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, item.name, 100, item.sum, "data-"+item.name+".1", 10); err != nil {
			t.Fatal(err)
		}
	}

	batch, err := st.ClaimStagedBatch(ctx, 0, 1024*1024, false)
	if err != nil || len(batch) != 3 {
		t.Fatal(err)
	}
	oldSegID := format.NewULID()
	var placements []FlushedItemPlacement
	offset := int64(48)
	for _, b := range batch {
		placements = append(placements, FlushedItemPlacement{
			Type: b.Type, Name: b.Name, Gen: b.Gen, StagingName: b.StagingName, PayloadOffset: offset,
		})
		offset += 148
	}
	if _, err := st.CommitFlushedSegment(ctx, oldSegID, 1000, 10, placements); err != nil {
		t.Fatal(err)
	}

	// Tombstone two of the three objects past graceCutoff=50.
	if _, err := st.DeleteObject(ctx, "", format.TypeData, nDrop, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, nResurrect, 20); err != nil {
		t.Fatal(err)
	}

	cands, err := st.CompactCandidates(ctx, 100, 50, 0.35)
	if err != nil || len(cands) != 1 || cands[0].SegID != oldSegID {
		t.Fatalf("CompactCandidates = %+v, err=%v", cands, err)
	}
	retained, err := st.SegmentRetainedObjects(ctx, oldSegID, 50)
	if err != nil || len(retained) != 1 {
		t.Fatalf("SegmentRetainedObjects = %d, err=%v", len(retained), err)
	}

	// Simulate race: nResurrect is undeleted AFTER SegmentRetainedObjects but BEFORE CommitCompaction!
	if n, err := st.Undelete(ctx, nil, 15, nil); err != nil || n != 2 {
		t.Fatalf("Undelete = %d, err=%v", n, err)
	}
	// Re-tombstone nDrop so only nResurrect remains on oldSegID.
	if _, err := st.DeleteObject(ctx, "", format.TypeData, nDrop, 20); err != nil {
		t.Fatal(err)
	}

	newSegID := format.NewULID()
	purged, err := st.CommitCompaction(
		ctx,
		[]SegmentRecord{{SegID: newSegID, TotalBytes: 148, State: "ACTIVE", CreatedAt: 200}},
		[]CompactMove{{Type: format.TypeData, Name: nKeep, OldSegID: oldSegID, NewSegID: newSegID, NewPayloadOffset: 48}},
		[]string{oldSegID},
		50,
		300,
	)
	if err != nil {
		t.Fatalf("CommitCompaction failed: %v", err)
	}
	if len(purged) != 1 || purged[0].Name != nDrop {
		t.Fatalf("purged = %+v, want [%s]", purged, nDrop)
	}

	// Because nResurrect still points to oldSegID, oldSegID MUST stay ACTIVE (not DRAINING!).
	ready, err := st.DrainingSegmentsReady(ctx, 999)
	if err != nil || len(ready) != 0 {
		t.Fatalf("DrainingSegmentsReady = %+v, want empty while resurrected object still references oldSegID", ready)
	}
	activeSegs, err := st.ActiveSegments(ctx)
	if err != nil || len(activeSegs) != 2 {
		t.Fatalf("ActiveSegments = %+v, want both oldSegID and newSegID active", activeSegs)
	}

	// Also verify ApplyRecoveredSegment respects segment created_at ordering (older segment 50 < newSegID 200).
	olderSegID := format.NewULID()
	if err := st.ApplyRecoveredSegment(ctx, olderSegID, 148, 50, []RecoveredSegmentObject{
		{Type: format.TypeData, Name: nKeep, Size: 100, SHA256: hKeep, PayloadOffset: 999},
	}); err != nil {
		t.Fatalf("ApplyRecoveredSegment older ts failed: %v", err)
	}
	keepRec, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, nKeep)
	if err != nil || !ok || keepRec.PayloadOffset != 48 || keepRec.SegID != newSegID {
		t.Fatalf("older recovered segment overwrote newer object: %+v", keepRec)
	}
}

func TestStoreSnapshotExportImportEncryptedAndPlain(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	for i := range 400 {
		raw := []byte{byte(i), byte(i >> 8), 'o', 'b', 'j'}
		sum := sha256.Sum256(raw)
		name := hex.EncodeToString(sum[:])
		if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(raw)), sum, "data-"+name+".1", int64(1000+i)); err != nil {
			t.Fatal(err)
		}
	}

	var key [MetaKeySize]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}

	encPath := filepath.Join(st.TmpDir(), "meta-000000000001.db.zst.enc")
	if err := st.ExportSnapshot(ctx, encPath, "meta-000000000001.db.zst.enc", 1, key[:]); err != nil {
		t.Fatalf("ExportSnapshot(enc) failed: %v", err)
	}

	destWrongAAD := filepath.Join(t.TempDir(), "wrong_aad.db")
	if _, err := ImportSnapshot(ctx, encPath, "meta-000000000002.db.zst.enc", destWrongAAD, key[:]); err == nil {
		t.Fatal("expected AAD mismatch failure on wrong remote filename")
	}
	if _, err := ImportSnapshot(ctx, encPath, "meta-000000000001.db.zst.enc", destWrongAAD, nil); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("missing key got %v, want ErrKeyRequired", err)
	}

	rawEnc, err := os.ReadFile(encPath)
	if err != nil {
		t.Fatal(err)
	}
	truncPath := filepath.Join(t.TempDir(), "trunc.enc")
	if err := os.WriteFile(truncPath, rawEnc[:len(rawEnc)-8], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportSnapshot(ctx, truncPath, "meta-000000000001.db.zst.enc", destWrongAAD, key[:]); err == nil {
		t.Fatal("expected truncated encrypted snapshot to fail")
	}

	destOK := filepath.Join(t.TempDir(), "restored.db")
	hdr, err := ImportSnapshot(ctx, encPath, "meta-000000000001.db.zst.enc", destOK, key[:])
	if err != nil {
		t.Fatalf("ImportSnapshot(enc) failed: %v", err)
	}
	if hdr.MetaSeq != 1 || !hdr.Encrypted {
		t.Fatalf("unexpected imported header: %+v", hdr)
	}

	plainPath := filepath.Join(st.TmpDir(), "meta-000000000002.db.zst")
	if err := st.ExportSnapshot(ctx, plainPath, "meta-000000000002.db.zst", 2, nil); err != nil {
		t.Fatalf("ExportSnapshot(plain) failed: %v", err)
	}
	// Downgrade rejection: key configured but snapshot unencrypted.
	if _, err := ImportSnapshot(ctx, plainPath, "meta-000000000002.db.zst", destWrongAAD, key[:]); !errors.Is(err, ErrUnencryptedSnapshot) {
		t.Fatalf("expected ErrUnencryptedSnapshot when importing unencrypted snapshot with key configured, got %v", err)
	}

	destPlain := filepath.Join(t.TempDir(), "restored_plain.db")
	hdrPlain, err := ImportSnapshot(ctx, plainPath, "meta-000000000002.db.zst", destPlain, nil)
	if err != nil {
		t.Fatalf("ImportSnapshot(plain) failed: %v", err)
	}
	if hdrPlain.MetaSeq != 2 || hdrPlain.Encrypted {
		t.Fatalf("unexpected plain header: %+v", hdrPlain)
	}
}

func TestEncryptDecryptExactChunkMultipleAndEmpty(t *testing.T) {
	var key [MetaKeySize]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	hdr := format.RMETHeader{Version: 1, Encrypted: true, MetaSeq: 9, WriterID: format.NewULID(), ChunkSize: 1024}
	hdrBytes, err := hdr.Encode()
	if err != nil {
		t.Fatal(err)
	}

	for _, sz := range []int{0, 1, 1023, 1024, 1025, 2048, 3000} {
		plain := bytes.Repeat([]byte("Z"), sz)
		var wire bytes.Buffer
		if err := encryptSnapshotStream(&wire, bytes.NewReader(plain), hdrBytes, "meta-000000000009.db.zst.enc", key[:], 1024); err != nil {
			t.Fatalf("size %d encrypt failed: %v", sz, err)
		}
		var out bytes.Buffer
		if err := decryptSnapshotStream(&out, bytes.NewReader(wire.Bytes()), hdrBytes, "meta-000000000009.db.zst.enc", key[:], 1024); err != nil {
			t.Fatalf("size %d decrypt failed: %v", sz, err)
		}
		if !bytes.Equal(out.Bytes(), plain) {
			t.Fatalf("size %d round-trip mismatch: got len %d", sz, out.Len())
		}
	}
}

func TestDurableMetaDirtyAcrossMutationsAndConcurrentPublish(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. CommitFlushedSegment persists meta_dirty across reopen.
	d := sha256.Sum256([]byte("dirty-flush-pack"))
	name := hex.EncodeToString(d[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, 16, d, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 1 {
		t.Fatalf("ClaimStagedBatch = %d, err=%v", len(batch), err)
	}
	segID := st.NewSegmentID()
	if _, err := st.CommitFlushedSegment(ctx, segID, 64, 101, []FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: batch[0].Gen, StagingName: batch[0].StagingName, PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	dirty, err := st.IsMetaDirty(ctx)
	if err != nil || !dirty {
		t.Fatalf("expected meta_dirty=true after CommitFlushedSegment reopen, got %v err=%v", dirty, err)
	}

	// 2. Concurrent DeleteObject during publish prevents CommitMetaPublish from clearing meta_dirty.
	snapDirtyGen, err := st.MetaDirtyGen(ctx)
	if err != nil || snapDirtyGen == 0 {
		t.Fatalf("MetaDirtyGen = %d, err=%v", snapDirtyGen, err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, name, 200); err != nil {
		t.Fatal(err)
	}
	if err := st.CommitMetaPublish(ctx, 1, snapDirtyGen, 201); err != nil {
		t.Fatal(err)
	}
	if dirty, err := st.IsMetaDirty(ctx); err != nil || !dirty {
		t.Fatalf("expected meta_dirty preserved when DeleteObject raced publish, got %v err=%v", dirty, err)
	}

	// Publishing with current dirty gen clears meta_dirty.
	curGen, _ := st.MetaDirtyGen(ctx)
	if err := st.CommitMetaPublish(ctx, 2, curGen, 202); err != nil {
		t.Fatal(err)
	}
	if dirty, err := st.IsMetaDirty(ctx); err != nil || dirty {
		t.Fatalf("expected meta_dirty=false after clean CommitMetaPublish, got %v err=%v", dirty, err)
	}

	// 3. Undelete persists meta_dirty atomically.
	if revived, err := st.Undelete(ctx, nil, 150, nil); err != nil || revived != 1 {
		t.Fatalf("Undelete = (%d, %v), want (1, nil)", revived, err)
	}
	if dirty, err := st.IsMetaDirty(ctx); err != nil || !dirty {
		t.Fatalf("expected meta_dirty=true after Undelete, got %v err=%v", dirty, err)
	}
	curGen, _ = st.MetaDirtyGen(ctx)
	_ = st.CommitMetaPublish(ctx, 3, curGen, 203)

	// 4. MarkSegmentDeleted persists meta_dirty atomically.
	if err := st.MarkSegmentDeleted(ctx, segID); err != nil {
		t.Fatal(err)
	}
	if dirty, err := st.IsMetaDirty(ctx); err != nil || !dirty {
		t.Fatalf("expected meta_dirty=true after MarkSegmentDeleted, got %v err=%v", dirty, err)
	}
}

func TestStoreNewSegmentIDSeededAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	var futureGen format.ULIDGenerator
	futureSegID := futureGen.Next(time.Now().UTC().Add(2 * time.Hour))
	d := sha256.Sum256([]byte("future-seg-pack"))
	name := hex.EncodeToString(d[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, 15, d, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	batch, _ := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if _, err := st.CommitFlushedSegment(ctx, futureSegID, 63, 101, []FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: batch[0].Gen, StagingName: batch[0].StagingName, PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()

	nextID := st2.NewSegmentID()
	if nextID <= futureSegID {
		t.Fatalf("NewSegmentID() after reopen = %s, want > %s", nextID, futureSegID)
	}
}

func TestSelectStagedBatchSizePackingAndMinGate(t *testing.T) {
	rec := func(typ format.ObjectType, name string, payloadSize int64, createdAt int64) ObjectRecord {
		return ObjectRecord{Type: typ, Name: name, Size: payloadSize, CreatedAt: createdAt}
	}
	hdr := int64(format.RSEGHeaderSize)

	// 1. Oversized data flushes solo ahead of older config + small data, leaving small objects staged under minSegmentBytes.
	items1 := []ObjectRecord{
		rec(format.TypeConfig, "config", 100, 1),
		rec(format.TypeData, "small-old", 500, 2),
		rec(format.TypeData, "oversized", 2000, 3),
		rec(format.TypeIndex, "idx-1", 100, 4),
		rec(format.TypeSnapshots, "snap-1", 100, 5),
	}
	batch1 := selectStagedBatch(items1, 1000, 1500)
	if len(batch1) != 1 || batch1[0].Name != "oversized" {
		t.Fatalf("batch1 = %+v, want solo [oversized]", batch1)
	}
	// Remaining small objects total < minSegmentBytes (1000) -> nil under auto-flush, full RSEG batch under force flush.
	rem1 := append(append([]ObjectRecord(nil), items1[0:2]...), items1[3:]...)
	if got := selectStagedBatch(rem1, 1000, 1500); got != nil {
		t.Fatalf("expected nil under minSegmentBytes for remaining small items, got %+v", got)
	}
	// Solo oversized data followed directly by index/snapshots still isolates oversized without pulling index.
	soloAndMeta := selectStagedBatch([]ObjectRecord{items1[2], items1[3], items1[4]}, 1000, 1500)
	if len(soloAndMeta) != 1 || soloAndMeta[0].Name != "oversized" {
		t.Fatalf("soloAndMeta = %+v, want solo [oversized]", soloAndMeta)
	}
	if got := selectStagedBatch(nil, 1000, 1500); got != nil {
		t.Fatalf("nil input got %+v, want nil", got)
	}
	force1 := selectStagedBatch(rem1, 0, 1500)
	if len(force1) != 4 || force1[0].Type != format.TypeConfig || force1[1].Type != format.TypeData || force1[2].Type != format.TypeIndex || force1[3].Type != format.TypeSnapshots {
		t.Fatalf("unexpected force flush RSEG order: %+v", force1)
	}

	// 2. Descending-size packing across types skips items exceeding remaining capacity to fill the segment.
	items2 := []ObjectRecord{
		rec(format.TypeData, "mid", 500-hdr, 1),
		rec(format.TypeData, "big", 600-hdr, 2),
		rec(format.TypeData, "fit", 200-hdr, 3),
		rec(format.TypeIndex, "idx", 50-hdr, 4),
		rec(format.TypeSnapshots, "snap", 50-hdr, 5),
	}
	batch2 := selectStagedBatch(items2, 400, 900)
	if len(batch2) != 4 || batch2[0].Name != "big" || batch2[1].Name != "fit" || batch2[2].Name != "idx" || batch2[3].Name != "snap" {
		t.Fatalf("batch2 = %+v, want [big, fit, idx, snap] in RSEG order", batch2)
	}

	// 3. Oversized snapshot flushes solo while remaining smaller items fit in subsequent batch.
	items3 := []ObjectRecord{
		rec(format.TypeIndex, "idx-mid", 500-hdr, 1),
		rec(format.TypeSnapshots, "snap-oversized", 950-hdr, 2),
		rec(format.TypeData, "data-small", 200-hdr, 3),
	}
	batch3 := selectStagedBatch(items3, 400, 800)
	if len(batch3) != 1 || batch3[0].Name != "snap-oversized" {
		t.Fatalf("batch3 = %+v, want solo [snap-oversized]", batch3)
	}

	// 4. Multiple object types fitting in one batch preserve canonical RSEG order.
	items4 := []ObjectRecord{
		rec(format.TypeSnapshots, "snap", 40-hdr, 5),
		rec(format.TypeIndex, "idx", 60-hdr, 4),
		rec(format.TypeData, "d1", 500-hdr, 3),
		rec(format.TypeKeys, "k1", 40-hdr, 2),
		rec(format.TypeConfig, "config", 40-hdr, 1),
	}
	batch4 := selectStagedBatch(items4, 600, 900)
	if len(batch4) != 5 {
		t.Fatalf("batch4 len = %d, want 5", len(batch4))
	}
	wantTypes := []format.ObjectType{format.TypeConfig, format.TypeKeys, format.TypeData, format.TypeIndex, format.TypeSnapshots}
	for i, wt := range wantTypes {
		if batch4[i].Type != wt {
			t.Fatalf("batch4[%d].Type = %s, want %s", i, batch4[i].Type, wt)
		}
	}

	// 5. Pathological max < 2*min pair refuses underfilled auto-flush cleanly until fitting item or force flush.
	items5 := []ObjectRecord{
		rec(format.TypeData, "d1", 200-hdr, 1),
		rec(format.TypeData, "d2", 200-hdr, 2),
	}
	if got := selectStagedBatch(items5, 256, 300); got != nil {
		t.Fatalf("expected nil for un-packable < minSegmentBytes pair, got %+v", got)
	}
	if got := selectStagedBatch(items5, 0, 300); len(got) != 1 {
		t.Fatalf("expected force flush to claim 1 item, got %+v", got)
	}
}

func TestStoreClaimStagedBatchMinThresholdPersistence(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	small := []byte("small")
	smallSum := sha256.Sum256(small)
	smallName := hex.EncodeToString(smallSum[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, smallName, int64(len(small)), smallSum, "data-"+smallName+".1", 10); err != nil {
		t.Fatal(err)
	}

	oversized := bytes.Repeat([]byte("O"), 512)
	overSum := sha256.Sum256(oversized)
	overName := hex.EncodeToString(overSum[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, overName, int64(len(oversized)), overSum, "data-"+overName+".1", 20); err != nil {
		t.Fatal(err)
	}

	// Auto-flush with min=200, max=300 claims ONLY oversized (size 512+48=560) and leaves small STAGED.
	claimed, err := st.ClaimStagedBatch(ctx, 200, 300, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Name != overName || claimed[0].SyncState != "FLUSHING" {
		t.Fatalf("claimed = %+v, want solo [%s]", claimed, overName)
	}

	// Second auto-flush refuses small-only batch (< min=200).
	next, err := st.ClaimStagedBatch(ctx, 200, 300, false)
	if err != nil || next != nil {
		t.Fatalf("expected nil on under-min auto-flush, got %+v err=%v", next, err)
	}
	smallRec, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, smallName)
	if err != nil || !ok || smallRec.SyncState != "STAGED" {
		t.Fatalf("small object state = %+v ok=%v err=%v, want STAGED", smallRec, ok, err)
	}
}

func TestStoreMultiRepoIsolationAndWireByteAccounting(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if err := st.EnsureRepo(ctx, "../bad", 10); err == nil {
		t.Fatal("expected EnsureRepo to reject invalid repo name")
	}
	if err := st.EnsureRepo(ctx, "alice", 10); err != nil {
		t.Fatal(err)
	}
	gen1, _ := st.MetaDirtyGen(ctx)
	if err := st.EnsureRepo(ctx, "alice", 11); err != nil {
		t.Fatal(err)
	}
	gen2, _ := st.MetaDirtyGen(ctx)
	if gen2 != gen1 {
		t.Fatalf("idempotent EnsureRepo bumped meta_dirty from %d to %d", gen1, gen2)
	}
	if err := st.EnsureRepo(ctx, "alice/laptop", 12); err != nil {
		t.Fatal(err)
	}

	// LocksDir for parent "alice" and child "alice/<hex64>" must not collide.
	hex64 := hex.EncodeToString(make([]byte, 32))
	if st.LocksDir("alice") == filepath.Dir(st.LocksDir("alice/"+hex64)) {
		t.Fatalf("LocksDir collision: %s vs %s", st.LocksDir("alice"), st.LocksDir("alice/"+hex64))
	}

	// Same (type, name) across two repos coexist cleanly and StagedStats includes 2+len(repo) wire overhead.
	cfgA := sha256.Sum256([]byte("cfg-a"))
	cfgB := sha256.Sum256([]byte("cfg-b"))
	if _, err := st.UpsertStagedObject(ctx, "alice", format.TypeConfig, "config", 5, cfgA, "a.1", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertStagedObject(ctx, "alice/laptop", format.TypeConfig, "config", 5, cfgB, "b.1", 100); err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(format.RSEGHeaderSizeForRepo("alice")+5) + int64(format.RSEGHeaderSizeForRepo("alice/laptop")+5)
	gotBytes, _, hasAny, hasMeta, err := st.StagedStats(ctx)
	if err != nil || !hasAny || !hasMeta || gotBytes != wantBytes {
		t.Fatalf("StagedStats = (%d, any=%v, meta=%v, err=%v), want %d", gotBytes, hasAny, hasMeta, err, wantBytes)
	}

	repos, err := st.ListRepos(ctx)
	if err != nil || len(repos) != 2 || repos[0] != "alice" || repos[1] != "alice/laptop" {
		t.Fatalf("ListRepos = %+v, err=%v", repos, err)
	}
	if exists, _ := st.RepoExists(ctx, ""); exists {
		t.Fatal("unexpected root repo reported before creation")
	}

	var nilStore *Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("(*Store)(nil).Close() = %v, want nil", err)
	}
}

func TestStoreDeleteRepoAndUndeleteRoundtrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.DeleteRepo(ctx, "../bad", 100); err == nil {
		t.Fatal("expected DeleteRepo to reject invalid repo name")
	}
	if _, err := st.DeleteRepo(ctx, "missing", 100); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("DeleteRepo(missing) err = %v, want ErrRepoNotFound", err)
	}

	// Empty registered repo can be deleted cleanly.
	if err := st.EnsureRepo(ctx, "empty", 10); err != nil {
		t.Fatal(err)
	}
	emptyRes, err := st.DeleteRepo(ctx, "empty", 20)
	if err != nil || emptyRes.Tombstoned != 0 {
		t.Fatalf("DeleteRepo(empty) = (%+v, %v), want Tombstoned=0", emptyRes, err)
	}
	if exists, _ := st.RepoExists(ctx, "empty"); exists {
		t.Fatal("deleted empty repo should not exist")
	}
	if _, err := st.DeleteRepo(ctx, "empty", 21); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("second DeleteRepo(empty) err = %v, want ErrRepoNotFound", err)
	}

	// Populate root "", parent "alice", and child "alice/laptop".
	for _, repo := range []string{"", "alice", "alice/laptop"} {
		if err := st.EnsureRepo(ctx, repo, 30); err != nil {
			t.Fatal(err)
		}
		cfgSHA := sha256.Sum256([]byte("cfg-" + repo))
		if _, err := st.UpsertStagedObject(ctx, repo, format.TypeConfig, "config", 8, cfgSHA, "cfg-"+filepath.Base(repo+string('x')), 31); err != nil {
			t.Fatal(err)
		}
		dataSHA := sha256.Sum256([]byte("data-" + repo))
		dataName := hex.EncodeToString(dataSHA[:])
		if _, err := st.UpsertStagedObject(ctx, repo, format.TypeData, dataName, 16, dataSHA, "data-"+dataName[:8], 32); err != nil {
			t.Fatal(err)
		}
	}

	// Flush all staged objects into an ACTIVE remote segment so Undelete can verify segment-backed revival.
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 6 {
		t.Fatalf("ClaimStagedBatch = (%d, %v), want 6", len(batch), err)
	}
	placements := make([]FlushedItemPlacement, len(batch))
	for i, item := range batch {
		placements[i] = FlushedItemPlacement{
			Repo:          item.Repo,
			Type:          item.Type,
			Name:          item.Name,
			SHA256:        item.SHA256,
			Gen:           item.Gen,
			StagingName:   item.StagingName,
			PayloadOffset: int64(i * 100),
		}
	}
	if _, err := st.CommitFlushedSegment(ctx, "01ARZ3NDEKTSV4RRFFQ69G5FAV", 1024, 40, placements); err != nil {
		t.Fatal(err)
	}

	// Stage one additional STAGED data pack in "alice" to verify staged objects are tombstoned too.
	stagedSHA := sha256.Sum256([]byte("alice-staged"))
	stagedName := hex.EncodeToString(stagedSHA[:])
	if _, err := st.UpsertStagedObject(ctx, "alice", format.TypeData, stagedName, 12, stagedSHA, "alice-staged-1", 45); err != nil {
		t.Fatal(err)
	}

	// Create local lock files across root, parent "alice", and child "alice/laptop".
	for _, repo := range []string{"", "alice", "alice/laptop"} {
		locksDir := st.LocksDir(repo)
		if err := os.MkdirAll(locksDir, 0o750); err != nil {
			t.Fatal(err)
		}
		lockName := hex.EncodeToString(make([]byte, 32))
		if err := os.WriteFile(filepath.Join(locksDir, lockName), []byte("lock"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(locksDir, ".tmp-leftover"), []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Delete parent "alice": child "alice/laptop" and root "" must remain intact.
	res, err := st.DeleteRepo(ctx, "alice", 100)
	if err != nil || res.Tombstoned != 3 {
		t.Fatalf("DeleteRepo(alice) = (%+v, %v), want Tombstoned=3", res, err)
	}
	removedLocks, err := st.RemoveRepoLocks("alice")
	if err != nil || removedLocks != 1 {
		t.Fatalf("RemoveRepoLocks(alice) = (%d, %v), want 1", removedLocks, err)
	}
	if exists, _ := st.RepoExists(ctx, "alice"); exists {
		t.Fatal("alice should not exist after DeleteRepo")
	}
	if exists, _ := st.RepoExists(ctx, "alice/laptop"); !exists {
		t.Fatal("alice/laptop must still exist after deleting alice")
	}
	if _, err := os.Stat(st.LocksDir("alice/laptop")); err != nil {
		t.Fatalf("alice/laptop locks dir must survive deleting alice: %v", err)
	}
	repos, err := st.ListRepos(ctx)
	if err != nil || len(repos) != 2 || repos[0] != "" || repos[1] != "alice/laptop" {
		t.Fatalf("ListRepos after deleting alice = %+v, err=%v", repos, err)
	}

	// Delete root "": locks/repos/alice/laptop/locks must survive!
	rootRes, err := st.DeleteRepo(ctx, "", 110)
	if err != nil || rootRes.Tombstoned != 2 {
		t.Fatalf("DeleteRepo(root) = (%+v, %v), want Tombstoned=2", rootRes, err)
	}
	rootLocks, err := st.RemoveRepoLocks("")
	if err != nil || rootLocks != 1 {
		t.Fatalf("RemoveRepoLocks(root) = (%d, %v), want 1", rootLocks, err)
	}
	if _, err := os.Stat(st.LocksDir("alice/laptop")); err != nil {
		t.Fatalf("alice/laptop locks dir must survive deleting root repo: %v", err)
	}
	repos, err = st.ListRepos(ctx)
	if err != nil || len(repos) != 1 || repos[0] != "alice/laptop" {
		t.Fatalf("ListRepos after deleting root = %+v, err=%v", repos, err)
	}

	// Undelete "alice" revives both REMOTE and STAGED objects and re-registers "alice".
	aliceRepo := "alice"
	revived, err := st.Undelete(ctx, &aliceRepo, 90, nil)
	if err != nil || revived != 3 {
		t.Fatalf("Undelete(alice) = (%d, %v), want 3", revived, err)
	}
	if exists, _ := st.RepoExists(ctx, "alice"); !exists {
		t.Fatal("alice must exist again after Undelete")
	}
	if _, ok, err := st.LookupActiveObject(ctx, "alice", format.TypeData, stagedName); err != nil || !ok {
		t.Fatalf("staged object in alice should revive: ok=%v err=%v", ok, err)
	}

	// Unfiltered Undelete revives root "" and re-registers it.
	revivedRoot, err := st.Undelete(ctx, nil, 90, nil)
	if err != nil || revivedRoot != 2 {
		t.Fatalf("Undelete(all) = (%d, %v), want 2", revivedRoot, err)
	}
	repos, err = st.ListRepos(ctx)
	if err != nil || len(repos) != 3 || repos[0] != "" || repos[1] != "alice" || repos[2] != "alice/laptop" {
		t.Fatalf("ListRepos after reviving root = %+v, err=%v", repos, err)
	}
}

func TestStoreDeleteRepoWhileFlushing(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if err := st.EnsureRepo(ctx, "flushing-repo", 10); err != nil {
		t.Fatal(err)
	}
	dataSHA := sha256.Sum256([]byte("inflight-data"))
	dataName := hex.EncodeToString(dataSHA[:])
	if _, err := st.UpsertStagedObject(ctx, "flushing-repo", format.TypeData, dataName, 13, dataSHA, "stg-inflight", 11); err != nil {
		t.Fatal(err)
	}

	// Claim object into FLUSHING state (simulating an in-flight segment upload).
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 1 {
		t.Fatalf("ClaimStagedBatch = (%d, %v), want 1", len(batch), err)
	}

	// Delete the repo while the object is FLUSHING.
	delRes, err := st.DeleteRepo(ctx, "flushing-repo", 50)
	if err != nil || delRes.Tombstoned != 1 {
		t.Fatalf("DeleteRepo = (%+v, %v), want Tombstoned=1", delRes, err)
	}
	if exists, _ := st.RepoExists(ctx, "flushing-repo"); exists {
		t.Fatal("flushing-repo should not exist after DeleteRepo")
	}

	// Complete the in-flight flush: CommitFlushedSegment must preserve TOMBSTONED live_state.
	outcomes, err := st.CommitFlushedSegment(ctx, "01ARZ3NDEKTSV4RRFFQ69G5FAV", 256, 55, []FlushedItemPlacement{
		{
			Repo:          batch[0].Repo,
			Type:          batch[0].Type,
			Name:          batch[0].Name,
			SHA256:        batch[0].SHA256,
			Gen:           batch[0].Gen,
			StagingName:   batch[0].StagingName,
			PayloadOffset: 48,
		},
	})
	if err != nil || len(outcomes) != 1 || outcomes[0].LiveState != "TOMBSTONED" {
		t.Fatalf("CommitFlushedSegment outcomes = (%+v, %v), want 1 TOMBSTONED", outcomes, err)
	}
	if exists, _ := st.RepoExists(ctx, "flushing-repo"); exists {
		t.Fatal("flushing-repo must remain deleted after in-flight segment commits")
	}

	// Undelete revives the flushed object and re-registers the repo.
	repoName := "flushing-repo"
	revived, err := st.Undelete(ctx, &repoName, 40, nil)
	if err != nil || revived != 1 {
		t.Fatalf("Undelete = (%d, %v), want 1", revived, err)
	}
	if exists, _ := st.RepoExists(ctx, "flushing-repo"); !exists {
		t.Fatal("flushing-repo must exist again after Undelete")
	}
	rec, ok, err := st.LookupActiveObject(ctx, "flushing-repo", format.TypeData, dataName)
	if err != nil || !ok || rec.SyncState != "REMOTE" {
		t.Fatalf("LookupActiveObject after Undelete = (%+v, ok=%v, err=%v), want REMOTE", rec, ok, err)
	}
}
