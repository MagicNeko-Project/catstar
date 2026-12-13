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
	for i := 0; i < 6; i++ {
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

	res, err := st.UpsertStagedObject(ctx, format.TypeData, n1, 6, h1, "data-"+n1+".1", 100)
	if err != nil || res.Status != UpsertStaged || res.Gen != 1 {
		t.Fatalf("UpsertStagedObject = %+v, err=%v", res, err)
	}

	// Idempotent re-POST of identical hash while ACTIVE.
	res2, err := st.UpsertStagedObject(ctx, format.TypeData, n1, 6, h1, "data-"+n1+".tmp", 101)
	if err != nil || res2.Status != UpsertIdempotent {
		t.Fatalf("idempotent re-POST = %+v, err=%v", res2, err)
	}

	// Conflict when config already exists and is ACTIVE.
	cfgSum := sha256.Sum256([]byte("cfg1"))
	if _, err := st.UpsertStagedObject(ctx, format.TypeConfig, "config", 4, cfgSum, "config.1", 100); err != nil {
		t.Fatal(err)
	}
	cfgSum2 := sha256.Sum256([]byte("cfg2"))
	if resCfg, err := st.UpsertStagedObject(ctx, format.TypeConfig, "config", 4, cfgSum2, "config.2", 102); err != nil || resCfg.Status != UpsertConflict {
		t.Fatalf("duplicate config = %+v, err=%v", resCfg, err)
	}

	// Claim batch for flush (moves STAGED -> FLUSHING).
	batch, err := st.ClaimStagedBatch(ctx, 1024*1024, false)
	if err != nil || len(batch) != 2 {
		t.Fatalf("ClaimStagedBatch = %d, err=%v", len(batch), err)
	}
	if batch[0].Type != format.TypeConfig || batch[1].Type != format.TypeData {
		t.Fatalf("unexpected RSEG batch order: %+v", batch)
	}

	// Delete data pack WHILE FLUSHING -> becomes TOMBSTONED, sync_state stays FLUSHING.
	delRes, err := st.DeleteObject(ctx, format.TypeData, n1, 150)
	if err != nil || delRes.Outcome != DeleteTombstoned {
		t.Fatalf("DeleteObject while flushing = %+v, err=%v", delRes, err)
	}

	// Re-POST while FLUSHING & TOMBSTONED bumps gen and supersedes in-flight flush.
	h1b := sha256.Sum256([]byte("pack-1"))
	resSupersede, err := st.UpsertStagedObject(ctx, format.TypeData, n1, 6, h1b, "data-"+n1+".2", 155)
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
	rec1, ok, err := st.LookupActiveObject(ctx, format.TypeData, n1)
	if err != nil || !ok || rec1.SyncState != "STAGED" || rec1.Gen != 2 {
		t.Fatalf("expected superseded n1 to stay STAGED gen=2, got %+v ok=%v err=%v", rec1, ok, err)
	}

	// Delete STAGED data removes row cleanly; Delete STAGED metadata marks TOMBSTONED.
	delStaged, err := st.DeleteObject(ctx, format.TypeData, n1, 165)
	if err != nil || delStaged.Outcome != DeleteRemovedStagedData || delStaged.StagingName != "data-"+n1+".2" {
		t.Fatalf("Delete STAGED data = %+v, err=%v", delStaged, err)
	}
	snapSum := sha256.Sum256([]byte("snap-1"))
	snapName := hex.EncodeToString(snapSum[:])
	if _, err := st.UpsertStagedObject(ctx, format.TypeSnapshots, snapName, 6, snapSum, "snapshots-"+snapName+".1", 166); err != nil {
		t.Fatal(err)
	}
	delMeta, err := st.DeleteObject(ctx, format.TypeSnapshots, snapName, 167)
	if err != nil || delMeta.Outcome != DeleteTombstoned {
		t.Fatalf("Delete STAGED snapshot = %+v, err=%v", delMeta, err)
	}

	// Flush gen=1 snapshot tombstone to REMOTE and verify Undelete revives it.
	snapBatch, err := st.ClaimStagedBatch(ctx, 1024*1024, true)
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
	revived, err := st.Undelete(ctx, 160, []format.ObjectType{format.TypeSnapshots})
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
		if _, err := st.UpsertStagedObject(ctx, format.TypeData, item.name, 100, item.sum, "data-"+item.name+".1", 10); err != nil {
			t.Fatal(err)
		}
	}

	batch, err := st.ClaimStagedBatch(ctx, 1024*1024, false)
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
	if _, err := st.DeleteObject(ctx, format.TypeData, nDrop, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, format.TypeData, nResurrect, 20); err != nil {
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
	if n, err := st.Undelete(ctx, 15, nil); err != nil || n != 2 {
		t.Fatalf("Undelete = %d, err=%v", n, err)
	}
	// Re-tombstone nDrop so only nResurrect remains on oldSegID.
	if _, err := st.DeleteObject(ctx, format.TypeData, nDrop, 20); err != nil {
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
	keepRec, ok, err := st.LookupActiveObject(ctx, format.TypeData, nKeep)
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
	for i := 0; i < 400; i++ {
		raw := []byte{byte(i), byte(i >> 8), 'o', 'b', 'j'}
		sum := sha256.Sum256(raw)
		name := hex.EncodeToString(sum[:])
		if _, err := st.UpsertStagedObject(ctx, format.TypeData, name, int64(len(raw)), sum, "data-"+name+".1", int64(1000+i)); err != nil {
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
	if _, err := st.UpsertStagedObject(ctx, format.TypeData, name, 16, d, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	batch, err := st.ClaimStagedBatch(ctx, 1<<20, false)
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
	if _, err := st.DeleteObject(ctx, format.TypeData, name, 200); err != nil {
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
	if revived, err := st.Undelete(ctx, 150, nil); err != nil || revived != 1 {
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
	if _, err := st.UpsertStagedObject(ctx, format.TypeData, name, 15, d, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	batch, _ := st.ClaimStagedBatch(ctx, 1<<20, false)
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
