package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

func TestExportModesAndIntegrity(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	st, err := store.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)
	var metaKey [32]byte
	_, _ = rand.Read(metaKey[:])

	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
		MetaKey:    metaKey[:],
	})
	if err != nil {
		t.Fatal(err)
	}

	cfgBytes := []byte(`{"id":"repo-export-test","version":2}`)
	keyBytes := []byte(`{"kdf":"scrypt"}`)
	data1Bytes := bytes.Repeat([]byte("PACK-ONE-"), 64)
	data2Bytes := bytes.Repeat([]byte("PACK-TWO-"), 64)
	idxBytes := []byte(`{"packs":[]}`)
	snapBytes := []byte(`{"time":"2026-01-01T00:00:00Z"}`)
	deletedDataBytes := bytes.Repeat([]byte("TOMBSTONED-"), 32)

	stageTestObject(t, st, sb, format.TypeConfig, cfgBytes)
	keyName := stageTestObject(t, st, sb, format.TypeKeys, keyBytes)
	data1Name := stageTestObject(t, st, sb, format.TypeData, data1Bytes)
	delName := stageTestObject(t, st, sb, format.TypeData, deletedDataBytes)
	idxName := stageTestObject(t, st, sb, format.TypeIndex, idxBytes)
	snapName := stageTestObject(t, st, sb, format.TypeSnapshots, snapBytes)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Tombstone one object and publish meta so default export excludes it.
	if _, err := st.DeleteObject(ctx, "", format.TypeData, delName, 1000); err != nil {
		t.Fatal(err)
	}
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatal(err)
	}

	// Flush a tail segment AFTER the latest meta-{seq} snapshot to verify tail replay during export.
	data2Name := stageTestObject(t, st, sb, format.TypeData, data2Bytes)
	fl.opMu.Lock()
	_, err = fl.flushBatchesLocked(ctx, true, false)
	fl.opMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// Stage one additional local-only pack (not flushed) to test local-accelerated export.
	localOnlyBytes := []byte("STAGED-LOCAL-ONLY-PACK")
	localOnlyName := stageTestObject(t, st, sb, format.TypeData, localOnlyBytes)

	// Mode 1: Default export from remote meta-{seq} + tail segment replay (no local data-dir).
	destMeta := filepath.Join(t.TempDir(), "export-meta")
	rep1, err := Export(ctx, ExportConfig{
		DestDir:    destMeta,
		DataRemote: rem,
		MetaKey:    metaKey[:],
	})
	if err != nil {
		t.Fatalf("default export failed: %v", err)
	}
	if rep1.ObjectsExported != 6 || rep1.RemoteSegments != 2 {
		t.Fatalf("default export report = %+v, want ObjectsExported=6 RemoteSegments=2", rep1)
	}
	assertFileBytes(t, filepath.Join(destMeta, "config"), cfgBytes)
	assertFileBytes(t, filepath.Join(destMeta, "keys", keyName), keyBytes)
	assertFileBytes(t, filepath.Join(destMeta, "data", data1Name[:2], data1Name), data1Bytes)
	assertFileBytes(t, filepath.Join(destMeta, "data", data2Name[:2], data2Name), data2Bytes)
	assertFileBytes(t, filepath.Join(destMeta, "index", idxName), idxBytes)
	assertFileBytes(t, filepath.Join(destMeta, "snapshots", snapName), snapBytes)
	if _, err := os.Stat(filepath.Join(destMeta, "data", delName[:2], delName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tombstoned pack %s must not appear in meta-based export", delName)
	}
	if info, err := os.Stat(filepath.Join(destMeta, "locks")); err != nil || !info.IsDir() {
		t.Fatalf("expected locks/ dir in exported repo: err=%v", err)
	}

	// Refuses non-empty destination directory.
	if _, err := Export(ctx, ExportConfig{DestDir: destMeta, DataRemote: rem, MetaKey: metaKey[:]}); err == nil {
		t.Fatal("expected export into non-empty directory to fail")
	}

	// Mode 2: Local-accelerated export uses meta/, staging/, cache/ and downloads missing packs from remote.
	_ = os.Remove(st.CachePath(data1Name)) // evict one pack so export fetches it from remote
	_ = st.Close()                         // release writer before local export locks dataDir
	destLocal := filepath.Join(t.TempDir(), "export-local")
	rep2, err := Export(ctx, ExportConfig{
		DestDir:    destLocal,
		DataDir:    srcDir,
		DataRemote: rem,
	})
	if err != nil {
		t.Fatalf("local-accelerated export failed: %v", err)
	}
	if rep2.ObjectsExported != 7 || rep2.LocalHits != 6 || rep2.RemoteSegments != 1 {
		t.Fatalf("local export report = %+v, want ObjectsExported=7 LocalHits=6 RemoteSegments=1", rep2)
	}
	assertFileBytes(t, filepath.Join(destLocal, "data", data1Name[:2], data1Name), data1Bytes)
	assertFileBytes(t, filepath.Join(destLocal, "data", localOnlyName[:2], localOnlyName), localOnlyBytes)

	// Mode 3: Raw --from-segments export succeeds even with ALL remote /meta/* deleted.
	metas, _ := rem.List(ctx, "/meta")
	for _, m := range metas {
		_ = rem.Delete(ctx, "/meta/"+m.Name)
	}
	// Append trailing garbage to last segment to verify warning tolerance without losing prior valid records.
	segs, _ := rem.List(ctx, "/segments")
	lastSeg := segs[len(segs)-1].Name
	rc, _, _ := rem.GetStream(ctx, "/segments/"+lastSeg)
	rawSeg, _ := io.ReadAll(rc)
	_ = rc.Close()
	corruptSeg := append(rawSeg, []byte("RSEG-truncated")...)
	_ = rem.Put(ctx, "/segments/"+lastSeg, int64(len(corruptSeg)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(corruptSeg)), nil
	})

	destRaw := filepath.Join(t.TempDir(), "export-raw")
	rep3, err := Export(ctx, ExportConfig{
		DestDir:      destRaw,
		DataRemote:   rem,
		FromSegments: true,
	})
	if err != nil {
		t.Fatalf("from-segments export failed: %v", err)
	}
	// Raw segment scan recovers all 7 remote objects (including tombstoned pack) + 1 warning for truncated tail.
	if rep3.ObjectsExported != 7 || rep3.Warnings != 1 {
		t.Fatalf("raw export report = %+v, want ObjectsExported=7 Warnings=1", rep3)
	}
	assertFileBytes(t, filepath.Join(destRaw, "config"), cfgBytes)
	assertFileBytes(t, filepath.Join(destRaw, "data", data2Name[:2], data2Name), data2Bytes)
	assertFileBytes(t, filepath.Join(destRaw, "data", delName[:2], delName), deletedDataBytes)

	// Verify content-addressed digest matches filename for exported data pack.
	gotData, _ := os.ReadFile(filepath.Join(destRaw, "data", data1Name[:2], data1Name))
	sum := sha256.Sum256(gotData)
	if hex.EncodeToString(sum[:]) != data1Name {
		t.Fatalf("exported pack digest mismatch")
	}

	// Pre-flight failures must not pollute destDir or initialize a missing dataDir.
	missingDataDir := filepath.Join(t.TempDir(), "does-not-exist")
	destRetry := filepath.Join(t.TempDir(), "retry-dest")
	if _, err := Export(ctx, ExportConfig{DestDir: destRetry, DataDir: missingDataDir, DataRemote: rem}); err == nil {
		t.Fatal("expected export with nonexistent --data-dir to fail")
	}
	if _, err := os.Stat(missingDataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nonexistent --data-dir was created on failed export: err=%v", err)
	}
	if _, err := os.Stat(destRetry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destDir was polluted after pre-flight failure: err=%v", err)
	}

	// Oversized local cache file is rejected and falls back cleanly to remote segment.
	oversized := append(append([]byte(nil), data1Bytes...), []byte("trailing-junk")...)
	if err := os.WriteFile(st.CachePath(data1Name), oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	repFallback, err := Export(ctx, ExportConfig{DestDir: destRetry, DataDir: srcDir, DataRemote: rem})
	if err != nil {
		t.Fatalf("export retry after pre-flight failure failed: %v", err)
	}
	if repFallback.LocalHits != 6 || repFallback.RemoteSegments != 1 {
		t.Fatalf("expected oversized local cache file to fall back to remote, report = %+v", repFallback)
	}
	assertFileBytes(t, filepath.Join(destRetry, "data", data1Name[:2], data1Name), data1Bytes)
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content mismatch at %s: got %d bytes, want %d bytes", path, len(got), len(want))
	}
}

