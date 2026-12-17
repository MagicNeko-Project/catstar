package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	cm, _ := NewCacheManager(st, 64<<20, nil)
	sb := NewStagingBudget(64<<20, 0)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		OrphanMinAge:     24 * time.Hour,
		MinFreeDisk:      1024,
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
	if _, err := st.DeleteObject(ctx, "", format.TypeSnapshots, expMetaName, now.Add(-200*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, expDataName, now.Add(-200*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, graceName, now.Add(-10*time.Second).Unix()); err != nil {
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
	if _, err := os.Stat(st.MetaPath("", format.TypeSnapshots, sha256.Sum256(expMeta))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired meta/ file unlinked, stat err=%v", err)
	}
	_ = expMetaName
	if _, ok, _ := st.LookupObjectAnyState(ctx, "", format.TypeData, expDataName); ok {
		t.Fatal("expected expired data row deleted from SQLite")
	}
	if _, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, keepName); !ok {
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
	revived, err := st.Undelete(ctx, nil, now.Add(-60*time.Second).Unix(), nil)
	if err != nil || revived != 1 {
		t.Fatalf("Undelete graceData = %d err=%v", revived, err)
	}
	rec, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, graceName)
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
	cm, _ := NewCacheManager(st, 64<<20, nil)
	sb := NewStagingBudget(64<<20, 0)

	var key [store.MetaKeySize]byte
	_, _ = rand.Read(key[:])
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb, MetaKey: key[:]})

	ctx := context.Background()
	if err := st.EnsureRepo(ctx, "", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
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
	batchTail, _ := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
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
	if _, err := Bootstrap(ctx, BootstrapConfig{
		DataDir:    bootDir,
		DataRemote: rem,
		MetaKey:    key[:],
	}); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	stBoot, err := store.Open(bootDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, "", format.TypeData, data1Name); !ok {
		t.Fatal("missing data1 after bootstrap")
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, "", format.TypeData, data2Name); !ok {
		t.Fatal("missing tail-segment data2 after bootstrap")
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, "", format.TypeData, stagedOnlyName); ok {
		t.Fatal("unexpected unuploaded stagedOnly row survived bootstrap")
	}
	cfgMetaPath := stBoot.MetaPath("", format.TypeConfig, sha256.Sum256([]byte("repo-cfg")))
	if _, err := os.Stat(cfgMetaPath); !os.IsNotExist(err) {
		t.Fatalf("expected bootstrap to defer meta/ hydration, stat err = %v", err)
	}
	if unhydrated, remErr, herr := HydrateMissingPinnedMetaBestEffort(ctx, stBoot, rem, nil); herr != nil || remErr != nil || unhydrated != 0 {
		t.Fatalf("HydrateMissingPinnedMetaBestEffort = (%d, %v, %v), want (0, nil, nil)", unhydrated, remErr, herr)
	}
	if _, err := os.Stat(cfgMetaPath); err != nil {
		t.Fatalf("missing hydrated config in meta/ after hydration: %v", err)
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
	if _, err := RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    rebuildDir,
		DataRemote: rem,
		MetaKey:    key[:],
	}); err != nil {
		t.Fatalf("RebuildFromSegments failed: %v", err)
	}

	stReb, err := store.Open(rebuildDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stReb.Close() }()
	if _, ok, _ := stReb.LookupActiveObject(ctx, "", format.TypeData, data1Name); !ok {
		t.Fatal("missing data1 after rebuild-from-segments")
	}
	if _, ok, _ := stReb.LookupActiveObject(ctx, "", format.TypeData, data2Name); !ok {
		t.Fatal("missing data2 after rebuild-from-segments")
	}
	if _, err := os.Stat(stReb.MetaPath("", format.TypeConfig, sha256.Sum256([]byte("repo-cfg")))); err != nil {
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
	cm, _ := NewCacheManager(st, 64<<20, nil)
	sb := NewStagingBudget(64<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	ctx := context.Background()
	data := []byte("crash-window-pack")
	sum := sha256.Sum256(data)
	name := format.ObjectNameFromDigest(format.TypeData, sum)
	stagingName := "data-" + name + "." + format.NewULID()
	_ = os.WriteFile(st.StagingPath(stagingName), data, 0o600)
	_, _ = st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(data)), sum, stagingName, time.Now().Unix())
	batch, _ := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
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
	cm, _ := NewCacheManager(st, 64<<20, nil)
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
	if _, err := st.DeleteObject(ctx, "", format.TypeData, dataName, time.Now().Add(-400*time.Hour).Unix()); err != nil {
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
	cm2, _ := NewCacheManager(st2, 64<<20, nil)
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
	_, err = RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    t.TempDir(),
		DataRemote: failRem,
	})
	if err == nil || !strings.Contains(err.Error(), "network outage") {
		t.Fatalf("expected fatal GetStream error to fail RebuildFromSegments, got %v", err)
	}
}

type strictMetaDirRemote struct {
	*fullMemRemote
	metaDirExists atomic.Bool
}

func (r *strictMetaDirRemote) EnsureDirs(_ context.Context, dirs ...string) error {
	for _, d := range dirs {
		if strings.Trim(d, "/") == "meta" {
			r.metaDirExists.Store(true)
		}
	}
	return nil
}

func (r *strictMetaDirRemote) List(ctx context.Context, dir string) ([]remote.RemoteEntry, error) {
	if strings.Trim(dir, "/") == "meta" && !r.metaDirExists.Load() {
		return nil, remote.ErrNotFound
	}
	return r.fullMemRemote.List(ctx, dir)
}

func (r *strictMetaDirRemote) Put(ctx context.Context, path string, size int64, getBody func() (io.ReadCloser, error)) error {
	if strings.HasPrefix(path, "/meta/") && !r.metaDirExists.Load() {
		return errors.New("HTTP 409 Conflict: missing /meta parent collection")
	}
	return r.fullMemRemote.Put(ctx, path, size, getBody)
}

func TestRebuildFromSegmentsEnsuresMetaDirOnStrictWebDAV(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	st, err := store.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	rem := &strictMetaDirRemote{fullMemRemote: newFullMemRemote()}
	rem.metaDirExists.Store(true)
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"strict-dav"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Wipe /meta collection completely (simulating missing WebDAV parent directory).
	metas, _ := rem.fullMemRemote.List(ctx, "/meta")
	for _, m := range metas {
		_ = rem.Delete(ctx, "/meta/"+m.Name)
	}
	rem.metaDirExists.Store(false)

	rebuildDir := t.TempDir()
	if _, err := RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    rebuildDir,
		DataRemote: rem,
	}); err != nil {
		t.Fatalf("RebuildFromSegments on strict WebDAV with missing /meta failed: %v", err)
	}
	if !rem.metaDirExists.Load() {
		t.Fatal("expected EnsureDirs(meta) to be called")
	}

	// Direct Flusher.PublishMetaIfDirty also recreates missing /meta collection before PUT.
	st2, err := store.Open(rebuildDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	rem.metaDirExists.Store(false)
	cm2, _ := NewCacheManager(st2, 16<<20, nil)
	sb2 := NewStagingBudget(16<<20, 0)
	fl2, _ := NewFlusher(FlusherConfig{Store: st2, DataRemote: rem, Cache: cm2, Staging: sb2})
	fl2.MarkMetaDirty()
	if err := fl2.PublishMetaIfDirty(ctx); err != nil {
		t.Fatalf("Flusher.PublishMetaIfDirty with missing /meta failed: %v", err)
	}
	if !rem.metaDirExists.Load() {
		t.Fatal("expected Flusher.PublishMetaIfDirty to call EnsureDirs(meta)")
	}
}

