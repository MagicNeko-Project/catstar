package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

func TestCompactorGraceRetentionDrainPinAndOrphanGC(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 64<<20)
	sb := NewStagingBudget(64<<20, 0)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		OrphanMinAge:     24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// Segment 1: keep (1KB), graceTombstone (20B), expiredTombstone metadata (2KB), expiredData (2KB).
	keepData := bytes.Repeat([]byte("K"), 1000)
	graceData := bytes.Repeat([]byte("G"), 20)
	expMeta := bytes.Repeat([]byte("M"), 2000)
	expData := bytes.Repeat([]byte("D"), 2000)

	keepName := stageTestObject(t, st, sb, format.TypeData, keepData)
	graceName := stageTestObject(t, st, sb, format.TypeData, graceData)
	expMetaName := stageTestObject(t, st, sb, format.TypeSnapshots, expMeta)
	expDataName := stageTestObject(t, st, sb, format.TypeData, expData)

	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	// Ensure at least 1 integer Unix second elapses so s.created_at < minSegCreatedAt.
	time.Sleep(1100 * time.Millisecond)
	segsBefore, _ := st.ActiveSegments(ctx)
	if len(segsBefore) != 1 {
		t.Fatalf("expected 1 initial segment, got %d", len(segsBefore))
	}
	oldSegID := segsBefore[0].SegID

	// Backdate segment created_at in SQLite so MinSegmentAge triggers, and tombstone objects:
	// - expMeta & expData tombstoned 200s ago (past 100s grace)
	// - graceData tombstoned 10s ago (within 100s grace)
	now := time.Now()
	if _, err := st.DeleteObject(ctx, format.TypeSnapshots, expMetaName, now.Add(-200*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, format.TypeData, expDataName, now.Add(-200*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, format.TypeData, graceName, now.Add(-10*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	// Hold a reader pin on oldSegID to verify DRAINING segment is NOT deleted while active reader exists!
	if !pins.Acquire(oldSegID) {
		t.Fatal("failed to pin oldSegID")
	}

	// Add an old crash-orphan segment (>24h ULID) and a recent unrecorded segment (<24h ULID).
	var oldGen format.ULIDGenerator
	orphanOldID := oldGen.Next(now.Add(-48 * time.Hour))
	orphanNewID := format.NewULID()
	_ = rem.Put(ctx, "/segments/"+orphanOldID+".seg", 4, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("junk")), nil
	})
	_ = rem.Put(ctx, "/segments/"+orphanNewID+".seg", 4, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("junk")), nil
	})

	if err := comp.CompactOnce(ctx); err != nil {
		t.Fatalf("CompactOnce failed: %v", err)
	}

	// Expired metadata meta/ file must be unlinked; graceData must still be revivable via Undelete!
	if _, err := os.Stat(st.MetaPath(format.TypeSnapshots, expMetaName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired meta/ file unlinked, stat err=%v", err)
	}
	if _, ok, _ := st.LookupObjectAnyState(ctx, format.TypeData, expDataName); ok {
		t.Fatal("expected expired data row deleted from SQLite")
	}
	if _, ok, _ := st.LookupActiveObject(ctx, format.TypeData, keepName); !ok {
		t.Fatal("expected keepName active")
	}

	// Old segment must STILL exist remotely because reader pin is held!
	if _, _, err := rem.GetStream(ctx, "/segments/"+oldSegID+".seg"); err != nil {
		t.Fatalf("expected pinned DRAINING segment still on remote, err=%v", err)
	}
	// Old orphan must be swept; recent orphan must remain.
	if _, _, err := rem.GetStream(ctx, "/segments/"+orphanOldID+".seg"); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("expected 48h orphan swept, err=%v", err)
	}
	if _, _, err := rem.GetStream(ctx, "/segments/"+orphanNewID+".seg"); err != nil {
		t.Fatalf("expected recent unrecorded segment kept, err=%v", err)
	}

	// Release pin and wait past DrainDelay, then run CompactOnce -> oldSegID is deleted from remote!
	pins.Release(oldSegID)
	time.Sleep(15 * time.Millisecond)
	if err := comp.CompactOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rem.GetStream(ctx, "/segments/"+oldSegID+".seg"); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("expected unpinned DRAINING segment deleted, err=%v", err)
	}

	// Revive graceData via Undelete -> still present in the newly compacted segment!
	revived, err := st.Undelete(ctx, now.Add(-60*time.Second).Unix(), nil)
	if err != nil || revived != 1 {
		t.Fatalf("Undelete graceData = %d err=%v", revived, err)
	}
	rec, ok, err := st.LookupActiveObject(ctx, format.TypeData, graceName)
	if err != nil || !ok || rec.SegID == oldSegID {
		t.Fatalf("expected graceData moved to new segment, got %+v ok=%v err=%v", rec, ok, err)
	}
}