func TestExportResumeIdempotencyHealingAndGuards(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	st, err := store.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	rem := newCountingRangeRemote()
	metaRem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, MetaRemote: metaRem, Cache: cm, Staging: sb})

	cfgBytes := []byte(`{"id":"resume-repo-1"}`)
	pack1Bytes := bytes.Repeat([]byte("A"), 2048)
	pack2Bytes := bytes.Repeat([]byte("B"), 2048)
	pack3Bytes := bytes.Repeat([]byte("C"), 2048)

	stageTestObject(t, st, sb, format.TypeConfig, cfgBytes)
	pack1Name := stageTestObject(t, st, sb, format.TypeData, pack1Bytes)
	pack2Name := stageTestObject(t, st, sb, format.TypeData, pack2Bytes)
	pack3Name := stageTestObject(t, st, sb, format.TypeData, pack3Bytes)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// 1. Fresh export with Resume=true into nonexistent dest succeeds.
	destDir := filepath.Join(t.TempDir(), "resume-dest")
	rem.getRangeCalls.Store(0)
	rem.getStreamCalls.Store(0)
	rep1, err := Export(ctx, ExportConfig{
		DestDir:    destDir,
		DataRemote: rem,
		MetaRemote: metaRem,
		Resume:     true,
	})
	if err != nil {
		t.Fatalf("initial resume export failed: %v", err)
	}
	if rep1.ObjectsExported != 4 || rep1.SkippedExisting != 0 || rep1.RemoteSegments != 1 {
		t.Fatalf("unexpected initial report: %+v", rep1)
	}
	if rem.getRangeCalls.Load() != 1 || rem.getStreamCalls.Load() != 0 {
		t.Fatalf("expected 1 coalesced GetRange and 0 GetStream on fresh indexed export, got range=%d stream=%d", rem.getRangeCalls.Load(), rem.getStreamCalls.Load())
	}

	// 2. Immediate repeat with Resume=true is a zero-transfer idempotent no-op.
	rem.getRangeCalls.Store(0)
	rep2, err := Export(ctx, ExportConfig{
		DestDir:    destDir,
		DataRemote: rem,
		MetaRemote: metaRem,
		Resume:     true,
	})
	if err != nil {
		t.Fatalf("repeat resume export failed: %v", err)
	}
	if rep2.ObjectsExported != 0 || rep2.BytesExported != 0 || rep2.SkippedExisting != 4 || rep2.RemoteSegments != 0 || rem.getRangeCalls.Load() != 0 {
		t.Fatalf("expected idempotent no-op on repeat resume, report=%+v getRange=%d", rep2, rem.getRangeCalls.Load())
	}

	// 3. Remove pack1, corrupt pack2 in-place (same size, flipped byte), drop a leftover .tmp-* file -> resume heals both and sweeps .tmp-*.
	pack1Path := filepath.Join(destDir, "data", pack1Name[:2], pack1Name)
	pack2Path := filepath.Join(destDir, "data", pack2Name[:2], pack2Name)
	tmpLeftover := filepath.Join(destDir, "data", pack1Name[:2], ".tmp-leftover")
	if err := os.Remove(pack1Path); err != nil {
		t.Fatal(err)
	}
	corrupt2 := append([]byte(nil), pack2Bytes...)
	corrupt2[0] ^= 0xff
	if err := os.WriteFile(pack2Path, corrupt2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpLeftover, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	rem.getRangeCalls.Store(0)
	rep3, err := Export(ctx, ExportConfig{
		DestDir:    destDir,
		DataRemote: rem,
		MetaRemote: metaRem,
		Resume:     true,
	})
	if err != nil {
		t.Fatalf("healing resume export failed: %v", err)
	}
	if rep3.ObjectsExported != 2 || rep3.SkippedExisting != 2 || rep3.RemoteSegments != 1 {
		t.Fatalf("unexpected healing report: %+v", rep3)
	}
	assertFileBytes(t, pack1Path, pack1Bytes)
	assertFileBytes(t, pack2Path, pack2Bytes)
	assertFileBytes(t, filepath.Join(destDir, "data", pack3Name[:2], pack3Name), pack3Bytes)
	if _, err := os.Stat(tmpLeftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected leftover .tmp-* file swept on resume, stat err=%v", err)
	}

	// 4. Local-accelerated resume with DataRemote==nil succeeds when dest already has all objects.
	repLocal, err := Export(ctx, ExportConfig{
		DestDir: destDir,
		DataDir: srcDir,
		Resume:  true,
	})
	if err != nil {
		t.Fatalf("local resume export failed: %v", err)
	}
	if repLocal.ObjectsExported != 0 || repLocal.LocalHits != 0 || repLocal.SkippedExisting != 4 {
		t.Fatalf("unexpected local resume report: %+v", repLocal)
	}

	// 5. Mismatched config in destDir fails closed without overwriting config.
	otherCfg := []byte(`{"id":"different-repo"}`)
	if err := os.WriteFile(filepath.Join(destDir, "config"), otherCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(ctx, ExportConfig{
		DestDir:    destDir,
		DataRemote: rem,
		MetaRemote: metaRem,
		Resume:     true,
	}); err == nil {
		t.Fatal("expected resume into mismatched config repo to fail")
	}
	assertFileBytes(t, filepath.Join(destDir, "config"), otherCfg)

	// 6. Non-restic directory fails closed under --resume.
	nonResticDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonResticDir, "notes.txt"), []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(ctx, ExportConfig{
		DestDir:    nonResticDir,
		DataRemote: rem,
		MetaRemote: metaRem,
		Resume:     true,
	}); err == nil {
		t.Fatal("expected resume into non-restic directory to fail")
	}

	// 7. FromSegments + Resume is rejected.
	if _, err := Export(ctx, ExportConfig{
		DestDir:      t.TempDir(),
		DataRemote:   rem,
		FromSegments: true,
		Resume:       true,
	}); err == nil {
		t.Fatal("expected FromSegments + Resume to be rejected")
	}
}
