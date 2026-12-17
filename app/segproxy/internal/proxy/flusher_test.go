package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

func (f *Flusher) uploadAndCommitBatch(ctx context.Context, batch []store.ObjectRecord) (bool, error) {
	segID, hadHighPri, err := f.uploadAndCommitBatchCore(ctx, batch)
	if err != nil {
		f.revertFailedBatch(segID, batch)
	}
	return hadHighPri, err
}

type fullMemRemote struct {
	*memRemote
	failNextPut atomic.Bool
}

func newFullMemRemote() *fullMemRemote {
	return &fullMemRemote{memRemote: newMemRemote()}
}

func (m *fullMemRemote) Put(ctx context.Context, p string, size int64, getBody func() (io.ReadCloser, error)) error {
	if m.failNextPut.Swap(false) {
		return errors.New("injected remote PUT error")
	}
	return m.memRemote.Put(ctx, p, size, getBody)
}

func (m *fullMemRemote) List(_ context.Context, dir string) ([]remote.RemoteEntry, error) {
	prefix := strings.TrimRight(path.Clean("/"+dir), "/") + "/"
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []remote.RemoteEntry
	for k, v := range m.files {
		if after, ok := strings.CutPrefix(k, prefix); ok {
			rest := after
			if rest != "" && !strings.Contains(rest, "/") {
				out = append(out, remote.RemoteEntry{
					Name:    rest,
					Size:    int64(len(v)),
					ModTime: time.Now(),
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func stageTestObject(t *testing.T, st *store.Store, sb *StagingBudget, objType format.ObjectType, data []byte) string {
	return stageTestObjectForRepo(t, st, sb, "", objType, data)
}

func stageTestObjectForRepo(t *testing.T, st *store.Store, sb *StagingBudget, repo string, objType format.ObjectType, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	name := format.ObjectNameFromDigest(objType, sum)
	stagingName := formatStagingFilename(repo, objType, name)
	if err := os.WriteFile(st.StagingPath(stagingName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if objType == format.TypeData {
		if err := sb.Reserve(context.Background(), int64(len(data)), nil); err != nil {
			t.Fatal(err)
		}
	}
	res, err := st.UpsertStagedObject(context.Background(), repo, objType, name, int64(len(data)), sum, stagingName, time.Now().Unix())
	if err != nil || res.Status != store.UpsertStaged {
		t.Fatalf("stageTestObject upsert = %+v err=%v", res, err)
	}
	if format.IsPinnedMetadata(objType) {
		if err := linkMetaFile(st.StagingPath(stagingName), st.MetaPath(repo, objType, sum)); err != nil {
			t.Fatal(err)
		}
	}
	return name
}

func TestFlusherRSEGOrderingCachePromotionAndRetry(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	cm, err := NewCacheManager(st, 64<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	sb := NewStagingBudget(64<<20, 0)

	var key [store.MetaKeySize]byte
	_, _ = rand.Read(key[:])

	fl, err := NewFlusher(FlusherConfig{
		Store:          st,
		DataRemote:     rem,
		Cache:          cm,
		Staging:        sb,
		MetaKey:        key[:],
		SegmentSize:    1024,
		SegmentMaxSize: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage in reverse priority order: snapshot, index, data, keys, config.
	snapName := stageTestObject(t, st, sb, format.TypeSnapshots, []byte("snapshot-bytes"))
	idxName := stageTestObject(t, st, sb, format.TypeIndex, []byte("index-bytes"))
	dataName := stageTestObject(t, st, sb, format.TypeData, []byte("data-pack-bytes"))
	keyName := stageTestObject(t, st, sb, format.TypeKeys, []byte("key-bytes"))
	cfgName := stageTestObject(t, st, sb, format.TypeConfig, []byte("cfg-bytes"))
	_ = idxName
	_ = keyName
	_ = cfgName

	ctx := context.Background()
	// First PUT fails: objects must revert cleanly to STAGED with staging files intact.
	rem.failNextPut.Store(true)
	if err := fl.FlushAndPublish(ctx); err == nil {
		t.Fatal("expected first FlushAndPublish to fail on injected PUT error")
	}
	if sb.Used() != int64(len("data-pack-bytes")) {
		t.Fatalf("staging budget after failed flush = %d, want %d", sb.Used(), len("data-pack-bytes"))
	}

	// Second flush succeeds.
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatalf("second FlushAndPublish failed: %v", err)
	}
	if sb.Used() != 0 {
		t.Fatalf("staging budget after successful flush = %d, want 0", sb.Used())
	}

	// Verify data pack was promoted to cache/ and snapshot is in meta/.
	if _, err := os.Stat(st.CachePath(dataName)); err != nil {
		t.Fatalf("expected data pack in cache/: %v", err)
	}
	if _, err := os.Stat(st.MetaPath("", format.TypeSnapshots, sha256.Sum256([]byte("snapshot-bytes")))); err != nil {
		t.Fatalf("expected snapshot in meta/: %v", err)
	}
	_ = snapName

	// Verify remote .seg record order: config -> keys -> data -> index -> snapshots.
	segs, err := rem.List(ctx, "/segments")
	if err != nil || len(segs) != 1 {
		t.Fatalf("remote segments = %+v, err=%v", segs, err)
	}
	rc, _, err := rem.GetStream(ctx, "/segments/"+segs[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()

	var gotTypes []format.ObjectType
	for {
		hdr, err := format.ReadRSEGHeader(rc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadRSEGHeader failed: %v", err)
		}
		gotTypes = append(gotTypes, hdr.Type)
		payload := make([]byte, hdr.PayloadLen)
		if _, err := io.ReadFull(rc, payload); err != nil {
			t.Fatal(err)
		}
		if sha256.Sum256(payload) != hdr.SHA256 {
			t.Fatalf("segment record %s sha256 mismatch", hdr.Type)
		}
	}
	wantOrder := []format.ObjectType{format.TypeConfig, format.TypeKeys, format.TypeData, format.TypeIndex, format.TypeSnapshots}
	if len(gotTypes) != len(wantOrder) {
		t.Fatalf("got types %v, want %v", gotTypes, wantOrder)
	}
	for i := range wantOrder {
		if gotTypes[i] != wantOrder[i] {
			t.Fatalf("order[%d] = %s, want %s (full=%v)", i, gotTypes[i], wantOrder[i], gotTypes)
		}
	}

	// Verify encrypted meta snapshot was published and is importable.
	metas, err := rem.List(ctx, "/meta")
	if err != nil || len(metas) != 1 || metas[0].Name != "meta-000000000001.db.zst.enc" {
		t.Fatalf("remote metas = %+v, err=%v", metas, err)
	}
}

func TestFlusherFenceAndSnapshotPruning(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)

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

	ctx := context.Background()
	// Publish 7 snapshots and verify remote retains only newest 5 (3..7).
	for i := range 7 {
		fl.MarkMetaDirty()
		if err := fl.PublishMetaIfDirty(ctx); err != nil {
			t.Fatalf("publish %d failed: %v", i, err)
		}
	}
	metas, err := rem.List(ctx, "/meta")
	if err != nil || len(metas) != keepMetaSnapshotsCount {
		t.Fatalf("expected %d retained meta snapshots, got %+v (err=%v)", keepMetaSnapshotsCount, metas, err)
	}
	if metas[0].Name != "meta-000000000003.db.zst" || metas[4].Name != "meta-000000000007.db.zst" {
		t.Fatalf("unexpected retained meta range: %+v", metas)
	}

	// Simulate another writer publishing seq=8 out-of-band.
	otherHdr := format.RMETHeader{Version: 1, MetaSeq: 8, WriterID: format.NewULID()}
	hb, _ := otherHdr.Encode()
	_ = rem.Put(ctx, "/meta/meta-000000000008.db.zst", int64(len(hb)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hb[:])), nil
	})

	fl.MarkMetaDirty()
	err = fl.PublishMetaIfDirty(ctx)
	if !errors.Is(err, ErrSplitBrainFence) || !fenceFired.Load() {
		t.Fatalf("expected ErrSplitBrainFence and callback, got err=%v fired=%v", err, fenceFired.Load())
	}

	// Verify own inflight snapshot recovers cleanly without firing fence.
	dir2 := t.TempDir()
	st2, _ := store.Open(dir2)
	defer func() { _ = st2.Close() }()
	rem2 := newFullMemRemote()
	cm2, _ := NewCacheManager(st2, 16<<20, nil)
	fl2, _ := NewFlusher(FlusherConfig{Store: st2, DataRemote: rem2, Cache: cm2, Staging: NewStagingBudget(16<<20, 0)})

	wid, _ := st2.WriterID(ctx)
	_ = st2.BeginMetaPublish(ctx, 1)
	selfHdr := format.RMETHeader{Version: 1, MetaSeq: 1, WriterID: wid}
	shb, _ := selfHdr.Encode()
	_ = rem2.Put(ctx, "/meta/meta-000000000001.db.zst", int64(len(shb)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(shb[:])), nil
	})
	fl2.MarkMetaDirty()
	if err := fl2.PublishMetaIfDirty(ctx); err != nil {
		t.Fatalf("own inflight recovery failed: %v", err)
	}
	seq, _ := st2.MetaSeq(ctx)
	if seq != 2 {
		t.Fatalf("expected recovered seq=2, got %d", seq)
	}
}

func TestFlusherUnlinksMidflightTombstonedData(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	defer func() { _ = st.Close() }()
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	ctx := context.Background()
	dataName := stageTestObject(t, st, sb, format.TypeData, []byte("tombstone-midflight"))
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 1 {
		t.Fatal(err)
	}
	// Tombstone while FLUSHING.
	if _, err := st.DeleteObject(ctx, "", format.TypeData, dataName, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := fl.uploadAndCommitBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if sb.Used() != 0 {
		t.Fatalf("staging budget = %d, want 0", sb.Used())
	}
	if _, err := os.Stat(st.CachePath(dataName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tombstoned flushed pack NOT to enter cache, stat err=%v", err)
	}
}

func TestFlusherSupersedeWhileFlushingNoBudgetLeak(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	defer func() { _ = st.Close() }()
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	ctx := context.Background()
	payload := []byte("superseded-pack")
	sum := sha256.Sum256(payload)
	name := format.ObjectNameFromDigest(format.TypeData, sum)

	// Gen 1 staged & claimed for flush.
	stageTestObject(t, st, sb, format.TypeData, payload)
	batch1, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch1) != 1 {
		t.Fatal(err)
	}
	oldStagingPath := st.StagingPath(batch1[0].StagingName)

	// Tombstone while FLUSHING, then re-POST (gen=2).
	if _, err := st.DeleteObject(ctx, "", format.TypeData, name, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldStagingPath); err != nil {
		t.Fatal(err)
	}
	staging2 := "data-" + name + "." + format.NewULID()
	if err := os.WriteFile(st.StagingPath(staging2), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sb.Reserve(ctx, int64(len(payload)), nil); err != nil {
		t.Fatal(err)
	}
	res2, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(payload)), sum, staging2, 101)
	if err != nil || res2.Gen != 2 {
		t.Fatalf("re-POST = %+v err=%v", res2, err)
	}
	// Budget currently holds gen=1 + gen=2 = 2*len(payload).
	if sb.Used() != int64(2*len(payload)) {
		t.Fatalf("expected 2x used before old batch completes, got %d", sb.Used())
	}

	// Test A: old batch PUT fails -> superseded gen=1 file removed and budget released!
	rem.failNextPut.Store(true)
	if _, err := fl.uploadAndCommitBatch(ctx, batch1); err == nil {
		t.Fatal("expected PUT failure")
	}
	if sb.Used() != int64(len(payload)) {
		t.Fatalf("budget leaked after failed superseded flush: used=%d want=%d", sb.Used(), len(payload))
	}
	if _, err := os.Stat(oldStagingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected old staging file %s removed, stat err=%v", oldStagingPath, err)
	}

	// Test B: repeat with gen=2 claimed & superseded by gen=3, then old batch PUT succeeds!
	batch2, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch2) != 1 {
		t.Fatal(err)
	}
	oldStaging2 := st.StagingPath(batch2[0].StagingName)
	if _, err := st.DeleteObject(ctx, "", format.TypeData, name, 102); err != nil {
		t.Fatal(err)
	}
	staging3 := "data-" + name + "." + format.NewULID()
	if err := os.WriteFile(st.StagingPath(staging3), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sb.Reserve(ctx, int64(len(payload)), nil); err != nil {
		t.Fatal(err)
	}
	if res3, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(payload)), sum, staging3, 103); err != nil || res3.Gen != 3 {
		t.Fatalf("gen=3 upsert failed: %+v err=%v", res3, err)
	}
	if _, err := fl.uploadAndCommitBatch(ctx, batch2); err != nil {
		t.Fatalf("superseded commit failed: %v", err)
	}
	if sb.Used() != int64(len(payload)) {
		t.Fatalf("budget leaked after committed superseded flush: used=%d want=%d", sb.Used(), len(payload))
	}
	if _, err := os.Stat(oldStaging2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected old staging file %s removed", oldStaging2)
	}

	// Flush final gen=3 -> budget reaches 0!
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	if sb.Used() != 0 {
		t.Fatalf("final budget used=%d, want 0", sb.Used())
	}
}

type ambiguousPutRemote struct {
	*fullMemRemote
	ambiguousOnce atomic.Bool
}

func (a *ambiguousPutRemote) Put(ctx context.Context, p string, size int64, getBody func() (io.ReadCloser, error)) error {
	if strings.HasPrefix(p, "/meta/") && a.ambiguousOnce.Swap(false) {
		// Server persists the file, then returns timeout error to client!
		if err := a.fullMemRemote.Put(ctx, p, size, getBody); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	return a.fullMemRemote.Put(ctx, p, size, getBody)
}

func TestFlusherAmbiguousMetaPutAndConcurrentMarkDirty(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	defer func() { _ = st.Close() }()
	rem := &ambiguousPutRemote{fullMemRemote: newFullMemRemote()}
	cm, _ := NewCacheManager(st, 16<<20, nil)
	fl, _ := NewFlusher(FlusherConfig{
		Store:           st,
		DataRemote:      rem,
		Cache:           cm,
		Staging:         NewStagingBudget(16<<20, 0),
		FlushMaxAge:     60 * time.Millisecond,
		MetaPublishIdle: 60 * time.Millisecond,
	})

	ctx := context.Background()
	rem.ambiguousOnce.Store(true)
	fl.MarkMetaDirty()
	if err := fl.PublishMetaIfDirty(ctx); err == nil {
		t.Fatal("expected ambiguous Put error")
	}

	// Next publish recovers via ownInflight (seq=1), then intentionally fail seq=2 Put,
	// and verify the third publish succeeds without firing ErrSplitBrainFence!
	rem.failNextPut.Store(true)
	if err := fl.PublishMetaIfDirty(ctx); err == nil {
		t.Fatal("expected injected seq=2 Put error")
	}
	if err := fl.PublishMetaIfDirty(ctx); err != nil {
		t.Fatalf("recovery after ambiguous Put + failed seq=2 Put failed: %v", err)
	}
	seq, _ := st.MetaSeq(ctx)
	if seq != 2 {
		t.Fatalf("expected seq=2 after recovery, got %d", seq)
	}

	// Simulate concurrent MarkMetaDirty while snapshot generation was captured earlier.
	fl.stateMu.Lock()
	fl.metaDirtyGen = 10
	fl.publishedGen = 9
	fl.stateMu.Unlock()
	// MarkMetaDirty during publish preserves dirty state:
	fl.MarkMetaDirty()
	if !fl.shouldPublishMeta(false, true) {
		// Force idle elapsed:
		fl.stateMu.Lock()
		fl.lastActivity = time.Now().Add(-time.Second)
		fl.stateMu.Unlock()
	}
	if !fl.shouldPublishMeta(false, true) {
		t.Fatal("expected dirty state when metaDirtyGen > publishedGen")
	}

	// Test background Run() flushing aged staged object + idle metadata publish.
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		fl.Run(runCtx)
		close(done)
	}()
	dataName := stageTestObject(t, st, fl.staging, format.TypeData, []byte("aged-pack"))
	fl.MarkMetaDirty()
	// Wait for FlushMaxAge + MetaPublishIdle (~60ms)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(st.CachePath(dataName)); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(st.CachePath(dataName)); err != nil {
		t.Fatalf("expected aged pack flushed by Run loop: %v", err)
	}
	cancel()
	<-done
}

func TestSegmentStreamReaderEdgeCases(t *testing.T) {
	dir := t.TempDir()
	f1 := dir + "/f1"
	f2 := dir + "/f2"
	_ = os.WriteFile(f1, nil, 0o600)
	_ = os.WriteFile(f2, []byte("hello"), 0o600)

	h1, _ := (format.RSEGHeader{Type: format.TypeData, PayloadLen: 0}).EncodeBytes()
	h2, _ := (format.RSEGHeader{Type: format.TypeData, PayloadLen: 5}).EncodeBytes()

	rd := newSegmentStreamReader([]segmentStreamEntry{
		{header: h1, stagingPath: f1, size: 0},
		{header: h2, stagingPath: f2, size: 5},
	})
	var out bytes.Buffer
	oneByte := make([]byte, 1)
	for {
		n, err := rd.Read(oneByte)
		if n > 0 {
			out.Write(oneByte[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("1-byte Read error: %v", err)
		}
	}
	_ = rd.Close()
	if out.Len() != 48+48+5 || !bytes.HasSuffix(out.Bytes(), []byte("hello")) {
		t.Fatalf("unexpected stream output len=%d", out.Len())
	}

	// Truncated payload file -> io.ErrUnexpectedEOF
	_ = os.WriteFile(f2, []byte("hi"), 0o600)
	rdTrunc := newSegmentStreamReader([]segmentStreamEntry{{header: h2, stagingPath: f2, size: 5}})
	_, err := io.ReadAll(rdTrunc)
	_ = rdTrunc.Close()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated file got %v, want io.ErrUnexpectedEOF", err)
	}

	// Close mid-stream rejects further reads
	_ = os.WriteFile(f2, []byte("hello"), 0o600)
	rdClose := newSegmentStreamReader([]segmentStreamEntry{{header: h2, stagingPath: f2, size: 5}})
	buf := make([]byte, 10)
	_, _ = rdClose.Read(buf)
	_ = rdClose.Close()
	if _, err := rdClose.Read(buf); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read after Close got %v, want io.ErrClosedPipe", err)
	}
}

func TestFlusherPressureUnblocksBelowSegmentSize(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	defer func() { _ = st.Close() }()
	rem := newFullMemRemote()
	cm, _ := NewCacheManager(st, 16<<20, nil)
	// StagingCap=100B, SegmentSize=1MiB: staged 60B is far below SegmentSize,
	// yet reserving another 60B must trigger pressure flush and unblock!
	sb := NewStagingBudget(100, 0)
	fl, _ := NewFlusher(FlusherConfig{
		Store:          st,
		DataRemote:     rem,
		Cache:          cm,
		Staging:        sb,
		SegmentSize:    1 << 20,
		SegmentMaxSize: 2 << 20,
	})

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		fl.Run(runCtx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("A"), 60))
	ctx, resCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer resCancel()
	if err := sb.Reserve(ctx, 60, fl); err != nil {
		t.Fatalf("Reserve under pressure failed: %v", err)
	}
	sb.Release(60)
}

type failingPutRemote struct {
	*fullMemRemote
	failPut  atomic.Bool
	putCalls atomic.Int64
}

func (r *failingPutRemote) Put(ctx context.Context, path string, size int64, getBody func() (io.ReadCloser, error)) error {
	r.putCalls.Add(1)
	if r.failPut.Load() {
		return errors.New("simulated backend outage")
	}
	return r.fullMemRemote.Put(ctx, path, size, getBody)
}

func TestFlusherOutageBackoffAndExplicitBypass(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &failingPutRemote{fullMemRemote: newFullMemRemote()}
	rem.failPut.Store(true)
	cm, _ := NewCacheManager(st, 16<<20, nil)
	sb := NewStagingBudget(16<<20, 0)

	fl, err := NewFlusher(FlusherConfig{
		Store:             st,
		DataRemote:        rem,
		Cache:             cm,
		Staging:           sb,
		SegmentSize:       10,
		SegmentMaxSize:    1 << 20,
		OutageBackoffBase: 120 * time.Millisecond,
		OutageBackoffMax:  600 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("D"), 64))

	// First background attempt fails and engages backoff.
	if err := fl.flushIfTriggered(ctx, false); err == nil {
		t.Fatal("expected first flush during outage to fail")
	}
	if calls := rem.putCalls.Load(); calls != 1 {
		t.Fatalf("putCalls after first failure = %d, want 1", calls)
	}

	// Immediate subsequent background attempts are skipped while backoff is active.
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("backed-off flushIfTriggered returned unexpected error: %v", err)
	}
	if calls := rem.putCalls.Load(); calls != 1 {
		t.Fatalf("putCalls during backoff = %d, want 1 (should skip remote)", calls)
	}

	// Explicit FlushAndPublish bypasses backoff; once backend recovers it flushes and resets backoff.
	rem.failPut.Store(false)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatalf("explicit FlushAndPublish after recovery failed: %v", err)
	}
	if sb.Used() != 0 {
		t.Fatalf("staging budget after recovery = %d, want 0", sb.Used())
	}
	fl.opMu.Lock()
	nextBackoff := fl.dataBackoff.next
	backoff := fl.dataBackoff.until
	fl.opMu.Unlock()
	if nextBackoff != 0 || !backoff.IsZero() {
		t.Fatalf("expected backoff reset after success, got nextBackoff=%v backoffUntil=%v", nextBackoff, backoff)
	}

	// Verify exponential growth up to OutageBackoffMax and pressure flag preservation across outage.
	rem.failPut.Store(true)
	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("E"), 64))
	fl.TriggerPressure()
	var prevDelay time.Duration
	for attempt := 1; attempt <= 5; attempt++ {
		fl.opMu.Lock()
		fl.dataBackoff.until = time.Time{}
		fl.opMu.Unlock()
		if err := fl.flushIfTriggered(ctx, false); err == nil {
			t.Fatalf("expected failure on attempt %d", attempt)
		}
		if !fl.pressure.Load() {
			t.Fatalf("attempt %d: expected pressure flag preserved after failed pressured flush", attempt)
		}
		fl.opMu.Lock()
		delay := time.Until(fl.dataBackoff.until)
		fl.opMu.Unlock()
		if delay > 600*time.Millisecond+20*time.Millisecond {
			t.Fatalf("attempt %d: backoff %v exceeded cap 600ms", attempt, delay)
		}
		if attempt == 2 && delay <= prevDelay {
			t.Fatalf("expected exponential backoff growth: attempt 1=%v attempt 2=%v", prevDelay, delay)
		}
		if attempt >= 4 && delay < 500*time.Millisecond {
			t.Fatalf("attempt %d: expected backoff capped near 600ms, got %v", attempt, delay)
		}
		prevDelay = delay
	}
	// Backed-off skip must also preserve pressure flag.
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("backed-off skip returned unexpected error: %v", err)
	}
	if !fl.pressure.Load() {
		t.Fatal("expected pressure flag preserved during backed-off skip")
	}
}