func TestBootstrapFallbackTailReplayAndRebuildFromSegments(t *testing.T) {
	srcDir := t.TempDir()
	st, err := store.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 64<<20)
	sb := NewStagingBudget(64<<20, 0)

	var key [store.MetaKeySize]byte
	_, _ = rand.Read(key[:])
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb, MetaKey: key[:]})

	ctx := context.Background()
	_ = st.SetRepoInitialized(ctx)
	cfgName := stageTestObject(t, st, sb, format.TypeConfig, []byte("repo-cfg"))
	data1Name := stageTestObject(t, st, sb, format.TypeData, []byte("pack-one"))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	// Ensure at least 1 integer Unix second elapses so s.created_at < minSegCreatedAt.
	time.Sleep(1100 * time.Millisecond)
	_ = cfgName

	// Stage a second pack and flush ONLY the .seg (without publishing meta-2) to simulate tail segment,
	// AND stage an un-uploaded third pack to verify bootstrap purges STAGED rows.
	data2Name := stageTestObject(t, st, sb, format.TypeData, []byte("pack-two-tail"))
	batchTail, _ := st.ClaimStagedBatch(ctx, 1<<20, false)
	if _, err := fl.uploadAndCommitBatch(ctx, batchTail); err != nil {
		t.Fatal(err)
	}
	stagedOnlyName := stageTestObject(t, st, sb, format.TypeData, []byte("never-uploaded"))
	// Publish a corrupt/truncated meta-2 so bootstrap must fall back to meta-1 AND replay tail seg!
	_ = rem.Put(ctx, "/meta/meta-000000000002.db.zst.enc", 10, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("corrupt123")), nil
	})
	_ = st.Close()

	// 1. Cold Bootstrap into fresh directory.
	bootDir := t.TempDir()
	if err := Bootstrap(ctx, BootstrapConfig{
		DataDir:    bootDir,
		DataRemote: rem,
		MetaKey:    key[:],
		DiskCap:    64 << 20,
		StagingCap: 16 << 20,
	}); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	stBoot, err := store.Open(bootDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, format.TypeData, data1Name); !ok {
		t.Fatal("missing data1 after bootstrap")
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, format.TypeData, data2Name); !ok {
		t.Fatal("missing tail-segment data2 after bootstrap")
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, format.TypeData, stagedOnlyName); ok {
		t.Fatal("unexpected unuploaded stagedOnly row survived bootstrap")
	}
	if _, err := os.Stat(stBoot.MetaPath(format.TypeConfig, "config")); err != nil {
		t.Fatalf("missing hydrated config in meta/: %v", err)
	}

	// Verify read-only Verify() succeeds and samples packs.
	report, err := Verify(ctx, VerifyConfig{
		Store:       stBoot,
		DataRemote:  rem,
		MetaKey:     key[:],
		SampleCount: 3,
	})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if report.ActiveSegments != 2 || len(report.MissingSegments) != 0 || !report.MetaVerified || report.SamplesAttempted != 3 || len(report.SamplesFailed) != 0 {
		t.Fatalf("unexpected Verify report: %+v", report)
	}
	_ = stBoot.Close()

	// 2. Catastrophic RebuildFromSegments: delete ALL remote meta/* and truncate tail of last .seg!
	metas, _ := rem.List(ctx, "/meta")
	for _, m := range metas {
		_ = rem.Delete(ctx, "/meta/"+m.Name)
	}
	segs, _ := rem.List(ctx, "/segments")
	lastSegPath := "/segments/" + segs[len(segs)-1].Name
	rem.mu.Lock()
	rem.files[lastSegPath] = append(rem.files[lastSegPath], []byte("TRUNCATED_GARBAGE")...)
	rem.mu.Unlock()

	rebuildDir := t.TempDir()
	if err := RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    rebuildDir,
		DataRemote: rem,
		MetaKey:    key[:],
		DiskCap:    64 << 20,
		StagingCap: 16 << 20,
	}); err != nil {
		t.Fatalf("RebuildFromSegments failed: %v", err)
	}

	stReb, err := store.Open(rebuildDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stReb.Close() }()
	if _, ok, _ := stReb.LookupActiveObject(ctx, format.TypeData, data1Name); !ok {
		t.Fatal("missing data1 after rebuild-from-segments")
	}
	if _, ok, _ := stReb.LookupActiveObject(ctx, format.TypeData, data2Name); !ok {
		t.Fatal("missing data2 after rebuild-from-segments")
	}
	if _, err := os.Stat(stReb.MetaPath(format.TypeConfig, "config")); err != nil {
		t.Fatalf("missing config in meta/ after rebuild: %v", err)
	}
}