func TestBootstrapAndExportFailFastOnKeyMismatchAndPreserveLocalState(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	st, err := store.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)

	// Publish seq=1 unencrypted, then seq=2 encrypted.
	flPlain, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"key-test"}`))
	if err := flPlain.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	var metaKey [32]byte
	_, _ = rand.Read(metaKey[:])
	flEnc, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb, MetaKey: metaKey[:]})
	stageTestObject(t, st, sb, format.TypeSnapshots, []byte(`{"snap":"enc"}`))
	if err := flEnc.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Populate an existing dataDir with sentinel files to verify failed Bootstrap does not wipe them.
	targetDir := t.TempDir()
	if err := store.EnsureLayout(targetDir); err != nil {
		t.Fatal(err)
	}
	sentinelStaging := filepath.Join(targetDir, "staging", "keep-me")
	sentinelMeta := filepath.Join(targetDir, "meta", "config")
	sentinelDB := filepath.Join(targetDir, "meta.db")
	_ = os.WriteFile(sentinelStaging, []byte("unflushed"), 0o600)
	_ = os.WriteFile(sentinelMeta, []byte("old-meta"), 0o600)
	_ = os.WriteFile(sentinelDB, []byte("old-db"), 0o600)

	// Missing key must fail fast with ErrKeyRequired, preserve local sentinels, and NOT delete seq=2!
	_, err = Bootstrap(ctx, BootstrapConfig{
		DataDir:    targetDir,
		DataRemote: rem,
		MetaKey:    nil,
	})
	if !errors.Is(err, store.ErrKeyRequired) {
		t.Fatalf("Bootstrap without key got %v, want ErrKeyRequired", err)
	}
	for _, p := range []string{sentinelStaging, sentinelMeta, sentinelDB} {
		if _, serr := os.Stat(p); serr != nil {
			t.Fatalf("failed Bootstrap wiped existing local file %s: %v", p, serr)
		}
	}
	if _, _, gerr := rem.GetStream(ctx, "/meta/meta-000000000002.db.zst.enc"); gerr != nil {
		t.Fatalf("Bootstrap deleted valid encrypted snapshot seq=2: %v", gerr)
	}

	// Export without key must also fail fast with ErrKeyRequired.
	_, err = Export(ctx, ExportConfig{
		DestDir:    filepath.Join(t.TempDir(), "exp-nokey"),
		DataRemote: rem,
		MetaKey:    nil,
	})
	if !errors.Is(err, store.ErrKeyRequired) {
		t.Fatalf("Export without key got %v, want ErrKeyRequired", err)
	}

	// Unencrypted latest with key configured must fail fast with ErrUnencryptedSnapshot.
	_ = rem.Delete(ctx, "/meta/meta-000000000002.db.zst.enc")
	_, err = Bootstrap(ctx, BootstrapConfig{
		DataDir:    targetDir,
		DataRemote: rem,
		MetaKey:    metaKey[:],
	})
	if !errors.Is(err, store.ErrUnencryptedSnapshot) {
		t.Fatalf("Bootstrap on plaintext with key got %v, want ErrUnencryptedSnapshot", err)
	}
}

type failGetRangeOnceRemote struct {
	*fullMemRemote
	failOnce atomic.Bool
}

func (r *failGetRangeOnceRemote) GetRange(ctx context.Context, path string, start, end int64) (io.ReadCloser, error) {
	if r.failOnce.Swap(false) {
		return nil, errors.New("temporary 503 during GetRange")
	}
	return r.fullMemRemote.GetRange(ctx, path, start, end)
}

func TestTransientGetRangeDuringInflightRecoveryDoesNotTriggerFence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &failGetRangeOnceRemote{fullMemRemote: newFullMemRemote()}
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)

	var fenceFired atomic.Bool
	fl, _ := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
		OnFatalFence: func(error) {
			fenceFired.Store(true)
		},
	})

	// Simulate interrupted publish: seq=1 uploaded by THIS writer, inflight_meta_seq=1, local meta_seq=0.
	if err := st.BeginMetaPublish(ctx, 1); err != nil {
		t.Fatal(err)
	}
	tmpSnap := filepath.Join(st.TmpDir(), "own-inflight.meta")
	if err := st.ExportSnapshot(ctx, tmpSnap, "meta-000000000001.db.zst", 1, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(tmpSnap)
	_ = rem.Put(ctx, "/meta/meta-000000000001.db.zst", int64(len(raw)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	})

	// Transient GetRange error must NOT trigger ErrSplitBrainFence or fire OnFatalFence.
	rem.failOnce.Store(true)
	fl.MarkMetaDirty()
	err = fl.PublishMetaIfDirty(ctx)
	if err == nil {
		t.Fatal("expected transient GetRange error")
	}
	if errors.Is(err, ErrSplitBrainFence) || fenceFired.Load() {
		t.Fatalf("transient GetRange falsely triggered split-brain fence: err=%v fenceFired=%v", err, fenceFired.Load())
	}

	// Next retry succeeds, recovers inflight seq=1, and publishes seq=2!
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatalf("retry after transient GetRange failed: %v", err)
	}
	seq, _ := st.MetaSeq(ctx)
	if seq != 2 {
		t.Fatalf("meta_seq after recovery publish = %d, want 2", seq)
	}
}

func TestNewCompactorRejectsInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rem := newFullMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	pins := NewReaderPins()

	invalid := []CompactorConfig{
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, TombstoneGrace: -time.Second},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: -0.1},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: 1.0},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: 35},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: math.NaN()},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: math.Inf(1)},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, CompactThreshold: math.Inf(-1)},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, MinFreeDisk: -1},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, ReadMode: CompactReadMode("invalid")},
		{Store: st, DataRemote: rem, Flusher: fl, Pins: pins, Staging: sb, RangeMaxGap: -1},
	}
	for i, cfg := range invalid {
		if _, err := NewCompactor(cfg); err == nil {
			t.Fatalf("case %d: NewCompactor succeeded for invalid config %+v", i, cfg)
		}
	}
}

func TestCompactorAbortsRepackWhenFreeDiskBelowHeadroom(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	// Flush 1 live pack + 2 expired packs into one segment so it qualifies for compaction with retained bytes.
	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("K"), 100))
	d1 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("A"), 500))
	d2 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("B"), 500))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	oldTS := time.Now().Add(-500 * time.Hour).Unix()
	if _, err := st.DeleteObject(ctx, "", format.TypeData, d1, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, d2, oldTS); err != nil {
		t.Fatal(err)
	}

	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             NewReaderPins(),
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Hour,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		MinFreeDisk:      1 << 60, // impossible headroom -> must refuse before writing tmp/compact-*.seg
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)

	err = comp.CompactOnce(ctx)
	if !errors.Is(err, ErrInsufficientDisk) {
		t.Fatalf("CompactOnce with insufficient disk headroom got %v, want ErrInsufficientDisk", err)
	}
	entries, _ := os.ReadDir(st.TmpDir())
	if len(entries) != 0 {
		t.Fatalf("expected no scratch files created in tmp/, got %d", len(entries))
	}
}

func TestCompactorFencesIdleWriterBeforeOrphanSweep(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)

	var fenceFired atomic.Bool
	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
		OnFatalFence: func(error) {
			fenceFired.Store(true)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Publish seq=1 so local state is clean (metaDirty == false).
	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("A"), 64))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate another writer advancing remote meta to seq=2 and owning an older remote .seg unknown locally.
	otherHdr := format.RMETHeader{Version: 1, MetaSeq: 2, WriterID: format.NewULID()}
	hb, err := otherHdr.Encode()
	if err != nil {
		t.Fatal(err)
	}
	_ = rem.Put(ctx, "/meta/meta-000000000002.db.zst", int64(len(hb)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hb[:])), nil
	})
	var oldGen format.ULIDGenerator
	otherSegID := oldGen.Next(time.Now().Add(-48 * time.Hour))
	_ = rem.Put(ctx, "/segments/"+otherSegID+".seg", 16, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("other-writer-seg")), nil
	})

	comp, err := NewCompactor(CompactorConfig{
		Store:      st,
		DataRemote: rem,
		Flusher:    fl,
		Pins:       NewReaderPins(),
		Staging:    sb,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = comp.CompactOnce(ctx)
	if !errors.Is(err, ErrSplitBrainFence) || !fenceFired.Load() {
		t.Fatalf("CompactOnce on fenced idle writer got err=%v fenceFired=%v, want ErrSplitBrainFence + callback", err, fenceFired.Load())
	}
	if _, _, gerr := rem.GetStream(ctx, "/segments/"+otherSegID+".seg"); gerr != nil {
		t.Fatalf("fenced idle writer deleted another writer's segment: %v", gerr)
	}
}

func TestMultiRepoMixedSegmentCoalesceCompactRebuildAndExport(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, err := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	if err != nil {
		t.Fatal(err)
	}

	repoA := "alice/laptop"
	repoB := "bob/nas"
	if err := st.EnsureRepo(ctx, repoA, 100); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureRepo(ctx, repoB, 100); err != nil {
		t.Fatal(err)
	}

	cfgA := []byte(`{"id":"repo-a"}`)
	cfgB := []byte(`{"id":"repo-b"}`)
	dataA := bytes.Repeat([]byte("A"), 200)
	dataB := bytes.Repeat([]byte("B"), 200)
	dropB := bytes.Repeat([]byte("X"), 1200)

	stageTestObjectForRepo(t, st, sb, repoA, format.TypeConfig, cfgA)
	stageTestObjectForRepo(t, st, sb, repoB, format.TypeConfig, cfgB)
	nameA := stageTestObjectForRepo(t, st, sb, repoA, format.TypeData, dataA)
	nameB := stageTestObjectForRepo(t, st, sb, repoB, format.TypeData, dataB)
	dropBName := stageTestObjectForRepo(t, st, sb, repoB, format.TypeData, dropB)

	// Both repos coalesce into a single mixed remote .seg file.
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	segs, _ := rem.List(ctx, "/segments")
	if len(segs) != 1 {
		t.Fatalf("expected 1 mixed-repo segment, got %d", len(segs))
	}

	// Expire dropB in repoB and compact -> surviving objects from BOTH repos repack cleanly.
	time.Sleep(1100 * time.Millisecond)
	oldTS := time.Now().Add(-500 * time.Hour).Unix()
	if _, err := st.DeleteObject(ctx, repoB, format.TypeData, dropBName, oldTS); err != nil {
		t.Fatal(err)
	}
	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             NewReaderPins(),
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Hour,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := comp.CompactOnce(ctx); err != nil {
		t.Fatalf("CompactOnce failed: %v", err)
	}

	// Repo-scoped Undelete revives only the requested repo.
	nowTS := time.Now().Unix()
	if _, err := st.DeleteObject(ctx, repoA, format.TypeData, nameA, nowTS); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, repoB, format.TypeData, nameB, nowTS); err != nil {
		t.Fatal(err)
	}
	revA, err := st.Undelete(ctx, &repoA, nowTS-10, nil)
	if err != nil || revA != 1 {
		t.Fatalf("Undelete(repoA) = (%d, %v), want (1, nil)", revA, err)
	}
	if _, ok, _ := st.LookupActiveObject(ctx, repoA, format.TypeData, nameA); !ok {
		t.Fatal("expected repoA data revived")
	}
	if _, ok, _ := st.LookupActiveObject(ctx, repoB, format.TypeData, nameB); ok {
		t.Fatal("expected repoB data to remain tombstoned")
	}
	if _, err := st.Undelete(ctx, &repoB, nowTS-10, nil); err != nil {
		t.Fatal(err)
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatal(err)
	}

	// Export without --repo must fail fast when named repos exist.
	if _, err := Export(ctx, ExportConfig{DestDir: filepath.Join(t.TempDir(), "ambig"), DataRemote: rem}); err == nil {
		t.Fatal("expected Export without Repo to fail when named repos exist")
	}

	// Export repoA from meta-{seq} and repoB from raw segments.
	destA := filepath.Join(t.TempDir(), "exp-a")
	repA, err := Export(ctx, ExportConfig{DestDir: destA, Repo: repoA, DataRemote: rem})
	if err != nil || repA.ObjectsExported != 2 {
		t.Fatalf("Export(repoA) = (%+v, %v), want 2 objects", repA, err)
	}
	gotCfgA, err := os.ReadFile(filepath.Join(destA, "config"))
	if err != nil || !bytes.Equal(gotCfgA, cfgA) {
		t.Fatalf("exported repoA config = %q err=%v, want %q", gotCfgA, err, cfgA)
	}

	destB := filepath.Join(t.TempDir(), "exp-b")
	repB, err := Export(ctx, ExportConfig{DestDir: destB, Repo: repoB, DataRemote: rem, FromSegments: true})
	if err != nil || repB.ObjectsExported < 2 {
		t.Fatalf("Export(repoB, FromSegments) = (%+v, %v), want >=2 objects", repB, err)
	}
	gotCfgB, err := os.ReadFile(filepath.Join(destB, "config"))
	if err != nil || !bytes.Equal(gotCfgB, cfgB) {
		t.Fatalf("exported repoB config = %q err=%v, want %q", gotCfgB, err, cfgB)
	}

	// RebuildFromSegments restores both repos and hydrates isolated meta/ paths.
	metas, _ := rem.List(ctx, "/meta")
	for _, m := range metas {
		_ = rem.Delete(ctx, "/meta/"+m.Name)
	}
	rebDir := t.TempDir()
	if _, err := RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    rebDir,
		DataRemote: rem,
	}); err != nil {
		t.Fatalf("RebuildFromSegments failed: %v", err)
	}
	stReb, err := store.Open(rebDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stReb.Close() }()
	// RebuildFromSegments must NOT fabricate a phantom root repo "".
	rebRepos, err := stReb.ListRepos(ctx)
	if err != nil || len(rebRepos) != 2 || rebRepos[0] != repoA || rebRepos[1] != repoB {
		t.Fatalf("rebuilt ListRepos = %+v err=%v, want [%s %s]", rebRepos, err, repoA, repoB)
	}
	// Explicit root repo export works alongside named repos when RepoSpecified=true.
	stageTestObjectForRepo(t, st, sb, "", format.TypeConfig, []byte(`{"id":"root-repo"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	destRoot := filepath.Join(t.TempDir(), "exp-root")
	repRoot, err := Export(ctx, ExportConfig{DestDir: destRoot, Repo: "", RepoSpecified: true, DataRemote: rem})
	if err != nil || repRoot.ObjectsExported != 1 {
		t.Fatalf("Export(explicit root) = (%+v, %v), want 1 object", repRoot, err)
	}
	// Staging filename round-trip for root, 1-segment, and 2-segment repos.
	for _, repo := range []string{"", "laptop", "alice/laptop"} {
		fn := formatStagingFilename(repo, format.TypeData, nameA)
		gotRepo, gotType, gotName, ok := parseStagingFilename(fn)
		if !ok || gotRepo != repo || gotType != format.TypeData || gotName != nameA {
			t.Fatalf("parseStagingFilename(%q) = (%q, %q, %q, %v)", fn, gotRepo, gotType, gotName, ok)
		}
	}
	for _, tc := range []struct {
		repo string
		cfg  []byte
		data string
	}{
		{repoA, cfgA, nameA},
		{repoB, cfgB, nameB},
	} {
		if _, ok, _ := stReb.LookupActiveObject(ctx, tc.repo, format.TypeData, tc.data); !ok {
			t.Fatalf("missing %s data after rebuild", tc.repo)
		}
		raw, err := os.ReadFile(stReb.MetaPath(tc.repo, format.TypeConfig, sha256.Sum256(tc.cfg)))
		if err != nil || !bytes.Equal(raw, tc.cfg) {
			t.Fatalf("rebuilt %s config = %q err=%v, want %q", tc.repo, raw, err, tc.cfg)
		}
	}
}