func TestFlusherAutoFlushRespectsMinSegmentSizeAndOversizedIsolation(t *testing.T) {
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

	fl, err := NewFlusher(FlusherConfig{
		Store:          st,
		DataRemote:     rem,
		Cache:          cm,
		Staging:        sb,
		SegmentSize:    1000,
		SegmentMaxSize: 2000,
		FlushMaxAge:    2 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage small data + index + snapshot (< 1000B) AND an oversized 2500B data object.
	smallName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("s"), 200))
	idxName := stageTestObject(t, st, sb, format.TypeIndex, bytes.Repeat([]byte("i"), 100))
	snapName := stageTestObject(t, st, sb, format.TypeSnapshots, bytes.Repeat([]byte("n"), 50))
	overName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("O"), 2500))

	// Auto-flush triggers because total > 1000B, flushes ONLY the oversized object solo,
	// and keeps small data + index + snapshot STAGED (< min SegmentSize=1000B).
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("auto flushIfTriggered failed: %v", err)
	}
	segs, err := rem.List(ctx, "/segments")
	if err != nil || len(segs) != 1 {
		t.Fatalf("remote segments = %+v (err=%v), want 1 solo oversized segment", segs, err)
	}
	overRec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, overName)
	if !ok || overRec.SyncState != "REMOTE" {
		t.Fatalf("oversized object = %+v ok=%v, want REMOTE", overRec, ok)
	}
	for _, tc := range []struct {
		typ  format.ObjectType
		name string
	}{
		{format.TypeData, smallName},
		{format.TypeIndex, idxName},
		{format.TypeSnapshots, snapName},
	} {
		rec, ok, _ := st.LookupActiveObject(ctx, "", tc.typ, tc.name)
		if !ok || rec.SyncState != "STAGED" {
			t.Fatalf("small item %s/%s = %+v ok=%v, want STAGED", tc.typ, tc.name, rec, ok)
		}
	}

	// Stage enough additional data (900B) so small + new + index + snap >= 1000B and <= 2000B -> auto-flushes together!
	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("m"), 900))
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("second auto flushIfTriggered failed: %v", err)
	}
	segs, _ = rem.List(ctx, "/segments")
	if len(segs) != 2 {
		t.Fatalf("expected 2 segments after accumulating >= SegmentSize, got %d", len(segs))
	}
	if rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeSnapshots, snapName); !ok || rec.SyncState != "REMOTE" {
		t.Fatalf("snapshot state = %+v ok=%v, want REMOTE", rec, ok)
	}
}