func TestStartupRecoverPromotesOrphanStagingAndEnforcesFence(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 64<<20)
	sb := NewStagingBudget(64<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	ctx := context.Background()
	data := []byte("crash-window-pack")
	sum := sha256.Sum256(data)
	name := format.ObjectNameFromDigest(format.TypeData, sum)
	stagingName := "data-" + name + "." + format.NewULID()
	_ = os.WriteFile(st.StagingPath(stagingName), data, 0o600)
	_, _ = st.UpsertStagedObject(ctx, format.TypeData, name, int64(len(data)), sum, stagingName, time.Now().Unix())
	batch, _ := st.ClaimStagedBatch(ctx, 1<<20, false)
	// Simulate CommitFlushedSegment succeeded, but process crashed BEFORE os.Rename(staging -> cache)!
	segID := format.NewULID()
	_ = rem.Put(ctx, "/segments/"+segID+".seg", 100, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(append(make([]byte, 48), data...))), nil
	})
	_, err = st.CommitFlushedSegment(ctx, segID, 100, time.Now().Unix(), []store.FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: batch[0].Gen, StagingName: stagingName, PayloadOffset: 48},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create stale tmp file too.
	_ = os.WriteFile(filepath.Join(st.TmpDir(), "stale.tmp"), []byte("x"), 0o600)

	if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); err != nil {
		t.Fatalf("StartupRecover failed: %v", err)
	}
	if _, err := os.Stat(st.CachePath(name)); err != nil {
		t.Fatalf("expected StartupRecover to promote committed staging file to cache/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(st.TmpDir(), "stale.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale tmp purged")
	}

	// Startup fence rejects remote seq > local seq from another writer.
	_ = fl
	otherHdr := format.RMETHeader{Version: 1, MetaSeq: 5, WriterID: format.NewULID()}
	hb, _ := otherHdr.Encode()
	_ = rem.Put(ctx, "/meta/meta-000000000005.db.zst", int64(len(hb)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hb[:])), nil
	})
	if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); !errors.Is(err, ErrSplitBrainFence) {
		t.Fatalf("expected ErrSplitBrainFence on startup, got %v", err)
	}
}

type failGetStreamRemote struct {
	*fullMemRemote
}

func (f *failGetStreamRemote) GetStream(ctx context.Context, p string) (io.ReadCloser, int64, error) {
	if strings.HasPrefix(p, "/segments/") {
		return nil, 0, errors.New("network outage during segment stream")
	}
	return f.fullMemRemote.GetStream(ctx, p)
}

func TestCompactorCrashBeforePublishAndFatalRecoveryError(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 64<<20)
	sb := NewStagingBudget(64<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	ctx := context.Background()
	dataName := stageTestObject(t, st, sb, format.TypeData, []byte("expired-pack"))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	segs, _ := st.ActiveSegments(ctx)
	segID := segs[0].SegID

	// Tombstone expired pack, then commit compaction directly (simulating crash BEFORE PublishMetaIfDirty!).
	if _, err := st.DeleteObject(ctx, format.TypeData, dataName, time.Now().Add(-400*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitCompaction(ctx, nil, nil, []string{segID}, time.Now().Add(-336*time.Hour).Unix(), time.Now().Add(-time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Restart Store + Flusher + Compactor. Block meta PUT once to verify DRAINING segment is NOT deleted before meta publish!
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	cm2, _ := NewCacheManager(st2, 64<<20)
	sb2 := NewStagingBudget(64<<20, 0)
	rem.failNextPut.Store(true)
	fl2, _ := NewFlusher(FlusherConfig{Store: st2, DataRemote: rem, Cache: cm2, Staging: sb2})
	comp2, _ := NewCompactor(CompactorConfig{
		Store:      st2,
		DataRemote: rem,
		Flusher:    fl2,
		Pins:       NewReaderPins(),
		Staging:    sb2,
	})

	// First CompactOnce fails on meta PUT and MUST NOT delete DRAINING segID!
	if err := comp2.CompactOnce(ctx); err == nil {
		t.Fatal("expected CompactOnce to fail when meta publish fails")
	}
	if _, _, err := rem.GetStream(ctx, "/segments/"+segID+".seg"); err != nil {
		t.Fatalf("DRAINING segment was deleted before post-compaction meta publish: %v", err)
	}

	// Second CompactOnce succeeds: publishes meta-2 AND then deletes DRAINING segID.
	if err := comp2.CompactOnce(ctx); err != nil {
		t.Fatalf("second CompactOnce failed: %v", err)
	}
	if _, _, err := rem.GetStream(ctx, "/segments/"+segID+".seg"); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("expected DRAINING segment deleted after meta publish, err=%v", err)
	}

	// Verify RebuildFromSegments propagates fatal GetStream errors rather than silently publishing empty meta.
	_ = rem.Put(ctx, "/segments/"+format.NewULID()+".seg", 10, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("0123456789")), nil
	})
	failRem := &failGetStreamRemote{fullMemRemote: rem}
	err = RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    t.TempDir(),
		DataRemote: failRem,
		DiskCap:    64 << 20,
		StagingCap: 16 << 20,
	})
	if err == nil || !strings.Contains(err.Error(), "network outage") {
		t.Fatalf("expected fatal GetStream error to fail RebuildFromSegments, got %v", err)
	}
}