func TestFenceRejectsSameSeqDifferentWriter(t *testing.T) {
	ctx := context.Background()
	rem := newFullMemRemote()

	// Writer A publishes meta-1.
	stA, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stA.Close() }()
	sbA := NewStagingBudget(64<<20, 0)
	cmA, _ := NewCacheManager(stA, 64<<20, sbA)
	flA, _ := NewFlusher(FlusherConfig{Store: stA, DataRemote: rem, Cache: cmA, Staging: sbA})
	stageTestObject(t, stA, sbA, format.TypeConfig, []byte("cfg-a"))
	if err := flA.FlushAndPublish(ctx); err != nil {
		t.Fatalf("Writer A FlushAndPublish failed: %v", err)
	}

	// Writer B (distinct writer_id) independently overwrites meta-1 at the same sequence number.
	stB, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stB.Close() }()
	sbB := NewStagingBudget(64<<20, 0)
	cmB, _ := NewCacheManager(stB, 64<<20, sbB)
	flB, _ := NewFlusher(FlusherConfig{Store: stB, DataRemote: rem, Cache: cmB, Staging: sbB})
	stageTestObject(t, stB, sbB, format.TypeConfig, []byte("cfg-b"))
	if err := flB.PublishMetaTakeover(ctx); err != nil {
		t.Fatalf("Writer B takeover failed: %v", err)
	}
	// Overwrite meta-1 with Writer B's header explicitly to simulate concurrent seq=1 collision.
	hdrB, err := (format.RMETHeader{
		Version:  1,
		MetaSeq:  1,
		WriterID: mustWriterID(t, stB),
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := rem.Put(ctx, "/meta/"+MetaSnapshotFilename(1, false), int64(len(hdrB)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hdrB[:])), nil
	}); err != nil {
		t.Fatal(err)
	}

	// Writer A must detect the writer_id mismatch even though remoteMaxSeq == localSeq (1).
	if err := flA.CheckFence(ctx); !errors.Is(err, ErrSplitBrainFence) {
		t.Fatalf("Writer A CheckFence err = %v, want ErrSplitBrainFence", err)
	}
}