func TestFlusherExpiredAgeForcesRemainingSmallObjectsWhenOversizedPresent(t *testing.T) {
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

	fl, err := NewFlusher(FlusherConfig{
		Store:          st,
		DataRemote:     rem,
		Cache:          cm,
		Staging:        sb,
		SegmentSize:    1000,
		SegmentMaxSize: 2000,
		FlushMaxAge:    10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	smallName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("a"), 200))
	time.Sleep(30 * time.Millisecond)
	overName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("B"), 2500))

	// Idle check sees oldest object past FlushMaxAge AND total >= SegmentSize -> forceAll drains BOTH!
	if err := fl.flushIfTriggered(ctx, true); err != nil {
		t.Fatalf("idle flushIfTriggered failed: %v", err)
	}
	if rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, smallName); !ok || rec.SyncState != "REMOTE" {
		t.Fatalf("smallName = %+v ok=%v, want REMOTE", rec, ok)
	}
	if rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, overName); !ok || rec.SyncState != "REMOTE" {
		t.Fatalf("overName = %+v ok=%v, want REMOTE", rec, ok)
	}
	segs, _ := rem.List(ctx, "/segments")
	if len(segs) != 2 {
		t.Fatalf("expected 2 segments ([oversized] + [small]), got %d", len(segs))
	}
}

