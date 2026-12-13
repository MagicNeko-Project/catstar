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