func mustWriterID(t *testing.T, st *store.Store) string {
	t.Helper()
	id, err := st.WriterID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestInflightPartialMetaSelfHealing(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"truncated-20b", bytes.Repeat([]byte("A"), 20)},
		{"corrupt-64b-garbage", bytes.Repeat([]byte("X"), format.RMETHeaderSize)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rem := newFullMemRemote()
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()

			sb := NewStagingBudget(64<<20, 0)
			cm, _ := NewCacheManager(st, 64<<20, sb)
			fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

			stageTestObject(t, st, sb, format.TypeConfig, []byte("cfg"))
			if err := fl.FlushAndPublish(ctx); err != nil {
				t.Fatalf("initial FlushAndPublish failed: %v", err)
			}

			// Simulate interrupted PUT for seq=2 leaving partial/corrupt bytes on remote.
			if err := st.BeginMetaPublish(ctx, 2); err != nil {
				t.Fatal(err)
			}
			badName := MetaSnapshotFilename(2, false)
			if err := rem.Put(ctx, "/meta/"+badName, int64(len(tc.payload)), func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(tc.payload)), nil
			}); err != nil {
				t.Fatal(err)
			}

			if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); err != nil {
				t.Fatalf("StartupRecover failed to heal %s: %v", tc.name, err)
			}
			if rc, _, gerr := rem.GetStream(ctx, "/meta/"+badName); !errors.Is(gerr, remote.ErrNotFound) {
				if rc != nil {
					_ = rc.Close()
				}
				t.Fatalf("partial remote %s was not cleaned up (get err=%v)", badName, gerr)
			}
			fl.MarkMetaDirty()
			if err := fl.PublishMetaIfDirty(ctx); err != nil {
				t.Fatalf("PublishMetaIfDirty after healing failed: %v", err)
			}
			seq, err := st.MetaSeq(ctx)
			if err != nil || seq != 3 {
				t.Fatalf("MetaSeq = %d err=%v, want 3", seq, err)
			}
		})
	}

	// Valid RMET header from another writer at inflightSeq=2 must still trigger ErrSplitBrainFence.
	t.Run("foreign-writer-valid-header-fences", func(t *testing.T) {
		ctx := context.Background()
		rem := newFullMemRemote()
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		if err := st.BeginMetaPublish(ctx, 2); err != nil {
			t.Fatal(err)
		}
		hdr, err := (format.RMETHeader{
			Version:  1,
			MetaSeq:  2,
			WriterID: format.NewULID(),
		}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		if err := rem.Put(ctx, "/meta/"+MetaSnapshotFilename(2, false), int64(len(hdr)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(hdr[:])), nil
		}); err != nil {
			t.Fatal(err)
		}
		sb := NewStagingBudget(64<<20, 0)
		cm, _ := NewCacheManager(st, 64<<20, sb)
		if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); !errors.Is(err, ErrSplitBrainFence) {
			t.Fatalf("StartupRecover err = %v, want ErrSplitBrainFence", err)
		}
	})

	// Valid RMETMagic with a newer version must trigger ErrSplitBrainFence and NOT be deleted.
	t.Run("newer-version-rmet-fences", func(t *testing.T) {
		ctx := context.Background()
		rem := newFullMemRemote()
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		if err := st.BeginMetaPublish(ctx, 2); err != nil {
			t.Fatal(err)
		}
		var raw [format.RMETHeaderSize]byte
		copy(raw[0:8], format.RMETMagic)
		raw[9] = 2 // unsupported future RMET version 2
		snapPath := "/meta/" + MetaSnapshotFilename(2, false)
		if err := rem.Put(ctx, snapPath, int64(len(raw)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw[:])), nil
		}); err != nil {
			t.Fatal(err)
		}
		sb := NewStagingBudget(64<<20, 0)
		cm, _ := NewCacheManager(st, 64<<20, sb)
		if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); !errors.Is(err, ErrSplitBrainFence) {
			t.Fatalf("StartupRecover err = %v, want ErrSplitBrainFence", err)
		}
		if rc, _, gerr := rem.GetStream(ctx, snapPath); gerr != nil {
			t.Fatalf("newer-version snapshot %s was deleted (get err=%v)", snapPath, gerr)
		} else {
			_ = rc.Close()
		}
	})
}

func TestMutableConfigPinIntegrity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	c1 := []byte(`{"id":"config-v1"}`)
	c2 := []byte(`{"id":"config-v2"}`)
	c2MetaPath := st.MetaPath("", format.TypeConfig, sha256.Sum256(c2))

	// Flush C1 to remote, delete config, stage C2 without linking C2, and flush.
	stageTestObject(t, st, sb, format.TypeConfig, c1)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeConfig, "config", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	stageTestObject(t, st, sb, format.TypeConfig, c2)
	_ = os.Remove(c2MetaPath)

	// Flush must link C2 at its content-addressed meta/config/<sha256> path.
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(c2MetaPath)
	if err != nil || !bytes.Equal(got, c2) {
		t.Fatalf("meta/config/<sha2> after flush = %q err=%v, want %q", got, err, c2)
	}

	// Missing meta/config/<sha2> + orphan staging file holding stale C1 must NOT link C1.
	if err := os.Remove(c2MetaPath); err != nil {
		t.Fatal(err)
	}
	orphanStaging := st.StagingPath(formatStagingFilename("", format.TypeConfig, "config"))
	if err := os.WriteFile(orphanStaging, c1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); err != nil {
		t.Fatalf("StartupRecover (orphan config) failed: %v", err)
	}
	got, err = os.ReadFile(c2MetaPath)
	if err != nil || !bytes.Equal(got, c2) {
		t.Fatalf("meta/config/<sha2> after orphan StartupRecover = %q err=%v, want %q", got, err, c2)
	}
}

func TestBootstrapTailReplayPreservesCompactedTombstone(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Hour,
		OrphanMinAge:     24 * time.Hour,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage keep (100B), graceTomb (50B), and expired (2000B) so S1 qualifies for compaction (< 50% retained).
	keepName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("K"), 100))
	tombName := stageTestObject(t, st, sb, format.TypeSnapshots, bytes.Repeat([]byte("T"), 50))
	expName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("E"), 2000))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := st.DeleteObject(ctx, "", format.TypeSnapshots, tombName, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, expName, now-500); err != nil {
		t.Fatal(err)
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatal(err)
	}

	// Compact S1 -> S2 (retaining keep + tomb), then delete meta-3 so Bootstrap restores meta-2 and replays S2.
	time.Sleep(1100 * time.Millisecond)
	if err := comp.CompactOnce(ctx); err != nil {
		t.Fatalf("CompactOnce failed: %v", err)
	}
	_ = rem.Delete(ctx, "/meta/"+MetaSnapshotFilename(3, false))

	bootDir := t.TempDir()
	if _, err := Bootstrap(ctx, BootstrapConfig{
		DataDir:    bootDir,
		DataRemote: rem,
	}); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	stBoot, err := store.Open(bootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stBoot.Close() }()

	if _, ok, _ := stBoot.LookupActiveObject(ctx, "", format.TypeData, keepName); !ok {
		t.Fatal("keep object missing after bootstrap")
	}
	if _, ok, _ := stBoot.LookupActiveObject(ctx, "", format.TypeSnapshots, tombName); ok {
		t.Fatal("tombstoned snapshot was resurrected by tail-segment replay")
	}
	tombRec, found, err := stBoot.LookupObjectAnyState(ctx, "", format.TypeSnapshots, tombName)
	if err != nil || !found || tombRec.LiveState != "TOMBSTONED" {
		t.Fatalf("tombstoned snapshot state = %+v found=%v err=%v, want TOMBSTONED", tombRec, found, err)
	}
	revived, err := stBoot.Undelete(ctx, nil, 0, nil)
	if err != nil || revived < 1 {
		t.Fatalf("Undelete after bootstrap = (%d, %v), want >= 1", revived, err)
	}
}