type barrierPutRemote struct {
	*fullMemRemote
	entered  chan struct{}
	release  chan struct{}
	active   atomic.Int32
	maxSeen  atomic.Int32
	failCall atomic.Int32
	calls    atomic.Int32
}

func newBarrierPutRemote(buf int) *barrierPutRemote {
	return &barrierPutRemote{
		fullMemRemote: newFullMemRemote(),
		entered:       make(chan struct{}, buf),
		release:       make(chan struct{}),
	}
}

func (b *barrierPutRemote) Put(ctx context.Context, p string, size int64, getBody func() (io.ReadCloser, error)) error {
	if !strings.HasPrefix(p, "/segments/") {
		return b.fullMemRemote.Put(ctx, p, size, getBody)
	}
	callNum := b.calls.Add(1)
	cur := b.active.Add(1)
	for {
		prev := b.maxSeen.Load()
		if cur <= prev || b.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer b.active.Add(-1)

	b.entered <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}

	if fc := b.failCall.Load(); fc > 0 && callNum == fc {
		return errors.New("injected parallel segment PUT failure")
	}
	return b.fullMemRemote.Put(ctx, p, size, getBody)
}

func TestNewFlusherRejectsInvalidConcurrency(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)

	if _, err := NewFlusher(FlusherConfig{
		Store:            st,
		DataRemote:       newFullMemRemote(),
		Cache:            cm,
		Staging:          sb,
		FlushConcurrency: -1,
	}); err == nil {
		t.Fatal("expected NewFlusher to reject negative FlushConcurrency")
	}
}

func TestFlusherParallelSegmentUploadsAndMidFlightTrigger(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newBarrierPutRemote(4)
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, err := NewFlusher(FlusherConfig{
		Store:            st,
		DataRemote:       rem,
		Cache:            cm,
		Staging:          sb,
		SegmentSize:      500,
		SegmentMaxSize:   600,
		FlushConcurrency: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage 1 segment initially so worker 1 starts alone.
	name1 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("1"), 500))
	done := make(chan error, 1)
	go func() {
		done <- fl.flushIfTriggered(ctx, false)
	}()

	select {
	case <-rem.entered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for worker 1 to enter Put")
	}

	// Stage a second segment while worker 1 is mid-PUT and wake triggerCh -> worker 2 must overlap!
	name2 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("2"), 500))
	fl.Trigger()

	select {
	case <-rem.entered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for worker 2 to start concurrently on mid-flight Trigger")
	}

	if got := rem.maxSeen.Load(); got != 2 {
		t.Fatalf("max concurrent segment PUTs = %d, want 2", got)
	}

	close(rem.release)
	if err := <-done; err != nil {
		t.Fatalf("parallel flushIfTriggered failed: %v", err)
	}
	if sb.Used() != 0 {
		t.Fatalf("staging budget after parallel flush = %d, want 0", sb.Used())
	}
	for _, n := range []string{name1, name2} {
		rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, n)
		if !ok || rec.SyncState != "REMOTE" {
			t.Fatalf("object %s state = %+v ok=%v, want REMOTE", n, rec, ok)
		}
	}
}