func TestExportFromSegmentsRejectsAmbiguousMultiRepo(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	// Put root-repo object in Segment 1 and named-repo object in Segment 2 so root files are written before named repo is seen.
	stageTestObjectForRepo(t, st, sb, "", format.TypeConfig, []byte(`{"id":"root"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	stageTestObjectForRepo(t, st, sb, "laptop", format.TypeConfig, []byte(`{"id":"laptop"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	destAmbiguous := t.TempDir()
	if _, err := Export(ctx, ExportConfig{
		DestDir:      destAmbiguous,
		DataRemote:   rem,
		FromSegments: true,
	}); err == nil || !strings.Contains(err.Error(), "laptop") {
		t.Fatalf("Export(FromSegments, unspecified repo) err = %v, want error listing laptop", err)
	}
	if entries, rerr := os.ReadDir(destAmbiguous); rerr != nil || len(entries) != 0 {
		t.Fatalf("expected destination dir cleaned up on ambiguous export error, entries=%v err=%v", entries, rerr)
	}

	// Immediate retry into the same destination dir with explicit --repo succeeds.
	rep, err := Export(ctx, ExportConfig{
		DestDir:       destAmbiguous,
		Repo:          "laptop",
		RepoSpecified: true,
		DataRemote:    rem,
		FromSegments:  true,
	})
	if err != nil || rep.ObjectsExported != 1 {
		t.Fatalf("Export(FromSegments, laptop) = (%+v, %v), want 1 object", rep, err)
	}
}

type blockingVerifyRangeRemote struct {
	*fullMemRemote
	entered chan struct{}
	release chan struct{}
}

func (b *blockingVerifyRangeRemote) GetRange(ctx context.Context, p string, start, end int64) (io.ReadCloser, error) {
	if strings.HasPrefix(p, "/segments/") {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		<-b.release
	}
	return b.fullMemRemote.GetRange(ctx, p, start, end)
}

func TestVerifyAcquiresReaderPinsDuringSampling(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &blockingVerifyRangeRemote{
		fullMemRemote: newFullMemRemote(),
		entered:       make(chan struct{}, 1),
		release:       make(chan struct{}),
	}
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("V"), 256))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	segs, err := st.ActiveSegments(ctx)
	if err != nil || len(segs) != 1 {
		t.Fatalf("ActiveSegments = (%d, %v), want 1", len(segs), err)
	}
	segID := segs[0].SegID

	type verifyRes struct {
		rep VerifyReport
		err error
	}
	done := make(chan verifyRes, 1)
	go func() {
		rep, verr := Verify(ctx, VerifyConfig{
			Store:       st,
			DataRemote:  rem,
			Pins:        pins,
			SampleCount: 1,
		})
		done <- verifyRes{rep, verr}
	}()

	<-rem.entered
	if pins.TryMarkDeleting(segID) {
		t.Fatal("TryMarkDeleting succeeded while Verify held reader pin")
	}
	close(rem.release)

	res := <-done
	if res.err != nil || res.rep.SamplesAttempted != 1 || len(res.rep.SamplesFailed) != 0 {
		t.Fatalf("Verify = (%+v, %v), want 1 attempted, 0 failed", res.rep, res.err)
	}
	if !pins.TryMarkDeleting(segID) {
		t.Fatal("TryMarkDeleting failed after Verify released reader pin")
	}
}

type unknownSizeListRemote struct {
	*fullMemRemote
}

func (u *unknownSizeListRemote) List(ctx context.Context, dir string) ([]remote.RemoteEntry, error) {
	entries, err := u.fullMemRemote.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		entries[i].Size = -1
	}
	return entries, nil
}

func TestUnknownRemoteSizeFencesAndVerifies(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &unknownSizeListRemote{fullMemRemote: newFullMemRemote()}
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("U"), 128))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify must not report SizeMismatches when PROPFIND omits getcontentlength (Size == -1).
	rep, err := Verify(ctx, VerifyConfig{Store: st, DataRemote: rem, MetaRemote: rem})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if len(rep.SizeMismatches) != 0 {
		t.Fatalf("SizeMismatches = %+v, want empty when remote omits size", rep.SizeMismatches)
	}

	// Inflight fence recovery with Size == -1 must inspect header via GetRange and fence on foreign writer.
	if err := st.BeginMetaPublish(ctx, 2); err != nil {
		t.Fatal(err)
	}
	hdr, err := (format.RMETHeader{Version: 1, MetaSeq: 2, WriterID: format.NewULID()}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	snapPath := "/meta/" + MetaSnapshotFilename(2, false)
	if err := rem.Put(ctx, snapPath, int64(len(hdr)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hdr[:])), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := StartupRecover(ctx, st, rem, rem, cm, sb, nil); !errors.Is(err, ErrSplitBrainFence) {
		t.Fatalf("StartupRecover err = %v, want ErrSplitBrainFence", err)
	}
	if rc, _, gerr := rem.GetStream(ctx, snapPath); gerr != nil {
		t.Fatalf("foreign snapshot %s was deleted despite Size == -1 (err=%v)", snapPath, gerr)
	} else {
		_ = rc.Close()
	}
}

func TestCompactorFencesBeforeRepackUpload(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		OrphanMinAge:     24 * time.Hour,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("K"), 100))
	expName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("E"), 2000))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, expName, time.Now().Unix()-500); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)

	// Another writer advances remote meta_seq to 2.
	hdr, err := (format.RMETHeader{Version: 1, MetaSeq: 2, WriterID: format.NewULID()}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := rem.Put(ctx, "/meta/"+MetaSnapshotFilename(2, false), int64(len(hdr)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hdr[:])), nil
	}); err != nil {
		t.Fatal(err)
	}

	segsBefore, _ := rem.List(ctx, "/segments")
	if err := comp.CompactOnce(ctx); !errors.Is(err, ErrSplitBrainFence) {
		t.Fatalf("CompactOnce err = %v, want ErrSplitBrainFence", err)
	}
	segsAfter, _ := rem.List(ctx, "/segments")
	if len(segsAfter) != len(segsBefore) {
		t.Fatalf("CompactOnce uploaded %d zombie segments before fencing", len(segsAfter)-len(segsBefore))
	}
}

func TestVerifyDoesNotLeakPinOnZeroByteRefresh(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	// Flush non-empty config to seg1.
	stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"v1"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	rec1, ok, err := st.LookupActiveObject(ctx, "", format.TypeConfig, "config")
	if err != nil || !ok {
		t.Fatalf("LookupActiveObject v1 = (%+v, %v, %v)", rec1, ok, err)
	}

	// Replace config with 0-byte payload on seg2, then mark seg1 deleting in ReaderPins so Verify refreshes to seg2.
	if _, err := st.DeleteObject(ctx, "", format.TypeConfig, "config", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	stageTestObject(t, st, sb, format.TypeConfig, nil)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	rec2, ok, err := st.LookupActiveObject(ctx, "", format.TypeConfig, "config")
	if err != nil || !ok || rec2.Size != 0 {
		t.Fatalf("LookupActiveObject v2 = (%+v, %v, %v), want Size=0", rec2, ok, err)
	}

	// Verify with SampleCount=1 on the 0-byte refreshed config must not leak a pin on rec2.SegID.
	if !pins.TryMarkDeleting(rec1.SegID) {
		t.Fatal("failed to mark seg1 deleting")
	}
	rep, err := Verify(ctx, VerifyConfig{
		Store:       st,
		DataRemote:  rem,
		Pins:        pins,
		SampleCount: 1,
	})
	if err != nil || len(rep.SamplesFailed) != 0 {
		t.Fatalf("Verify = (%+v, %v), want 0 failures", rep, err)
	}
	if !pins.TryMarkDeleting(rec2.SegID) {
		t.Fatalf("ReaderPins leaked on %s after 0-byte Verify sample", rec2.SegID)
	}
}

func TestStartupSingleWriterCheckReportsACorruptNewestCatalogBackup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"v1"}`))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate post-commit remote truncation of latest meta-{localSeq}.
	latest := MetaSnapshotFilename(1, false)
	if err := rem.Put(ctx, "/meta/"+latest, 10, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("truncated!"))), nil
	}); err != nil {
		t.Fatal(err)
	}

	err = StartupRecoverLocalAndFence(ctx, st, rem, cm, sb, nil)
	if !errors.Is(err, ErrSplitBrainFence) {
		t.Fatalf("StartupRecoverLocalAndFence err = %v, want ErrSplitBrainFence", err)
	}
	if !strings.Contains(err.Error(), "corrupt or truncated header") || !strings.Contains(err.Error(), latest) {
		t.Fatalf("StartupRecoverLocalAndFence err = %q, want a corrupt or truncated header diagnostic naming %s", err.Error(), latest)
	}
	if strings.Contains(err.Error(), "this writer's ID") {
		t.Fatalf("StartupRecoverLocalAndFence err = %q, must not misreport a corrupt header as another writer's catalog backup", err.Error())
	}

	// Removing the damaged file is a complete recovery: the catalog is intact,
	// the check passes again, and the next publish continues the sequence.
	if err := rem.Delete(ctx, "/meta/"+latest); err != nil {
		t.Fatal(err)
	}
	if err := StartupRecoverLocalAndFence(ctx, st, rem, cm, sb, nil); err != nil {
		t.Fatalf("StartupRecoverLocalAndFence after removing the damaged catalog backup = %v, want nil", err)
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatalf("publish after removing the damaged catalog backup failed: %v", err)
	}
	if seq, err := st.MetaSeq(ctx); err != nil || seq != 2 {
		t.Fatalf("catalog backup sequence after recovery = (%d, %v), want 2", seq, err)
	}
}

type mutateAfterMetaPutRemote struct {
	*fullMemRemote
	overridePayload []byte
}

func (r *mutateAfterMetaPutRemote) Put(ctx context.Context, path string, size int64, openBody func() (io.ReadCloser, error)) error {
	if err := r.fullMemRemote.Put(ctx, path, size, openBody); err != nil {
		return err
	}
	if strings.HasPrefix(path, "/meta/") && r.overridePayload != nil {
		return r.fullMemRemote.Put(ctx, path, int64(len(r.overridePayload)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(r.overridePayload)), nil
		})
	}
	return nil
}

func TestPublishMetaReadBackDetectsWriterMismatchAndTruncation(t *testing.T) {
	ctx := context.Background()

	t.Run("writer mismatch triggers fatal fence", func(t *testing.T) {
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rogueHdr, err := (format.RMETHeader{
			Encrypted: false,
			MetaSeq:   1,
			WriterID:  format.NewULID(),
		}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		rem := &mutateAfterMetaPutRemote{
			fullMemRemote:   newFullMemRemote(),
			overridePayload: rogueHdr[:],
		}
		sb := NewStagingBudget(64<<20, 0)
		cm, _ := NewCacheManager(st, 64<<20, sb)
		var fencedErr error
		fl, _ := NewFlusher(FlusherConfig{
			Store:        st,
			DataRemote:   rem,
			Cache:        cm,
			Staging:      sb,
			OnFatalFence: func(e error) { fencedErr = e },
		})

		stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"v1"}`))
		err = fl.FlushAndPublish(ctx)
		if !errors.Is(err, ErrSplitBrainFence) || !strings.Contains(err.Error(), "read back as writer") {
			t.Fatalf("FlushAndPublish err = %v, want ErrSplitBrainFence read-back mismatch", err)
		}
		if !errors.Is(fencedErr, ErrSplitBrainFence) {
			t.Fatalf("OnFatalFence err = %v, want ErrSplitBrainFence", fencedErr)
		}
		if seq, _ := st.MetaSeq(ctx); seq != 0 {
			t.Fatalf("local meta_seq = %d, want 0 (uncommitted)", seq)
		}
	})

	t.Run("truncated read-back blocks commit and preserves inflight_meta_seq", func(t *testing.T) {
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rem := &mutateAfterMetaPutRemote{
			fullMemRemote:   newFullMemRemote(),
			overridePayload: []byte("short"),
		}
		sb := NewStagingBudget(64<<20, 0)
		cm, _ := NewCacheManager(st, 64<<20, sb)
		fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

		stageTestObject(t, st, sb, format.TypeConfig, []byte(`{"id":"v1"}`))
		err = fl.FlushAndPublish(ctx)
		if err == nil || !strings.Contains(err.Error(), "corrupt or truncated") {
			t.Fatalf("FlushAndPublish err = %v, want truncated or corrupt read-back error", err)
		}
		if seq, _ := st.MetaSeq(ctx); seq != 0 {
			t.Fatalf("local meta_seq = %d, want 0", seq)
		}
		if inflight, _ := st.InflightMetaSeq(ctx); inflight != 1 {
			t.Fatalf("inflight_meta_seq = %d, want 1", inflight)
		}
	})
}