func TestFlusherParallelPartialFailureRevertsAndSingleStepBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newBarrierPutRemote(4)
	rem.failCall.Store(1) // Fail first upload, allow second concurrent upload to succeed.
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, err := NewFlusher(FlusherConfig{
		Store:             st,
		DataRemote:        rem,
		Cache:             cm,
		Staging:           sb,
		SegmentSize:       500,
		SegmentMaxSize:    600,
		FlushConcurrency:  2,
		OutageBackoffBase: 100 * time.Millisecond,
		OutageBackoffMax:  800 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	n1 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("A"), 500))
	n2 := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("B"), 500))

	done := make(chan error, 1)
	go func() {
		done <- fl.flushIfTriggered(ctx, false)
	}()

	for i := range 2 {
		select {
		case <-rem.entered:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for worker %d", i+1)
		}
	}
	close(rem.release)

	if err := <-done; err == nil {
		t.Fatal("expected error from partial parallel upload failure")
	}
	if active := rem.active.Load(); active != 0 {
		t.Fatalf("expected all workers drained on return, active=%d", active)
	}

	// Exactly one object committed REMOTE and one reverted cleanly to STAGED.
	var remoteCount, stagedCount int
	for _, n := range []string{n1, n2} {
		rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, n)
		if !ok {
			t.Fatalf("missing object %s", n)
		}
		switch rec.SyncState {
		case "REMOTE":
			remoteCount++
		case "STAGED":
			stagedCount++
		default:
			t.Fatalf("unexpected sync_state %q for %s", rec.SyncState, n)
		}
	}
	if remoteCount != 1 || stagedCount != 1 {
		t.Fatalf("states remote=%d staged=%d, want 1 and 1", remoteCount, stagedCount)
	}

	// Backoff must advance only once (dataBackoff.next == 2*base == 200ms).
	fl.opMu.Lock()
	nextBackoff := fl.dataBackoff.next
	fl.opMu.Unlock()
	if nextBackoff != 200*time.Millisecond {
		t.Fatalf("nextBackoff = %v, want 200ms (single step)", nextBackoff)
	}
}