func TestCompactOnceReportTracksSkippedSafetyGates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	// Flush seg1 with expired tombstone (retained=0) and seg2 with in-grace tombstone (retained=100%, active=0).
	delName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("D"), 2000))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, delName, time.Now().Add(-200*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	graceName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("G"), 2000))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeData, graceName, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	// Plant a fresh crash-orphan segment (< 24h old).
	freshOrphan := format.NewULID() + ".seg"
	if err := rem.Put(ctx, "/segments/"+freshOrphan, 4, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("orpn"))), nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1) With 24h MinSegmentAge: seg1 is skipped by min_segment_age, seg2 by tombstone_grace, and orphan by orphan_min_age.
	compStrict, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    24 * time.Hour,
		DrainDelay:       1 * time.Hour,
		OrphanMinAge:     24 * time.Hour,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := compStrict.CompactOnceReport(ctx)
	if err != nil {
		t.Fatalf("CompactOnceReport (strict) failed: %v", err)
	}
	if rep.CandidatesFound != 0 || rep.SkippedMinSegmentAge != 1 || rep.SkippedTombstoneGrace != 1 || rep.SkippedOrphanMinAge != 1 {
		t.Fatalf("strict report = %+v, want CandidatesFound=0 SkippedMinSegmentAge=1 SkippedTombstoneGrace=1 SkippedOrphanMinAge=1", rep)
	}

	// 2) With short MinSegmentAge but long DrainDelay, segment repacks and enters DRAINING (held by drain_delay).
	time.Sleep(1100 * time.Millisecond)
	compRepack, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   100 * time.Second,
		CompactThreshold: 0.50,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       1 * time.Hour,
		OrphanMinAge:     24 * time.Hour,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err = compRepack.CompactOnceReport(ctx)
	if err != nil {
		t.Fatalf("CompactOnceReport (repack) failed: %v", err)
	}
	if rep.CandidatesFound != 1 || rep.SegmentsRepacked != 1 || rep.DrainingDeleted != 0 || rep.SkippedDrainDelay != 1 {
		t.Fatalf("repack report = %+v, want CandidatesFound=1 SegmentsRepacked=1 DrainingDeleted=0 SkippedDrainDelay=1", rep)
	}
}

func TestRawRecoveryAndFallbackWarnOnDeletedSnapshots(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	// Flush two snapshots into segment 1, then delete the second snapshot and publish meta-2.
	stageTestObject(t, st, sb, format.TypeSnapshots, []byte("snap-1"))
	delSnap := stageTestObject(t, st, sb, format.TypeSnapshots, []byte("snap-2"))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteObject(ctx, "", format.TypeSnapshots, delSnap, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatal(err)
	}

	// 1) Export --from-segments warns loudly about tombstone resurrection.
	var expLogs bytes.Buffer
	if _, err := Export(ctx, ExportConfig{
		DestDir:      filepath.Join(t.TempDir(), "out"),
		DataRemote:   rem,
		FromSegments: true,
		Logger:       slog.New(slog.NewTextHandler(&expLogs, nil)),
	}); err != nil {
		t.Fatalf("Export(FromSegments) failed: %v", err)
	}
	if !strings.Contains(expLogs.String(), "tombstones unavailable") || !strings.Contains(expLogs.String(), "deleted objects reappear") {
		t.Fatalf("Export(FromSegments) logs = %q, want deletion resurrection warning", expLogs.String())
	}

	// 2) RebuildFromSegments warns loudly about tombstone resurrection.
	var rebuildLogs bytes.Buffer
	if _, err := RebuildFromSegments(ctx, BootstrapConfig{
		DataDir:    t.TempDir(),
		DataRemote: rem,
		Logger:     slog.New(slog.NewTextHandler(&rebuildLogs, nil)),
	}); err != nil {
		t.Fatalf("RebuildFromSegments failed: %v", err)
	}
	if !strings.Contains(rebuildLogs.String(), "tombstones unavailable") || !strings.Contains(rebuildLogs.String(), "deleted objects reappear") {
		t.Fatalf("RebuildFromSegments logs = %q, want deletion resurrection warning", rebuildLogs.String())
	}

	// 3) Bootstrap falling back from a corrupt latest meta snapshot warns loudly.
	// Note: RebuildFromSegments published meta-3; corrupt it so Bootstrap falls back to meta-2.
	corruptLatest := MetaSnapshotFilename(3, false)
	if err := rem.Put(ctx, "/meta/"+corruptLatest, 4, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("bad!"))), nil
	}); err != nil {
		t.Fatal(err)
	}
	var bootLogs bytes.Buffer
	if _, err := Bootstrap(ctx, BootstrapConfig{
		DataDir:    t.TempDir(),
		DataRemote: rem,
		Logger:     slog.New(slog.NewTextHandler(&bootLogs, nil)),
	}); err != nil {
		t.Fatalf("Bootstrap fallback failed: %v", err)
	}
	if !strings.Contains(bootLogs.String(), "older catalog backup used") {
		t.Fatalf("Bootstrap fallback logs = %q, want fallback warning", bootLogs.String())
	}
}

type failingRangeBodyRemote struct {
	*fullMemRemote
	body func() io.ReadCloser
}

func (r *failingRangeBodyRemote) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return r.body(), nil
}

type errAfterNReader struct {
	data []byte
	err  error
}

func (e *errAfterNReader) Read(p []byte) (int, error) {
	if len(e.data) > 0 {
		n := copy(p, e.data)
		e.data = e.data[n:]
		return n, nil
	}
	return 0, e.err
}

func TestHydrateMidStreamDropDegradesWhileDigestMismatchFails(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	payload := []byte(`{"id":"pinned-config-payload"}`)
	stageTestObject(t, st, sb, format.TypeConfig, payload)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	metaPath := st.MetaPath("", format.TypeConfig, sha256.Sum256(payload))
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1) Mid-stream network drop degrades cleanly instead of aborting startup.
	dropRem := &failingRangeBodyRemote{
		fullMemRemote: rem,
		body: func() io.ReadCloser {
			return io.NopCloser(&errAfterNReader{data: payload[:4], err: errors.New("connection reset by peer")})
		},
	}
	unhydrated, remErr, err := HydrateMissingPinnedMetaBestEffort(ctx, st, dropRem, logger)
	if err != nil || unhydrated != 1 || !errors.Is(remErr, errRemoteRead) {
		t.Fatalf("mid-stream drop = (%d, %v, %v), want (1, errRemoteRead, nil)", unhydrated, remErr, err)
	}

	// 2) Truncated mid-stream EOF degrades cleanly.
	eofRem := &failingRangeBodyRemote{
		fullMemRemote: rem,
		body: func() io.ReadCloser {
			return io.NopCloser(bytes.NewReader(payload[:4]))
		},
	}
	unhydrated, remErr, err = HydrateMissingPinnedMetaBestEffort(ctx, st, eofRem, logger)
	if err != nil || unhydrated != 1 || !errors.Is(remErr, errRemoteRead) {
		t.Fatalf("mid-stream EOF = (%d, %v, %v), want (1, errRemoteRead, nil)", unhydrated, remErr, err)
	}

	// 3) Full-length corrupt payload (SHA-256 mismatch) remains fatal.
	corrupt := append([]byte(nil), payload...)
	corrupt[0] ^= 0xff
	corruptRem := &failingRangeBodyRemote{
		fullMemRemote: rem,
		body: func() io.ReadCloser {
			return io.NopCloser(bytes.NewReader(corrupt))
		},
	}
	_, _, err = HydrateMissingPinnedMetaBestEffort(ctx, st, corruptRem, logger)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("digest mismatch err = %v, want fatal SHA-256 mismatch", err)
	}
}

func TestCompactorRangeModeSkipsDeadBytesAndFullStreamFallback(t *testing.T) {
	runMode := func(t *testing.T, mode CompactReadMode) (rangeCalls, streamCalls, rangeBytes, segBytes int64) {
		t.Helper()
		ctx := context.Background()
		dir := t.TempDir()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rem := newCountingRangeRemote()
		metaRem := newFullMemRemote()
		sb := NewStagingBudget(64<<20, 0)
		cm, _ := NewCacheManager(st, 64<<20, sb)
		pins := NewReaderPins()
		fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, MetaRemote: metaRem, Cache: cm, Staging: sb})

		comp, err := NewCompactor(CompactorConfig{
			Store:            st,
			DataRemote:       rem,
			Flusher:          fl,
			Pins:             pins,
			Staging:          sb,
			SegmentMaxSize:   1 << 20,
			TombstoneGrace:   10 * time.Second,
			CompactThreshold: 0.35,
			MinSegmentAge:    time.Millisecond,
			DrainDelay:       time.Millisecond,
			MinFreeDisk:      1024,
			ReadMode:         mode,
			RangeMaxGap:      4096,
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := st.EnsureRepo(ctx, "team/app", time.Now().Unix()); err != nil {
			t.Fatal(err)
		}

		keepA := bytes.Repeat([]byte("A"), 2048)
		dead1 := bytes.Repeat([]byte("X"), 64*1024)
		keepB := bytes.Repeat([]byte("B"), 2048)
		dead2 := bytes.Repeat([]byte("Y"), 64*1024)
		zeroData := []byte{}

		stageInRepo := func(repo string, payload []byte) string {
			t.Helper()
			sum := sha256.Sum256(payload)
			name := format.ObjectNameFromDigest(format.TypeData, sum)
			sn := formatStagingFilename(repo, format.TypeData, name)
			if err := os.WriteFile(st.StagingPath(sn), payload, 0o600); err != nil {
				t.Fatal(err)
			}
			sb.Reserve(ctx, int64(len(payload)), nil)
			if _, err := st.UpsertStagedObject(ctx, repo, format.TypeData, name, int64(len(payload)), sum, sn, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			return name
		}

		keepAName := stageInRepo("", keepA)
		dead1Name := stageInRepo("", dead1)
		keepBName := stageInRepo("team/app", keepB)
		dead2Name := stageInRepo("", dead2)
		zeroName := stageInRepo("", zeroData)

		if err := fl.FlushAndPublish(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1100 * time.Millisecond)

		segsBefore, err := st.ActiveSegments(ctx)
		if err != nil || len(segsBefore) != 1 {
			t.Fatalf("ActiveSegments before = %+v err=%v", segsBefore, err)
		}
		oldSegID := segsBefore[0].SegID
		segBytes = segsBefore[0].TotalBytes

		expiredAt := time.Now().Add(-60 * time.Second).Unix()
		if _, err := st.DeleteObject(ctx, "", format.TypeData, dead1Name, expiredAt); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DeleteObject(ctx, "", format.TypeData, dead2Name, expiredAt); err != nil {
			t.Fatal(err)
		}

		rem.getRangeCalls.Store(0)
		rem.getStreamCalls.Store(0)
		rem.rangeBytes.Store(0)

		if err := comp.CompactOnce(ctx); err != nil {
			t.Fatalf("CompactOnce(%s) failed: %v", mode, err)
		}

		rangeCalls = rem.getRangeCalls.Load()
		streamCalls = rem.getStreamCalls.Load()
		rangeBytes = rem.rangeBytes.Load()

		// Verify all retained objects moved to a new segment with valid RSEG headers and payloads.
		for _, tc := range []struct {
			repo string
			name string
			want []byte
		}{
			{"", keepAName, keepA},
			{"team/app", keepBName, keepB},
			{"", zeroName, zeroData},
		} {
			rec, ok, lerr := st.LookupActiveObject(ctx, tc.repo, format.TypeData, tc.name)
			if lerr != nil || !ok || rec.SegID == oldSegID {
				t.Fatalf("mode %s: object %s/%s not moved: rec=%+v ok=%v err=%v", mode, tc.repo, tc.name, rec, ok, lerr)
			}
			if len(tc.want) == 0 {
				if rec.Size != 0 || rec.SHA256 != emptyPayloadSHA256 {
					t.Fatalf("mode %s: zero-byte object mismatch: %+v", mode, rec)
				}
				continue
			}
			rc, gerr := rem.GetRange(ctx, "/segments/"+rec.SegID+".seg", rec.PayloadOffset, rec.PayloadOffset+rec.Size-1)
			if gerr != nil {
				t.Fatalf("mode %s: GetRange relocated %s: %v", mode, tc.name, gerr)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("mode %s: relocated payload mismatch for %s", mode, tc.name)
			}
		}

		return rangeCalls, streamCalls, rangeBytes, segBytes
	}

	t.Run("range mode skips dead bytes", func(t *testing.T) {
		rangeCalls, streamCalls, rangeBytes, segBytes := runMode(t, CompactReadRange)
		if streamCalls != 0 {
			t.Fatalf("range mode made %d GetStream calls, want 0", streamCalls)
		}
		if rangeCalls == 0 {
			t.Fatal("range mode made 0 GetRange calls, want >= 1")
		}
		if rangeBytes >= segBytes/4 {
			t.Fatalf("range mode downloaded %d bytes out of %d-byte segment; expected large savings", rangeBytes, segBytes)
		}
	})

	t.Run("stream mode uses full segment GetStream", func(t *testing.T) {
		rangeCalls, streamCalls, _, _ := runMode(t, CompactReadFullStream)
		if streamCalls != 1 {
			t.Fatalf("stream mode made %d GetStream calls, want 1", streamCalls)
		}
		if rangeCalls != 0 {
			t.Fatalf("stream mode made %d GetRange calls, want 0", rangeCalls)
		}
	})
}

func TestCompactorRangeModeAbortsOnCorruptRetainedPayload(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		SegmentMaxSize:   1 << 20,
		TombstoneGrace:   10 * time.Second,
		CompactThreshold: 0.35,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		MinFreeDisk:      1024,
		ReadMode:         CompactReadRange,
	})
	if err != nil {
		t.Fatal(err)
	}

	keepName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("K"), 1024))
	deadName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("D"), 16*1024))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)

	if _, err := st.DeleteObject(ctx, "", format.TypeData, deadName, time.Now().Add(-60*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, keepName)
	if err != nil || !ok {
		t.Fatalf("LookupActiveObject keepName: ok=%v err=%v", ok, err)
	}

	// Corrupt 1 byte inside the retained payload in the remote segment.
	rc, _, err := rem.GetStream(ctx, "/segments/"+rec.SegID+".seg")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()
	raw[rec.PayloadOffset] ^= 0xff
	if err := rem.Put(ctx, "/segments/"+rec.SegID+".seg", int64(len(raw)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := comp.CompactOnce(ctx); !errors.Is(err, ErrPayloadChecksumMismatch) {
		t.Fatalf("CompactOnce on corrupt retained payload = %v, want ErrPayloadChecksumMismatch", err)
	}

	// Source segment must remain ACTIVE and tmp/ must have no leftover compact-*.seg files.
	activeSegs, err := st.ActiveSegments(ctx)
	if err != nil || len(activeSegs) != 1 || activeSegs[0].SegID != rec.SegID {
		t.Fatalf("expected original segment still ACTIVE, got %+v err=%v", activeSegs, err)
	}
	tmpEntries, _ := os.ReadDir(st.TmpDir())
	for _, ent := range tmpEntries {
		if strings.HasPrefix(ent.Name(), "compact-") {
			t.Fatalf("leftover temp compaction file %s after abort", ent.Name())
		}
	}
}

func TestHydrateMissingPinnedMetaCoalescesSameSegmentRanges(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newCountingRangeRemote()
	metaRem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, MetaRemote: metaRem, Cache: cm, Staging: sb})

	idx1 := []byte("index-payload-one")
	idx2 := []byte("index-payload-two")
	snap1 := []byte("snapshot-payload-one")
	snap2 := []byte("snapshot-payload-two")
	stageTestObject(t, st, sb, format.TypeIndex, idx1)
	stageTestObject(t, st, sb, format.TypeIndex, idx2)
	stageTestObject(t, st, sb, format.TypeSnapshots, snap1)
	stageTestObject(t, st, sb, format.TypeSnapshots, snap2)

	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	clearDirFiles(filepath.Join(st.DataDir(), "meta"))
	rem.getRangeCalls.Store(0)

	unhydrated, remErr, err := HydrateMissingPinnedMetaBestEffort(ctx, st, rem, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || remErr != nil || unhydrated != 0 {
		t.Fatalf("HydrateMissingPinnedMetaBestEffort = (%d, %v, %v), want (0, nil, nil)", unhydrated, remErr, err)
	}
	if gotCalls := rem.getRangeCalls.Load(); gotCalls != 1 {
		t.Fatalf("expected 4 adjacent pinned metadata objects in 1 segment to coalesce into 1 GetRange call, got %d", gotCalls)
	}
	for _, tc := range []struct {
		typ  format.ObjectType
		want []byte
	}{
		{format.TypeIndex, idx1},
		{format.TypeIndex, idx2},
		{format.TypeSnapshots, snap1},
		{format.TypeSnapshots, snap2},
	} {
		got, rerr := os.ReadFile(st.MetaPath("", tc.typ, sha256.Sum256(tc.want)))
		if rerr != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("hydrated %s mismatch: got=%q err=%v", tc.typ, got, rerr)
		}
	}
}