func TestFlusherMetaOutageDoesNotBlockDataFlushes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	dataRem := newFullMemRemote()
	metaRem := &failingPutRemote{fullMemRemote: newFullMemRemote()}
	metaRem.failPut.Store(true)

	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, err := NewFlusher(FlusherConfig{
		Store:             st,
		DataRemote:        dataRem,
		MetaRemote:        metaRem,
		Cache:             cm,
		Staging:           sb,
		SegmentSize:       100,
		SegmentMaxSize:    1000,
		OutageBackoffBase: 5 * time.Second,
		OutageBackoffMax:  10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trigger a meta publish failure so metaBackoff enters a 5s window.
	stageTestObject(t, st, sb, format.TypeConfig, []byte("cfg"))
	if err := fl.FlushAndPublish(ctx); err == nil {
		t.Fatal("expected meta-remote failure")
	}

	// Stage data exceeding SegmentSize and trigger auto-flush while metaBackoff is active.
	dataName := stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("D"), 200))
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("data flush during meta outage failed: %v", err)
	}
	rec, ok, _ := st.LookupActiveObject(ctx, "", format.TypeData, dataName)
	if !ok || rec.SyncState != "REMOTE" {
		t.Fatalf("data object = %+v ok=%v, want REMOTE despite meta outage", rec, ok)
	}
}

func TestFlusherCommitErrorSignalsRevert(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rem := newFullMemRemote()
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, err := NewFlusher(FlusherConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
	})
	if err != nil {
		t.Fatal(err)
	}

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("R"), 128))
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 1 {
		t.Fatalf("ClaimStagedBatch = (%d, %v), want 1", len(batch), err)
	}

	// Close the store so CommitFlushedSegment fails after Put succeeds.
	_ = st.Close()
	if _, _, err := fl.uploadAndCommitBatchCore(ctx, batch); err == nil {
		t.Fatal("expected CommitFlushedSegment error on closed store")
	}
}

type delayedPutRemote struct {
	*fullMemRemote
	delay time.Duration
}

func (d *delayedPutRemote) Put(ctx context.Context, remotePath string, size int64, getBody func() (io.ReadCloser, error)) error {
	if strings.HasPrefix(remotePath, "/segments/") {
		time.Sleep(d.delay)
	}
	return d.fullMemRemote.Put(ctx, remotePath, size, getBody)
}

func TestFlusherSegmentCreatedAtUsesULIDMintTime(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &delayedPutRemote{fullMemRemote: newFullMemRemote(), delay: 1100 * time.Millisecond}
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})

	stageTestObject(t, st, sb, format.TypeData, bytes.Repeat([]byte("M"), 128))
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatalf("FlushAndPublish failed: %v", err)
	}
	segs, err := st.ActiveSegments(ctx)
	if err != nil || len(segs) != 1 {
		t.Fatalf("ActiveSegments = (%d, %v), want 1", len(segs), err)
	}
	ulidUnix := func() int64 {
		ts, err := format.ParseULIDTime(segs[0].SegID)
		if err != nil {
			t.Fatal(err)
		}
		return ts.Unix()
	}()
	if segs[0].CreatedAt != ulidUnix {
		t.Fatalf("segments.created_at = %d, want ULID mint time %d", segs[0].CreatedAt, ulidUnix)
	}
}

type trackingEnsureRemote struct {
	*fullMemRemote
	ensureCalls atomic.Int32
	failEnsure  atomic.Bool
	failGet     atomic.Bool
}

func (r *trackingEnsureRemote) EnsureDirs(ctx context.Context, dirs ...string) error {
	r.ensureCalls.Add(1)
	if r.failEnsure.Load() {
		return errors.New("injected ensure outage")
	}
	return r.fullMemRemote.EnsureDirs(ctx, dirs...)
}

func (r *trackingEnsureRemote) GetRange(ctx context.Context, p string, start, end int64) (io.ReadCloser, error) {
	if r.failGet.Load() && strings.HasPrefix(p, "/segments/") {
		return nil, errors.New("injected get outage")
	}
	return r.fullMemRemote.GetRange(ctx, p, start, end)
}

func TestFlusherLazySegmentsDirBackgroundHydrationAndBestEffortSnapshot(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &trackingEnsureRemote{fullMemRemote: newFullMemRemote()}
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)

	// Flush a pinned config first, then remove its local meta/ file to simulate missing pinned metadata.
	flInit, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	cfgPayload := []byte(`{"id":"bg-hydrate"}`)
	stageTestObject(t, st, sb, format.TypeConfig, cfgPayload)
	if err := flInit.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	cfgPath := st.MetaPath("", format.TypeConfig, sha256.Sum256(cfgPayload))
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}

	// Simulate degraded startup: SegmentsDirReady=false, InitialDataRemoteErr set, UnhydratedMetaCount=1.
	rem.ensureCalls.Store(0)
	rem.failGet.Store(true)
	fl, err := NewFlusher(FlusherConfig{
		Store:                st,
		DataRemote:           rem,
		Cache:                cm,
		Staging:              sb,
		OutageBackoffBase:    5 * time.Second,
		OutageBackoffMax:     10 * time.Second,
		SegmentsDirReady:     false,
		InitialDataRemoteErr: errors.New("startup dial refused"),
		UnhydratedMetaCount:  1,
	})
	if err != nil {
		t.Fatal(err)
	}

	stSnap := fl.StatusSnapshot()
	if !stSnap.Degraded || !stSnap.DataRemote.Failing || fl.segmentsDirReady.Load() || stSnap.UnhydratedMetaCount != 1 {
		t.Fatalf("initial degraded StatusSnapshot = %+v, unexpected", stSnap)
	}

	// FlushAndPublishBestEffort must defer immediately during active dataBackoff without calling EnsureDirs.
	stageTestObject(t, st, sb, format.TypeSnapshots, []byte("snap-during-outage"))
	if err := fl.FlushAndPublishBestEffort(ctx); err != nil {
		t.Fatalf("FlushAndPublishBestEffort returned error during backoff: %v", err)
	}
	if rem.ensureCalls.Load() != 0 {
		t.Fatalf("EnsureDirs called %d times during active backoff, want 0", rem.ensureCalls.Load())
	}

	// Recover remote and expire backoff: flushIfTriggered heals pinned meta and lazily ensures /segments.
	rem.failGet.Store(false)
	fl.dataBackoff.reset()
	fl.TriggerPressure()
	if err := fl.flushIfTriggered(ctx, false); err != nil {
		t.Fatalf("flushIfTriggered after recovery failed: %v", err)
	}
	if rem.ensureCalls.Load() == 0 {
		t.Fatal("expected lazy EnsureDirs(/segments) on first flush after degraded start")
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected background re-hydration of %s, stat err=%v", cfgPath, err)
	}
	stRecovered := fl.StatusSnapshot()
	if stRecovered.Degraded || stRecovered.DataRemote.Failing || !fl.segmentsDirReady.Load() || stRecovered.UnhydratedMetaCount != 0 {
		t.Fatalf("recovered StatusSnapshot = %+v, want healthy", stRecovered)
	}
}