func TestDeleteRepoHandler404AndCompactorReclaim(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	h, err := NewHandler(HandlerConfig{
		Store:       st,
		DataRemote:  rem,
		Cache:       cm,
		Staging:     sb,
		Pins:        pins,
		Flusher:     fl,
		MinFreeDisk: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create two repos via REST API and upload objects into separate segments.
	for _, repo := range []string{"alpha", "beta"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/"+repo+"?create=true", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /%s?create=true = %d, want 200", repo, rec.Code)
		}
	}

	// HTTP DELETE /<repo> remains 501 Not Implemented.
	delHTTP := httptest.NewRecorder()
	h.ServeHTTP(delHTTP, httptest.NewRequest(http.MethodDelete, "/alpha", nil))
	if delHTTP.Code != http.StatusNotImplemented {
		t.Fatalf("DELETE /alpha status = %d, want 501", delHTTP.Code)
	}

	// Flush alpha's objects into segment 1 and beta's objects into segment 2.
	stageTestObjectForRepo(t, st, sb, "alpha", format.TypeConfig, []byte(`{"id":"alpha"}`))
	stageTestObjectForRepo(t, st, sb, "alpha", format.TypeData, bytes.Repeat([]byte("A"), 2048))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	stageTestObjectForRepo(t, st, sb, "beta", format.TypeConfig, []byte(`{"id":"beta"}`))
	betaData := bytes.Repeat([]byte("B"), 2048)
	betaDataName := stageTestObjectForRepo(t, st, sb, "beta", format.TypeData, betaData)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Delete alpha with an expired tombstone timestamp so Compactor can reclaim it immediately.
	oldTS := time.Now().Add(-400 * time.Hour).Unix()
	delRes, err := st.DeleteRepo(ctx, "alpha", oldTS)
	if err != nil || delRes.Tombstoned != 2 {
		t.Fatalf("DeleteRepo(alpha) = (%+v, %v), want Tombstoned=2", delRes, err)
	}
	if _, err := st.RemoveRepoLocks("alpha"); err != nil {
		t.Fatal(err)
	}

	// Deleted repo returns 404 on config, list, and lock endpoints; beta remains 200.
	lockHex := hex.EncodeToString(make([]byte, 32))
	for _, target := range []string{"/alpha/config", "/alpha/snapshots/", "/alpha/locks/" + lockHex} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s after DeleteRepo = %d, want 404", target, rec.Code)
		}
	}
	betaRec := httptest.NewRecorder()
	h.ServeHTTP(betaRec, httptest.NewRequest(http.MethodGet, "/beta/data/"+betaDataName, nil))
	if betaRec.Code != http.StatusOK || !bytes.Equal(betaRec.Body.Bytes(), betaData) {
		t.Fatalf("GET /beta/data/%s = %d, want 200 with intact payload", betaDataName, betaRec.Code)
	}

	// Compactor purges alpha's expired tombstones and deletes alpha's segment after drain delay.
	comp, err := NewCompactor(CompactorConfig{
		Store:            st,
		DataRemote:       rem,
		Flusher:          fl,
		Pins:             pins,
		Staging:          sb,
		TombstoneGrace:   time.Hour,
		CompactThreshold: 0.5,
		MinSegmentAge:    time.Millisecond,
		DrainDelay:       time.Millisecond,
		MinFreeDisk:      1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Ensure at least 1 integer Unix second elapses so s.created_at <= minSegCreatedAt.
	time.Sleep(1100 * time.Millisecond)
	rep, err := comp.CompactOnceReport(ctx)
	if err != nil {
		t.Fatalf("CompactOnceReport failed: %v", err)
	}
	if rep.TombstonesPurged != 2 || rep.SegmentsRepacked != 1 {
		t.Fatalf("CompactOnceReport = %+v, want TombstonesPurged=2 SegmentsRepacked=1", rep)
	}
	drainingDeleted := rep.DrainingDeleted
	if drainingDeleted == 0 {
		// If drain_until crossed an integer Unix second boundary during CompactOnceReport, wait one second and sweep again.
		time.Sleep(1100 * time.Millisecond)
		rep2, err := comp.CompactOnceReport(ctx)
		if err != nil {
			t.Fatalf("second CompactOnceReport failed: %v", err)
		}
		drainingDeleted += rep2.DrainingDeleted
	}
	if drainingDeleted != 1 {
		t.Fatalf("total DrainingDeleted = %d, want 1", drainingDeleted)
	}
	activeSegs, err := st.ActiveSegments(ctx)
	if err != nil || len(activeSegs) != 1 {
		t.Fatalf("ActiveSegments after reclaim = (%d, %v), want 1 (beta only)", len(activeSegs), err)
	}
	remoteSegs, err := rem.List(ctx, "/segments")
	if err != nil || len(remoteSegs) != 1 {
		t.Fatalf("remote /segments after reclaim = (%d, %v), want 1", len(remoteSegs), err)
	}
}

func TestVerifyReportsAProblemWhenThePublishedCatalogBackupIsGone(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("V"), 128))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	clean, err := Verify(ctx, VerifyConfig{Store: st, DataRemote: rem, MetaRemote: rem})
	if err != nil || clean.HasProblems() {
		t.Fatalf("Verify with the catalog backup present = (%+v, %v), want no problems", clean, err)
	}

	catalogBackups, err := rem.List(ctx, "/meta")
	if err != nil || len(catalogBackups) == 0 {
		t.Fatalf("list catalog backups = (%v, %v), want at least one", catalogBackups, err)
	}
	for _, catalogBackup := range catalogBackups {
		if err := rem.Delete(ctx, "/meta/"+catalogBackup.Name); err != nil {
			t.Fatal(err)
		}
	}

	report, err := Verify(ctx, VerifyConfig{Store: st, DataRemote: rem, MetaRemote: rem})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if report.MetaError == "" || !report.HasProblems() {
		t.Fatalf("Verify after every catalog backup was removed = %+v, want a catalog backup error", report)
	}
}