func TestFlusherIdleDataRemoteRecoveryClearsDegradedStatus(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &trackingEnsureRemote{fullMemRemote: newFullMemRemote()}
	rem.failEnsure.Store(true)
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)

	// Start degraded with nothing staged and zero unhydrated meta.
	fl, err := NewFlusher(FlusherConfig{
		Store:                st,
		DataRemote:           rem,
		Cache:                cm,
		Staging:              sb,
		OutageBackoffBase:    5 * time.Second,
		OutageBackoffMax:     10 * time.Second,
		SegmentsDirReady:     false,
		InitialDataRemoteErr: errors.New("startup dial refused"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !fl.StatusSnapshot().Degraded {
		t.Fatal("expected initial Degraded=true")
	}

	expireDataBackoff := func() {
		fl.dataBackoff.mu.Lock()
		fl.dataBackoff.until = time.Time{}
		fl.dataBackoff.mu.Unlock()
	}

	// Expire backoff while data-remote is still down: periodic tick probes EnsureDirs and re-arms backoff.
	expireDataBackoff()
	if err := fl.flushIfTriggered(ctx, true); err == nil {
		t.Fatal("expected idle recovery probe to fail while data-remote is still down")
	}
	if !fl.StatusSnapshot().Degraded || !fl.dataBackoff.active(time.Now()) {
		t.Fatalf("expected Degraded=true and active backoff after failed probe, got %+v", fl.StatusSnapshot())
	}

	// Bring data-remote back up and expire backoff (keeping lastErr set) with nothing staged: idle tick recovers cleanly.
	rem.failEnsure.Store(false)
	expireDataBackoff()
	if !fl.StatusSnapshot().Degraded {
		t.Fatal("expected Degraded=true prior to idle recovery probe")
	}
	if err := fl.flushIfTriggered(ctx, true); err != nil {
		t.Fatalf("idle recovery probe failed after remote recovered: %v", err)
	}
	got := fl.StatusSnapshot()
	if got.Degraded || got.DataRemote.Failing || !fl.segmentsDirReady.Load() {
		t.Fatalf("StatusSnapshot after idle recovery = %+v, want healthy", got)
	}
}

func TestFlusherLogsTheStartAndEndOfADataRemoteFailureOnce(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &trackingEnsureRemote{fullMemRemote: newFullMemRemote()}
	rem.failEnsure.Store(true)
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	var logs bytes.Buffer
	fl, err := NewFlusher(FlusherConfig{
		Store:             st,
		DataRemote:        rem,
		Cache:             cm,
		Staging:           sb,
		OutageBackoffBase: 5 * time.Second,
		OutageBackoffMax:  10 * time.Second,
		SegmentsDirReady:  false,
		Logger:            slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	expireDataBackoff := func() {
		fl.dataBackoff.mu.Lock()
		fl.dataBackoff.until = time.Time{}
		fl.dataBackoff.mu.Unlock()
	}

	for attempt := range 3 {
		expireDataBackoff()
		if err := fl.flushIfTriggered(ctx, true); err == nil {
			t.Fatalf("attempt %d succeeded while the data remote is down", attempt)
		}
	}
	if got := strings.Count(logs.String(), `level=WARN msg="data remote failing"`); got != 1 {
		t.Fatalf("logged %d \"data remote failing\" records over three failed attempts, want 1:\n%s", got, logs.String())
	}

	rem.failEnsure.Store(false)
	for range 2 {
		expireDataBackoff()
		if err := fl.flushIfTriggered(ctx, true); err != nil {
			t.Fatalf("attempt after the data remote came back failed: %v", err)
		}
	}
	if got := strings.Count(logs.String(), `level=INFO msg="data remote recovered"`); got != 1 {
		t.Fatalf("logged %d \"data remote recovered\" records, want 1:\n%s", got, logs.String())
	}

	// A second failing period is announced again.
	rem.failEnsure.Store(true)
	fl.InvalidateSegmentsDir()
	expireDataBackoff()
	if err := fl.flushIfTriggered(ctx, true); err == nil {
		t.Fatal("attempt succeeded while the data remote is down again")
	}
	if got := strings.Count(logs.String(), `level=WARN msg="data remote failing"`); got != 2 {
		t.Fatalf("logged %d \"data remote failing\" records over two failing periods, want 2:\n%s", got, logs.String())
	}
}
