package proxy

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

type stubFlusher struct {
	triggers  atomic.Int32
	dirty     atomic.Int32
	onTrigger func()
}

func (s *stubFlusher) Trigger() {
	s.triggers.Add(1)
	if s.onTrigger != nil {
		s.onTrigger()
	}
}
func (s *stubFlusher) TriggerPressure()                                { s.Trigger() }
func (s *stubFlusher) FlushAndPublish(context.Context) error           { return nil }
func (s *stubFlusher) FlushAndPublishBestEffort(context.Context) error { return nil }
func (s *stubFlusher) MarkMetaDirty()                                  { s.dirty.Add(1) }

type memRemote struct {
	mu      sync.Mutex
	files   map[string][]byte
	getHits atomic.Int32
}

func newMemRemote() *memRemote {
	return &memRemote{files: make(map[string][]byte)}
}

func (m *memRemote) EnsureDirs(context.Context, ...string) error { return nil }
func (m *memRemote) Put(_ context.Context, p string, _ int64, getBody func() (io.ReadCloser, error)) error {
	if getBody == nil {
		m.mu.Lock()
		m.files[p] = nil
		m.mu.Unlock()
		return nil
	}
	rc, err := getBody()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.files[p] = b
	m.mu.Unlock()
	return nil
}
func (m *memRemote) GetStream(_ context.Context, p string) (io.ReadCloser, int64, error) {
	m.mu.Lock()
	b, ok := m.files[p]
	m.mu.Unlock()
	if !ok {
		return nil, 0, remote.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}
func (m *memRemote) GetRange(_ context.Context, p string, start, end int64) (io.ReadCloser, error) {
	m.getHits.Add(1)
	m.mu.Lock()
	b, ok := m.files[p]
	m.mu.Unlock()
	if !ok {
		return nil, remote.ErrNotFound
	}
	if start < 0 || end >= int64(len(b)) || end < start {
		return nil, remote.ErrRangeUnsatisfiable
	}
	cp := append([]byte(nil), b[start:end+1]...)
	return io.NopCloser(bytes.NewReader(cp)), nil
}
func (m *memRemote) Delete(_ context.Context, p string) error {
	m.mu.Lock()
	delete(m.files, p)
	m.mu.Unlock()
	return nil
}
func (m *memRemote) List(_ context.Context, dir string) ([]remote.RemoteEntry, error) {
	return nil, nil
}

func newTestHandler(t *testing.T, stagingCap, diskCap int64, htpasswd string) (*Handler, *store.Store, *memRemote, *StagingBudget, *CacheManager, *ReaderPins, *stubFlusher) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rem := newMemRemote()
	sb := NewStagingBudget(stagingCap, 0)
	cm, err := NewCacheManager(st, diskCap, sb)
	if err != nil {
		t.Fatal(err)
	}
	pins := NewReaderPins()
	fl := &stubFlusher{}
	h, err := NewHandler(HandlerConfig{
		Store:        st,
		DataRemote:   rem,
		Cache:        cm,
		Staging:      sb,
		Pins:         pins,
		Flusher:      fl,
		HtpasswdPath: htpasswd,
		MinFreeDisk:  1024, // allow tests on small tmpfs
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, st, rem, sb, cm, pins, fl
}

func TestHandlerResticRESTSurfaceAndCache(t *testing.T) {
	h, st, rem, sb, _, _, _ := newTestHandler(t, 16<<20, 64<<20, "")
	srv := httptest.NewServer(h)
	defer srv.Close()

	// POST /?create=true and DELETE / -> 501
	resp, err := http.Post(srv.URL+"/?create=true", "application/octet-stream", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("create repo status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	reqDelRoot, _ := http.NewRequest(http.MethodDelete, srv.URL+"/", nil)
	resp, err = http.DefaultClient.Do(reqDelRoot)
	if err != nil || resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("DELETE / status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// POST /config once -> 200, second -> 403
	cfgBytes := []byte(`{"id":"repo1"}`)
	resp, _ = http.Post(srv.URL+"/config", "application/octet-stream", bytes.NewReader(cfgBytes))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first POST /config = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp, _ = http.Post(srv.URL+"/config", "application/octet-stream", bytes.NewReader(cfgBytes))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("second POST /config = %d, want 403", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Bad SHA-256 on POST /data/<hash> -> 400
	badHash := hex.EncodeToString(make([]byte, 32))
	resp, _ = http.Post(srv.URL+"/data/"+badHash, "application/octet-stream", bytes.NewBufferString("mismatch"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched hash POST = %d, want 400", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Valid POST /data/<hash> -> staged locally, Range GET works, v1 & v2 LIST work.
	pack := []byte("0123456789abcdefghij")
	packSum := sha256.Sum256(pack)
	packName := hex.EncodeToString(packSum[:])

	resp, _ = http.Post(srv.URL+"/data/"+packName, "application/octet-stream", bytes.NewReader(pack))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid POST /data = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging used = %d, want %d", sb.Used(), len(pack))
	}

	// Idempotent re-POST should keep staging used unchanged.
	resp, _ = http.Post(srv.URL+"/data/"+packName, "application/octet-stream", bytes.NewReader(pack))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent POST /data = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging used after idempotent POST = %d, want %d", sb.Used(), len(pack))
	}

	// LIST v1
	resp, _ = http.Get(srv.URL + "/data/")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != mimeTypeAPIV1 {
		t.Fatalf("LIST v1 headers unexpected: status=%d ct=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var namesV1 []string
	_ = json.NewDecoder(resp.Body).Decode(&namesV1)
	_ = resp.Body.Close()
	if len(namesV1) != 1 || namesV1[0] != packName {
		t.Fatalf("LIST v1 = %+v", namesV1)
	}

	// HEAD /data/<hash>
	resp, _ = http.Head(srv.URL + "/data/" + packName)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(pack)) {
		t.Fatalf("HEAD = (%d, CL=%d), want (200, %d)", resp.StatusCode, resp.ContentLength, len(pack))
	}

	// LIST v2
	reqList, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/", nil)
	reqList.Header.Set("Accept", mimeTypeAPIV2)
	resp, _ = http.DefaultClient.Do(reqList)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != mimeTypeAPIV2 {
		t.Fatalf("LIST v2 headers unexpected: status=%d ct=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var items []store.ListItem
	_ = json.NewDecoder(resp.Body).Decode(&items)
	_ = resp.Body.Close()
	if len(items) != 1 || items[0].Name != packName || items[0].Size != int64(len(pack)) {
		t.Fatalf("LIST v2 = %+v", items)
	}

	// Empty LIST returns [] (not null)
	resp, _ = http.Get(srv.URL + "/snapshots/")
	rawSnapList, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(rawSnapList) != "[]" {
		t.Fatalf("empty LIST = %q, want []", rawSnapList)
	}

	// Locks lifecycle: hash mismatch -> 400, valid -> 200, duplicate -> 403
	resp, _ = http.Post(srv.URL+"/locks/"+badHash, "application/octet-stream", bytes.NewBufferString("wrong"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("lock hash mismatch = %d, want 400", resp.StatusCode)
	}
	lockBody := []byte("lock payload")
	lockSum := sha256.Sum256(lockBody)
	lockName := hex.EncodeToString(lockSum[:])
	resp, _ = http.Post(srv.URL+"/locks/"+lockName, "application/octet-stream", bytes.NewReader(lockBody))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST lock = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	resp, _ = http.Post(srv.URL+"/locks/"+lockName, "application/octet-stream", bytes.NewReader(lockBody))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("duplicate POST lock = %d, want 403", resp.StatusCode)
	}

	// Simulate remote segment for cache-miss coalesced Range read.
	remotePack := []byte("REMOTE_PACK_PAYLOAD_DATA_XYZ")
	remoteSum := sha256.Sum256(remotePack)
	remoteName := hex.EncodeToString(remoteSum[:])
	ctx := context.Background()
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, remoteName, int64(len(remotePack)), remoteSum, "data-"+remoteName+".1", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false); err != nil {
		t.Fatal(err)
	}
	segID := format.NewULID()
	// Put remote pack at offset 48 inside remote segment.
	segBuf := append(make([]byte, 48), remotePack...)
	_ = rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBuf)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segBuf)), nil
	})
	if _, err := st.CommitFlushedSegment(ctx, segID, int64(len(segBuf)), 101, []store.FlushedItemPlacement{
		{Type: format.TypeData, Name: remoteName, Gen: 1, StagingName: "data-" + remoteName + ".1", PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}
	// Do NOT put into cache/; force remote fetch + Range 7..10 ("PACK").
	reqRange, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/"+remoteName, nil)
	reqRange.Header.Set("Range", "bytes=7-10")
	resp, _ = http.DefaultClient.Do(reqRange)
	gotRange, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(gotRange) != "PACK" {
		t.Fatalf("cache-miss range = (%d, %q), want (206, PACK)", resp.StatusCode, gotRange)
	}
	// Second read must hit cache/ with 0 extra remote GetRange calls.
	hitsBefore := rem.getHits.Load()
	resp, _ = http.Get(srv.URL + "/data/" + remoteName)
	gotFull, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(gotFull) != string(remotePack) || rem.getHits.Load() != hitsBefore {
		t.Fatalf("expected cache hit; full=%q hitsBefore=%d after=%d", gotFull, hitsBefore, rem.getHits.Load())
	}

	// DELETE tombstones remote object -> GET returns 404, re-DELETE returns 200 (idempotent).
	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+remoteName, nil)
	resp, _ = http.DefaultClient.Do(reqDel)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE = %d", resp.StatusCode)
	}
	reqDel2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+remoteName, nil)
	resp, _ = http.DefaultClient.Do(reqDel2)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat DELETE = %d, want 200", resp.StatusCode)
	}
	resp, _ = http.Get(srv.URL + "/data/" + remoteName)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET tombstoned = %d, want 404", resp.StatusCode)
	}
}

type blockingRangeRemote struct {
	*memRemote
	started chan struct{}
	release chan struct{}
}

func (b *blockingRangeRemote) GetRange(ctx context.Context, p string, start, end int64) (io.ReadCloser, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.memRemote.GetRange(ctx, p, start, end)
}

func TestHandlerSingleflightLeaderCancelAndCachePinning(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &blockingRangeRemote{
		memRemote: newMemRemote(),
		started:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	// Tiny diskCap (1 byte) forces immediate self-eviction as soon as CacheManager unpins!
	cm, err := NewCacheManager(st, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(HandlerConfig{
		Store:       st,
		DataRemote:  rem,
		Cache:       cm,
		Staging:     NewStagingBudget(16<<20, 0),
		Pins:        NewReaderPins(),
		MinFreeDisk: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	pack := []byte("COALESCED_LEADER_CANCEL_TEST")
	sum := sha256.Sum256(pack)
	name := hex.EncodeToString(sum[:])
	ctx := context.Background()
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(pack)), sum, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false); err != nil {
		t.Fatal(err)
	}
	segID := format.NewULID()
	segBuf := append(make([]byte, 48), pack...)
	_ = rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBuf)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segBuf)), nil
	})
	if _, err := st.CommitFlushedSegment(ctx, segID, int64(len(segBuf)), 101, []store.FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: 1, StagingName: "data-" + name + ".1", PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}

	// Leader cancels its request while singleflight download is blocked.
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(leaderCtx, http.MethodGet, srv.URL+"/data/"+name, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			leaderDone <- err
			return
		}
		_ = resp.Body.Close()
		leaderDone <- nil
	}()

	<-rem.started

	// Follower arrives while leader is in flight; then leader cancels.
	followerDone := make(chan int, 1)
	followerBody := make(chan string, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/data/" + name)
		if err != nil {
			followerDone <- 0
			followerBody <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		followerDone <- resp.StatusCode
		followerBody <- string(b)
	}()

	time.Sleep(30 * time.Millisecond)
	cancelLeader()
	<-leaderDone
	close(rem.release)

	code := <-followerDone
	body := <-followerBody
	if code != http.StatusOK || body != string(pack) {
		t.Fatalf("follower after leader cancel got (%d, %q), want (200, %q)", code, body, pack)
	}
	// Close server so leader's detached server goroutine finishes Unpin, then deferred eviction clears cache.
	srv.Close()
	if cm.CacheBytes() != 0 {
		t.Fatalf("expected deferred eviction after Unpin, CacheBytes = %d", cm.CacheBytes())
	}
}

func TestHandlerStagingBudgetNoLeakOnRePostRevertedTombstone(t *testing.T) {
	h, st, _, sb, _, _, _ := newTestHandler(t, 64<<20, 64<<20, "")
	srv := httptest.NewServer(h)
	defer srv.Close()

	pack := []byte("REVERTED_TOMBSTONE_PACK")
	sum := sha256.Sum256(pack)
	name := hex.EncodeToString(sum[:])

	resp, _ := http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
	_ = resp.Body.Close()
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("initial used = %d, want %d", sb.Used(), len(pack))
	}

	ctx := context.Background()
	batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
	if err != nil || len(batch) != 1 {
		t.Fatal(err)
	}
	// Delete while FLUSHING, then revert FLUSHING -> STAGED (simulating failed flush).
	if _, err := st.DeleteObject(ctx, "", format.TypeData, name, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevertFlushingToStaged(ctx, batch); err != nil {
		t.Fatal(err)
	}

	// Re-POST identical pack: must release old staging reservation so Used stays len(pack).
	resp, _ = http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-POST status = %d", resp.StatusCode)
	}
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging budget leaked: used = %d, want %d", sb.Used(), len(pack))
	}
}

func TestHandlerLargePackPassThroughAndRange416(t *testing.T) {
	h, st, rem, _, _, _, _ := newTestHandler(t, 16<<20, 64<<20, "")
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Create a >32 MiB object record in SQLite backed by memRemote (using sparse test slice of 33 MiB).
	size := int64(defaultCacheCoalesceMaxBytes + 1024)
	payload := make([]byte, size)
	copy(payload[100:], []byte("PASS_THROUGH_SLICE"))
	sum := sha256.Sum256(payload)
	name := hex.EncodeToString(sum[:])

	ctx := context.Background()
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, size, sum, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimStagedBatch(ctx, 0, size+1024, false); err != nil {
		t.Fatal(err)
	}
	segID := format.NewULID()
	segData := append(make([]byte, 48), payload...)
	_ = rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segData)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(segData)), nil
	})
	if _, err := st.CommitFlushedSegment(ctx, segID, int64(len(segData)), 101, []store.FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: 1, StagingName: "data-" + name + ".1", PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/"+name, nil)
	req.Header.Set("Range", "bytes=100-117")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	wantCR := "bytes 100-117/" + strconv.FormatInt(size, 10)
	if resp.StatusCode != http.StatusPartialContent || string(got) != "PASS_THROUGH_SLICE" || resp.Header.Get("Content-Range") != wantCR {
		t.Fatalf("passthrough range = (%d, %q, CR=%q)", resp.StatusCode, got, resp.Header.Get("Content-Range"))
	}
	// Must NOT populate cache/
	if _, err := os.Stat(st.CachePath(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected >32MiB pack not to enter cache, stat err=%v", err)
	}

	// Out-of-bounds Range -> 416
	req416, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/"+name, nil)
	req416.Header.Set("Range", "bytes=999999999-")
	resp, _ = http.DefaultClient.Do(req416)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("OOB Range = %d, want 416", resp.StatusCode)
	}
}

func TestHandlerStagingBackpressureAndHtpasswdAuth(t *testing.T) {
	// Write htpasswd with bcrypt and {SHA}
	bHash, err := bcrypt.GenerateFromPassword([]byte("secret1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	s1 := sha1.Sum([]byte("secret2"))
	htPath := filepath.Join(t.TempDir(), ".htpasswd")
	htContent := "alice:" + string(bHash) + "\nbob:{SHA}" + base64.StdEncoding.EncodeToString(s1[:]) + "\n"
	if err := os.WriteFile(htPath, []byte(htContent), 0o600); err != nil {
		t.Fatal(err)
	}

	h, _, _, sb, _, _, _ := newTestHandler(t, 10, 1<<20, htPath)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Unauthenticated -> 401
	resp, _ := http.Get(srv.URL + "/data/")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth = %d, want 401", resp.StatusCode)
	}

	// Valid bcrypt auth
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/", nil)
	req.SetBasicAuth("alice", "secret1")
	resp, _ = http.DefaultClient.Do(req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice auth = %d, want 200", resp.StatusCode)
	}

	// Valid {SHA} auth + test staging cap wake/release
	d1 := []byte("0123456789") // fills 10-byte cap
	d1Sum := sha256.Sum256(d1)
	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/data/"+hex.EncodeToString(d1Sum[:]), bytes.NewReader(d1))
	req1.SetBasicAuth("bob", "secret2")
	resp, _ = http.DefaultClient.Do(req1)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first upload = %d, want 200", resp.StatusCode)
	}

	// Second upload blocks until staging releases, then succeeds.
	d2 := []byte("abcdefghij")
	d2Sum := sha256.Sum256(d2)
	go func() {
		time.Sleep(40 * time.Millisecond)
		sb.Release(10)
	}()
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/data/"+hex.EncodeToString(d2Sum[:]), bytes.NewReader(d2))
	req2.SetBasicAuth("bob", "secret2")
	resp, err = http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("blocked upload after release = %d, want 200", resp.StatusCode)
	}

	// Tiny metadata (<4MiB) bypasses full staging budget!
	snap := []byte("tiny-snapshot")
	snapSum := sha256.Sum256(snap)
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/snapshots/"+hex.EncodeToString(snapSum[:]), bytes.NewReader(snap))
	req3.SetBasicAuth("bob", "secret2")
	resp, _ = http.DefaultClient.Do(req3)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metadata bypass upload = %d, want 200", resp.StatusCode)
	}
}

func TestCacheManagerLRUEviction(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cm, err := NewCacheManager(st, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cm.diskCap = cm.nonCacheDiskBytes() + 200
	now := time.Now()
	for i, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(st.CachePath(name), bytes.Repeat([]byte("x"), 90), 0o600); err != nil {
			t.Fatal(err)
		}
		cm.Put(name, 90, now.Add(time.Duration(i)*time.Second))
	}
	// Total 270 > 200 -> oldest ("a") must be evicted, leaving "b" and "c" (180 <= 200).
	if _, err := os.Stat(st.CachePath("a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 'a' to be evicted, stat err=%v", err)
	}
	if cm.CacheBytes() != 180 {
		t.Fatalf("CacheBytes = %d, want 180", cm.CacheBytes())
	}
}

func TestCacheManagerNonCacheRefreshTTL(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cm, err := NewCacheManager(st, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cm.diskCap = cm.nonCacheDiskBytes() + 200
	now := time.Now()

	// First Put populates nonCacheBytes cache.
	if err := os.WriteFile(st.CachePath("a"), bytes.Repeat([]byte("x"), 90), 0o600); err != nil {
		t.Fatal(err)
	}
	cm.Put("a", 90, now)

	// Grow non-cache disk usage (tmp/) by 100B (leaving 100B headroom for cache); within TTL Put("b") uses O(1) fast path.
	if err := os.WriteFile(filepath.Join(st.TmpDir(), "growth.bin"), bytes.Repeat([]byte("y"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.CachePath("b"), bytes.Repeat([]byte("x"), 90), 0o600); err != nil {
		t.Fatal(err)
	}
	cm.Put("b", 90, now.Add(time.Second))
	if cm.CacheBytes() != 180 {
		t.Fatalf("expected O(1) fast path within TTL without eviction, CacheBytes = %d", cm.CacheBytes())
	}

	// Expire TTL -> EvictIfNeeded refreshes non-cache disk usage and evicts oldest entry ("a").
	cm.mu.Lock()
	cm.nonCacheUpdatedAt = time.Now().Add(-nonCacheRefreshInterval - time.Second)
	cm.mu.Unlock()
	cm.EvictIfNeeded()

	if _, err := os.Stat(st.CachePath("a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 'a' to be evicted after TTL refresh, stat err=%v", err)
	}
	if cm.CacheBytes() != 90 {
		t.Fatalf("CacheBytes after TTL refresh = %d, want 90", cm.CacheBytes())
	}

	// Releasing StagingBudget before cache.Put transfers bytes from staging/ to cache/ without double-counting.
	sb := NewStagingBudget(16<<20, 80)
	cm2, err := NewCacheManager(st, 0, sb)
	if err != nil {
		t.Fatal(err)
	}
	cm2.diskCap = cm2.nonCacheDiskBytes() + cm2.CacheBytes() + 80
	cm2.EvictIfNeeded()

	stagedPath := st.StagingPath("data-c.1")
	if err := os.WriteFile(stagedPath, bytes.Repeat([]byte("z"), 80), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stagedPath, st.CachePath("c")); err != nil {
		t.Fatal(err)
	}
	sb.Release(80)
	cm2.Put("c", 80, now.Add(2*time.Second))
	if cm2.CacheBytes() != 170 {
		t.Fatalf("staging->cache transfer falsely evicted cache entries: CacheBytes = %d, want 170", cm2.CacheBytes())
	}
}

func TestHandlerPostDataRequiresContentLength(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sb := NewStagingBudget(16<<20, 0)
	cm, err := NewCacheManager(st, 16<<20, sb)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(HandlerConfig{
		Store:       st,
		DataRemote:  newMemRemote(),
		Cache:       cm,
		Staging:     sb,
		Pins:        NewReaderPins(),
		MinFreeDisk: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Unknown-length (chunked) POST /data/* must fail with 411 Length Required.
	payload := []byte("chunked-data-pack")
	sum := sha256.Sum256(payload)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/data/"+hex.EncodeToString(sum[:]), io.NopCloser(bytes.NewReader(payload)))
	req.ContentLength = -1
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusLengthRequired {
		t.Fatalf("chunked POST /data status = %d, want 411", resp.StatusCode)
	}

	// Metadata uploads with unknown Content-Length remain permitted.
	snap := []byte("chunked-snapshot")
	snapSum := sha256.Sum256(snap)
	snapReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/snapshots/"+hex.EncodeToString(snapSum[:]), io.NopCloser(bytes.NewReader(snap)))
	snapReq.ContentLength = -1
	snapResp, err := http.DefaultClient.Do(snapReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("chunked POST /snapshots status = %d, want 200", snapResp.StatusCode)
	}
}

func TestHandlerPostEvictsCacheUnderStagingGrowth(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sb := NewStagingBudget(16<<20, 0)
	cm, err := NewCacheManager(st, 0, sb)
	if err != nil {
		t.Fatal(err)
	}
	baseNonCache := cm.nonCacheDiskBytes()
	cm.diskCap = baseNonCache + 200

	// Populate cache/ to full diskCap (two 100B entries).
	now := time.Now()
	for i, name := range []string{"pack1", "pack2"} {
		if err := os.WriteFile(st.CachePath(name), bytes.Repeat([]byte("c"), 100), 0o600); err != nil {
			t.Fatal(err)
		}
		cm.Put(name, 100, now.Add(time.Duration(i)*time.Second))
	}
	if cm.CacheBytes() != 200 {
		t.Fatalf("initial CacheBytes = %d, want 200", cm.CacheBytes())
	}

	h, err := NewHandler(HandlerConfig{
		Store:       st,
		DataRemote:  newMemRemote(),
		Cache:       cm,
		Staging:     sb,
		Pins:        NewReaderPins(),
		MinFreeDisk: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// POST a 100B data pack while no flusher is running: cache/ must evict oldest entry to stay <= diskCap.
	payload := bytes.Repeat([]byte("s"), 100)
	sum := sha256.Sum256(payload)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/data/"+hex.EncodeToString(sum[:]), bytes.NewReader(payload))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /data status = %d, want 200", resp.StatusCode)
	}
	if cm.CacheBytes() > 100 {
		t.Fatalf("expected cache eviction on staged growth, CacheBytes = %d, want <= 100", cm.CacheBytes())
	}

	// Uncapped StagingBudget (cap == 0) must still track Used() so CacheManager eviction works.
	uncapped := NewStagingBudget(0, 0)
	if err := uncapped.Reserve(context.Background(), 128, nil); err != nil {
		t.Fatalf("uncapped Reserve failed: %v", err)
	}
	if uncapped.Used() != 128 {
		t.Fatalf("uncapped StagingBudget.Used() = %d, want 128", uncapped.Used())
	}
	uncapped.Release(128)
	if uncapped.Used() != 0 {
		t.Fatalf("uncapped StagingBudget.Used() after release = %d, want 0", uncapped.Used())
	}
}

func TestHandlerGetReturns503OnRetryExhaustionForActiveObject(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	pins := NewReaderPins()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)
	h, err := NewHandler(HandlerConfig{
		Store:       st,
		DataRemote:  newMemRemote(),
		Cache:       cm,
		Staging:     sb,
		Pins:        pins,
		MinFreeDisk: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	ctx := context.Background()
	payload := []byte("transient-pin-contention")
	sum := sha256.Sum256(payload)
	name := hex.EncodeToString(sum[:])
	if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(payload)), sum, "data-"+name+".1", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false); err != nil {
		t.Fatal(err)
	}
	segID := st.NewSegmentID()
	if _, err := st.CommitFlushedSegment(ctx, segID, int64(48+len(payload)), 101, []store.FlushedItemPlacement{
		{Type: format.TypeData, Name: name, Gen: 1, StagingName: "data-" + name + ".1", PayloadOffset: 48},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate active DRAINING deletion blocking pins.Acquire across all retry attempts.
	if !pins.TryMarkDeleting(segID) {
		t.Fatal("TryMarkDeleting failed")
	}
	defer pins.UnmarkDeleting(segID)

	resp, err := http.Get(srv.URL + "/data/" + name)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET active object with blocked pins status = %d, want 503", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 503 response")
	}
}

func TestLoadHtpasswdFailFastValidation(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"empty", "# comment only\n\n"},
		{"malformed", "alice-no-colon\n"},
		{"empty_hash", "alice:\n"},
		{"unsupported_apr1", "alice:$apr1$xyz$hash\n"},
		{"invalid_sha", "alice:{SHA}not-20-bytes\n"},
		{"invalid_bcrypt", "alice:$2a$10$truncated\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "htpasswd")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadHtpasswd(p); err == nil {
				t.Fatalf("loadHtpasswd(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestHandlerCacheMaxPackSizeBoundary(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)

	// Negative CacheMaxPackSize or MinFreeDisk must fail fast.
	if _, err := NewHandler(HandlerConfig{
		Store: st, DataRemote: rem, Cache: cm, Staging: sb, Pins: NewReaderPins(), CacheMaxPackSize: -1,
	}); err == nil {
		t.Fatal("expected error for negative CacheMaxPackSize")
	}
	if _, err := NewHandler(HandlerConfig{
		Store: st, DataRemote: rem, Cache: cm, Staging: sb, Pins: NewReaderPins(), MinFreeDisk: -1,
	}); err == nil {
		t.Fatal("expected error for negative MinFreeDisk")
	}

	h, err := NewHandler(HandlerConfig{
		Store:            st,
		DataRemote:       rem,
		Cache:            cm,
		Staging:          sb,
		Pins:             NewReaderPins(),
		MinFreeDisk:      1024,
		CacheMaxPackSize: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	ctx := context.Background()
	small := bytes.Repeat([]byte("S"), 64)
	large := bytes.Repeat([]byte("L"), 65)
	for _, payload := range [][]byte{small, large} {
		sum := sha256.Sum256(payload)
		name := hex.EncodeToString(sum[:])
		if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name, int64(len(payload)), sum, "data-"+name+".1", 100); err != nil {
			t.Fatal(err)
		}
		batch, _ := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
		segID := st.NewSegmentID()
		segBuf := append(make([]byte, 48), payload...)
		_ = rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segBuf)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(segBuf)), nil
		})
		if _, err := st.CommitFlushedSegment(ctx, segID, int64(len(segBuf)), 101, []store.FlushedItemPlacement{
			{Type: format.TypeData, Name: name, Gen: batch[0].Gen, StagingName: batch[0].StagingName, PayloadOffset: 48},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Small pack (== CacheMaxPackSize) populates cache/.
	smallSum := sha256.Sum256(small)
	smallName := hex.EncodeToString(smallSum[:])
	resp, err := http.Get(srv.URL + "/data/" + smallName)
	if err != nil {
		t.Fatal(err)
	}
	gotSmall, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotSmall, small) {
		t.Fatalf("small GET = (%d, len=%d)", resp.StatusCode, len(gotSmall))
	}
	if _, err := os.Stat(st.CachePath(smallName)); err != nil {
		t.Fatalf("expected pack == CacheMaxPackSize to be cached: %v", err)
	}

	// Large pack (> CacheMaxPackSize) passes through without populating cache/.
	largeSum := sha256.Sum256(large)
	largeName := hex.EncodeToString(largeSum[:])
	resp, err = http.Get(srv.URL + "/data/" + largeName)
	if err != nil {
		t.Fatal(err)
	}
	gotLarge, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotLarge, large) {
		t.Fatalf("large GET = (%d, len=%d)", resp.StatusCode, len(gotLarge))
	}
	if _, err := os.Stat(st.CachePath(largeName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pack > CacheMaxPackSize to bypass cache/, stat err=%v", err)
	}
}

func TestHandlerMultiRepoRoutingAndPrivateRepos(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := newMemRemote()
	sb := NewStagingBudget(16<<20, 0)
	cm, _ := NewCacheManager(st, 16<<20, sb)

	// PrivateRepos without HtpasswdPath must fail fast.
	if _, err := NewHandler(HandlerConfig{
		Store: st, DataRemote: rem, Cache: cm, Staging: sb, Pins: NewReaderPins(), PrivateRepos: true,
	}); err == nil {
		t.Fatal("expected NewHandler to reject PrivateRepos without HtpasswdPath")
	}

	shaHash := func(pw string) string {
		sum := sha1.Sum([]byte(pw))
		return "{SHA}" + base64.StdEncoding.EncodeToString(sum[:])
	}
	htPath := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(htPath, []byte("alice:"+shaHash("alice-pw")+"\nbob:"+shaHash("bob-pw")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := NewHandler(HandlerConfig{
		Store:        st,
		DataRemote:   rem,
		Cache:        cm,
		Staging:      sb,
		Pins:         NewReaderPins(),
		HtpasswdPath: htPath,
		PrivateRepos: true,
		MinFreeDisk:  1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	doReq := func(method, urlPath, user, pass string, body []byte) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, srv.URL+urlPath, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Root repo and cross-user repos are forbidden under --private-repos.
	resp := doReq(http.MethodPost, "/?create=true", "alice", "alice-pw", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("root create under private-repos = %d, want 403", resp.StatusCode)
	}
	resp = doReq(http.MethodPost, "/bob/nas/?create=true", "alice", "alice-pw", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice creating bob/nas = %d, want 403", resp.StatusCode)
	}

	// Uninitialized named repo returns 404 before create=true.
	resp = doReq(http.MethodGet, "/alice/laptop/config", "alice", "alice-pw", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("uninitialized repo GET config = %d, want 404", resp.StatusCode)
	}

	// Initialize alice/laptop and bob/nas with distinct configs and identical lock hash.
	for _, tc := range []struct {
		user, pass, repo, cfg string
	}{
		{"alice", "alice-pw", "alice/laptop", `{"id":"alice-laptop"}`},
		{"bob", "bob-pw", "bob/nas", `{"id":"bob-nas"}`},
	} {
		resp = doReq(http.MethodPost, "/"+tc.repo+"/?create=true", tc.user, tc.pass, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s = %d, want 200", tc.repo, resp.StatusCode)
		}
		resp = doReq(http.MethodPost, "/"+tc.repo+"/config", tc.user, tc.pass, []byte(tc.cfg))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s/config = %d, want 200", tc.repo, resp.StatusCode)
		}
		lockPayload := []byte("shared-lock-body")
		lockSum := sha256.Sum256(lockPayload)
		lockName := hex.EncodeToString(lockSum[:])
		resp = doReq(http.MethodPost, "/"+tc.repo+"/locks/"+lockName, tc.user, tc.pass, lockPayload)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s/locks = %d, want 200", tc.repo, resp.StatusCode)
		}
	}

	// Bob cannot read Alice's config; Alice reads her own.
	resp = doReq(http.MethodGet, "/alice/laptop/config", "bob", "bob-pw", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob reading alice/laptop/config = %d, want 403", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, "/alice/laptop/config", "alice", "alice-pw", nil)
	gotAliceCfg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotAliceCfg) != `{"id":"alice-laptop"}` {
		t.Fatalf("alice reading own config = (%d, %q)", resp.StatusCode, gotAliceCfg)
	}

	// Malformed / excessive-depth routes return 404.
	for _, badPath := range []string{"/alice/data", "/alice/laptop/extra/config", "/alice/laptop/data/not-hex"} {
		resp = doReq(http.MethodGet, badPath, "alice", "alice-pw", nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", badPath, resp.StatusCode)
		}
	}
}

func TestSlowConfigHydrationDoesNotClobberNewerConfig(t *testing.T) {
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
	h, err := NewHandler(HandlerConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
		Pins:       pins,
		Flusher:    fl,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Upload and flush config v1, then remove meta/config so GET must hydrate from remote.
	c1 := []byte(`{"id":"config-v1"}`)
	c2 := []byte(`{"id":"config-v2"}`)
	stageTestObject(t, st, sb, format.TypeConfig, c1)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	metaPath := st.MetaPath("", format.TypeConfig, sha256.Sum256(c1))
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}

	// Start slow GET /config (v1) that pauses inside GetRange.
	getDone := make(chan error, 1)
	go func() {
		resp, gerr := http.Get(srv.URL + "/config")
		if gerr != nil {
			getDone <- gerr
			return
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		getDone <- nil
	}()
	<-rem.entered

	// Concurrently DELETE /config, POST /config (v2), and flush v2 to remote.
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/config", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()

	postResp, err := http.Post(srv.URL+"/config", "application/octet-stream", bytes.NewReader(c2))
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /config v2 = %d, want 200", postResp.StatusCode)
	}
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}

	// Unblock slow v1 hydration and verify meta/config + subsequent GET still serve v2.
	close(rem.release)
	if err := <-getDone; err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.URL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, c2) {
		t.Fatalf("GET /config after slow v1 hydration = %q, want %q", got, c2)
	}
}

func TestHandlerReturns503OnRemoteReadOutage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rem := &trackingEnsureRemote{fullMemRemote: newFullMemRemote()}
	sb := NewStagingBudget(64<<20, 0)
	cm, _ := NewCacheManager(st, 64<<20, sb)
	pins := NewReaderPins()
	fl, _ := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
	var logs bytes.Buffer
	h, err := NewHandler(HandlerConfig{
		Store:      st,
		DataRemote: rem,
		Cache:      cm,
		Staging:    sb,
		Pins:       pins,
		Flusher:    fl,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	pack := bytes.Repeat([]byte("P"), 128)
	packName := stageTestObject(t, st, sb, format.TypeData, pack)
	if err := fl.FlushAndPublish(ctx); err != nil {
		t.Fatal(err)
	}
	// Evict local cache copy so GET must read from dataRemote, then fail dataRemote.
	_ = os.Remove(st.CachePath(packName))
	rem.failGet.Store(true)

	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/data/"+packName, nil))
	if resp.Code != http.StatusServiceUnavailable || resp.Header().Get("Retry-After") == "" {
		t.Fatalf("GET cold pack during remote outage = (%d, Retry-After=%q), want 503 with Retry-After", resp.Code, resp.Header().Get("Retry-After"))
	}

	// The response carries only the status text; the cause is one log record with the request's context.
	logged := logs.String()
	for _, want := range []string{"level=WARN", `msg="request failed"`, `operation="cache data pack"`, "method=GET", "request_path=/data/" + packName, "status=503", "error="} {
		if !strings.Contains(logged, want) {
			t.Errorf("log record does not contain %q:\n%s", want, logged)
		}
	}
	if strings.Count(logged, "\n") != 1 {
		t.Errorf("logged %d records, want exactly one:\n%s", strings.Count(logged, "\n"), logged)
	}
}

func TestHandlerDeleteStagedDataTombstoneUndeleteAndRePost(t *testing.T) {
	h, st, _, sb, _, _, fl := newTestHandler(t, 64<<20, 64<<20, "")
	srv := httptest.NewServer(h)
	defer srv.Close()

	ctx := context.Background()
	pack := []byte("UNFLUSHED_STAGED_DATA_PACK")
	sum := sha256.Sum256(pack)
	name := hex.EncodeToString(sum[:])

	resp, err := http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /data = %d, want 200", resp.StatusCode)
	}
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("initial staging budget = %d, want %d", sb.Used(), len(pack))
	}

	recBefore, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, name)
	if err != nil || !ok || recBefore.SyncState != "STAGED" || recBefore.StagingName == "" {
		t.Fatalf("staged record = %+v ok=%v err=%v", recBefore, ok, err)
	}
	origStagingPath := st.StagingPath(recBefore.StagingName)

	// DELETE on unflushed STAGED data marks TOMBSTONED, keeps staging file + budget, and marks meta dirty.
	dirtyBefore := fl.dirty.Load()
	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+name, nil)
	resp, err = http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE STAGED data = %d, want 200", resp.StatusCode)
	}
	if fl.dirty.Load() <= dirtyBefore {
		t.Fatal("expected flusher.MarkMetaDirty() on DELETE of STAGED data")
	}
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging budget after DELETE = %d, want %d", sb.Used(), len(pack))
	}
	if _, err := os.Stat(origStagingPath); err != nil {
		t.Fatalf("expected staging file retained while tombstoned: %v", err)
	}

	// GET, HEAD, and LIST must hide the tombstoned pack; repeat DELETE must be an idempotent 200.
	resp, err = http.Get(srv.URL + "/data/" + name)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET tombstoned STAGED data = %d, want 404", resp.StatusCode)
	}
	resp, err = http.Head(srv.URL + "/data/" + name)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD tombstoned STAGED data = %d, want 404", resp.StatusCode)
	}
	reqList, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/", nil)
	reqList.Header.Set("Accept", "application/vnd.x.restic.rest.v2")
	resp, err = http.DefaultClient.Do(reqList)
	if err != nil {
		t.Fatal(err)
	}
	var listed []store.ListItem
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode LIST /data/ after DELETE: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(listed) != 0 {
		t.Fatalf("LIST /data/ after DELETE = (%d, %+v), want (200, [])", resp.StatusCode, listed)
	}
	reqDel2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+name, nil)
	resp, err = http.DefaultClient.Do(reqDel2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat DELETE STAGED data = %d, want 200", resp.StatusCode)
	}

	// Undelete revives the unflushed STAGED pack; LIST and GET serve it from staging/.
	revived, err := st.Undelete(ctx, nil, 0, []format.ObjectType{format.TypeData})
	if err != nil || revived != 1 {
		t.Fatalf("Undelete STAGED data = %d, err=%v", revived, err)
	}
	reqList2, _ := http.NewRequest(http.MethodGet, srv.URL+"/data/", nil)
	reqList2.Header.Set("Accept", "application/vnd.x.restic.rest.v2")
	resp, err = http.DefaultClient.Do(reqList2)
	if err != nil {
		t.Fatal(err)
	}
	listed = nil
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode LIST /data/ after Undelete: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(listed) != 1 || listed[0].Name != name || listed[0].Size != int64(len(pack)) {
		t.Fatalf("LIST /data/ after Undelete = (%d, %+v), want [(%s, %d)]", resp.StatusCode, listed, name, len(pack))
	}
	resp, err = http.Get(srv.URL + "/data/" + name)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, pack) {
		t.Fatalf("GET revived STAGED data = (%d, %q), want (200, %q)", resp.StatusCode, got, pack)
	}
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging budget after undelete = %d, want %d", sb.Used(), len(pack))
	}

	// DELETE again, then re-POST while STAGED & TOMBSTONED: old staging file and budget must be released.
	reqDel3, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+name, nil)
	resp, err = http.DefaultClient.Do(reqDel3)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second DELETE = %d, want 200", resp.StatusCode)
	}
	resp, err = http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-POST tombstoned STAGED data = %d, want 200", resp.StatusCode)
	}
	if sb.Used() != int64(len(pack)) {
		t.Fatalf("staging budget leaked after re-POST: used=%d, want %d", sb.Used(), len(pack))
	}
	if _, err := os.Stat(origStagingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected superseded staging file %s removed, stat err=%v", origStagingPath, err)
	}
}

func TestHandlerDeleteStagedDataFlushAndCompactorReleaseBudget(t *testing.T) {
	t.Run("flush_releases_budget_and_undelete_reads_remote", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rem := newFullMemRemote()
		sb := NewStagingBudget(64<<20, 0)
		cm, err := NewCacheManager(st, 64<<20, sb)
		if err != nil {
			t.Fatal(err)
		}
		pins := NewReaderPins()
		fl, err := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
		if err != nil {
			t.Fatal(err)
		}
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
		srv := httptest.NewServer(h)
		defer srv.Close()

		pack := []byte("FLUSHED_TOMBSTONED_STAGED_PACK")
		sum := sha256.Sum256(pack)
		name := hex.EncodeToString(sum[:])

		resp, err := http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /data = %d, want 200", resp.StatusCode)
		}
		recBefore, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, name)
		if err != nil || !ok {
			t.Fatalf("LookupActiveObject = %+v ok=%v err=%v", recBefore, ok, err)
		}
		stagingPath := st.StagingPath(recBefore.StagingName)

		reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+name, nil)
		resp, err = http.DefaultClient.Do(reqDel)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("DELETE /data = %d, want 200", resp.StatusCode)
		}
		if sb.Used() != int64(len(pack)) {
			t.Fatalf("staging budget before flush = %d, want %d", sb.Used(), len(pack))
		}

		// Flushing promotes the tombstoned pack to REMOTE, unlinks staging/, skips cache/, and releases StagingBudget.
		if err := fl.FlushAndPublish(ctx); err != nil {
			t.Fatalf("FlushAndPublish failed: %v", err)
		}
		if sb.Used() != 0 {
			t.Fatalf("staging budget after flush = %d, want 0", sb.Used())
		}
		if _, err := os.Stat(stagingPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected staging file removed after flush, stat err=%v", err)
		}
		if _, err := os.Stat(st.CachePath(name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected tombstoned pack not cached, stat err=%v", err)
		}
		recRemote, ok, err := st.LookupObjectAnyState(ctx, "", format.TypeData, name)
		if err != nil || !ok || recRemote.LiveState != "TOMBSTONED" || recRemote.SyncState != "REMOTE" || recRemote.SegID == "" {
			t.Fatalf("flushed tombstoned record = %+v ok=%v err=%v", recRemote, ok, err)
		}

		// Undelete revives the REMOTE tombstoned pack and GET serves it from remote.
		revived, err := st.Undelete(ctx, nil, 0, []format.ObjectType{format.TypeData})
		if err != nil || revived != 1 {
			t.Fatalf("Undelete flushed tombstoned pack = %d, err=%v", revived, err)
		}
		resp, err = http.Get(srv.URL + "/data/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, pack) {
			t.Fatalf("GET revived remote pack = (%d, %q), want (200, %q)", resp.StatusCode, got, pack)
		}
	})

	t.Run("compactor_purges_expired_staged_tombstone_and_releases_budget", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rem := newFullMemRemote()
		sb := NewStagingBudget(64<<20, 0)
		cm, err := NewCacheManager(st, 64<<20, sb)
		if err != nil {
			t.Fatal(err)
		}
		pins := NewReaderPins()
		fl, err := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
		if err != nil {
			t.Fatal(err)
		}
		comp, err := NewCompactor(CompactorConfig{
			Store:          st,
			DataRemote:     rem,
			Flusher:        fl,
			Pins:           pins,
			Staging:        sb,
			TombstoneGrace: 60 * time.Second,
			MinFreeDisk:    1024,
		})
		if err != nil {
			t.Fatal(err)
		}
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
		srv := httptest.NewServer(h)
		defer srv.Close()

		pack := []byte("EXPIRED_UNFLUSHED_TOMBSTONED_PACK")
		sum := sha256.Sum256(pack)
		name := hex.EncodeToString(sum[:])

		resp, err := http.Post(srv.URL+"/data/"+name, "application/octet-stream", bytes.NewReader(pack))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /data = %d, want 200", resp.StatusCode)
		}
		recBefore, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, name)
		if err != nil || !ok {
			t.Fatalf("LookupActiveObject = %+v ok=%v err=%v", recBefore, ok, err)
		}
		stagingPath := st.StagingPath(recBefore.StagingName)

		// Tombstone past --tombstone-grace without flushing.
		delRes, err := st.DeleteObject(ctx, "", format.TypeData, name, time.Now().Add(-120*time.Second).Unix())
		if err != nil || delRes.Outcome != store.DeleteTombstoned {
			t.Fatalf("DeleteObject = %+v err=%v", delRes, err)
		}
		if sb.Used() != int64(len(pack)) {
			t.Fatalf("staging budget before compact = %d, want %d", sb.Used(), len(pack))
		}

		report, err := comp.CompactOnceReport(ctx)
		if err != nil {
			t.Fatalf("CompactOnceReport failed: %v", err)
		}
		if report.TombstonesPurged != 1 {
			t.Fatalf("TombstonesPurged = %d, want 1", report.TombstonesPurged)
		}
		if sb.Used() != 0 {
			t.Fatalf("staging budget after compact = %d, want 0", sb.Used())
		}
		if _, err := os.Stat(stagingPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected expired staged file removed by compactor, stat err=%v", err)
		}
		if _, ok, err := st.LookupObjectAnyState(ctx, "", format.TypeData, name); err != nil || ok {
			t.Fatalf("expected expired staged row purged, ok=%v err=%v", ok, err)
		}
	})

	t.Run("startup_recover_preserves_staged_tombstone_and_cleans_committed_tombstone", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		rem := newFullMemRemote()
		sb := NewStagingBudget(64<<20, 0)
		cm, err := NewCacheManager(st, 64<<20, sb)
		if err != nil {
			t.Fatal(err)
		}
		pins := NewReaderPins()
		fl, err := NewFlusher(FlusherConfig{Store: st, DataRemote: rem, Cache: cm, Staging: sb})
		if err != nil {
			t.Fatal(err)
		}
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
		srv := httptest.NewServer(h)
		defer srv.Close()

		// Pack 1: STAGED + TOMBSTONED across restart -> staging file and StagingBudget must survive StartupRecover.
		pack1 := []byte("RESTART_SURVIVING_TOMBSTONED_STAGED_PACK")
		sum1 := sha256.Sum256(pack1)
		name1 := hex.EncodeToString(sum1[:])
		resp, err := http.Post(srv.URL+"/data/"+name1, "application/octet-stream", bytes.NewReader(pack1))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST pack1 = %d, want 200", resp.StatusCode)
		}
		rec1, ok, err := st.LookupActiveObject(ctx, "", format.TypeData, name1)
		if err != nil || !ok {
			t.Fatalf("LookupActiveObject pack1 = %+v ok=%v err=%v", rec1, ok, err)
		}
		stagingPath1 := st.StagingPath(rec1.StagingName)

		reqDel1, _ := http.NewRequest(http.MethodDelete, srv.URL+"/data/"+name1, nil)
		resp, err = http.DefaultClient.Do(reqDel1)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("DELETE pack1 = %d, want 200", resp.StatusCode)
		}

		// Pack 2: TOMBSTONED + committed to REMOTE, but process crashed before unlinking staging/.
		pack2 := []byte("CRASH_AFTER_COMMIT_TOMBSTONED_PACK")
		sum2 := sha256.Sum256(pack2)
		name2 := hex.EncodeToString(sum2[:])
		stagingName2 := "data-" + name2 + "." + format.NewULID()
		stagingPath2 := st.StagingPath(stagingName2)
		if err := os.WriteFile(stagingPath2, pack2, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertStagedObject(ctx, "", format.TypeData, name2, int64(len(pack2)), sum2, stagingName2, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DeleteObject(ctx, "", format.TypeData, name2, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		batch, err := st.ClaimStagedBatch(ctx, 0, 1<<20, false)
		if err != nil {
			t.Fatal(err)
		}
		var rec2Gen int64
		for _, b := range batch {
			if b.Name == name2 {
				rec2Gen = b.Gen
			}
		}
		if rec2Gen == 0 {
			t.Fatalf("expected pack2 in claimed batch: %+v", batch)
		}
		segID := format.NewULID()
		segPayload := append(make([]byte, 48), pack2...)
		if err := rem.Put(ctx, "/segments/"+segID+".seg", int64(len(segPayload)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(segPayload)), nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CommitFlushedSegment(ctx, segID, int64(len(segPayload)), time.Now().Unix(), []store.FlushedItemPlacement{
			{Type: format.TypeData, Name: name2, Gen: rec2Gen, StagingName: stagingName2, PayloadOffset: 48},
		}); err != nil {
			t.Fatal(err)
		}
		// Leave pack1 in FLUSHING as well to verify StartupRecover reverts it back to STAGED + TOMBSTONED.

		// Simulate restart with fresh StagingBudget(0) and CacheManager.
		sbRestart := NewStagingBudget(64<<20, 0)
		cmRestart, err := NewCacheManager(st, 64<<20, sbRestart)
		if err != nil {
			t.Fatal(err)
		}
		if err := StartupRecover(ctx, st, rem, rem, cmRestart, sbRestart, nil); err != nil {
			t.Fatalf("StartupRecover failed: %v", err)
		}

		// Pack 1 must stay STAGED + TOMBSTONED with its staging file and budget restored.
		if sbRestart.Used() != int64(len(pack1)) {
			t.Fatalf("restored staging budget = %d, want %d", sbRestart.Used(), len(pack1))
		}
		if _, err := os.Stat(stagingPath1); err != nil {
			t.Fatalf("expected tombstoned STAGED file preserved across restart: %v", err)
		}
		if _, err := os.Stat(st.CachePath(name1)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected tombstoned STAGED pack not cached, stat err=%v", err)
		}

		// Pack 2's orphaned staging file must be deleted and NOT promoted to cache/.
		if _, err := os.Stat(stagingPath2); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected committed tombstoned staging file cleaned on restart, stat err=%v", err)
		}
		if _, err := os.Stat(st.CachePath(name2)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected committed tombstoned pack NOT promoted to cache, stat err=%v", err)
		}

		// After restart, Undelete revives pack1 and GET serves it directly from staging/.
		revived, err := st.Undelete(ctx, nil, 0, []format.ObjectType{format.TypeData})
		if err != nil || revived != 2 {
			t.Fatalf("Undelete after restart = %d, err=%v (want 2)", revived, err)
		}
		resp, err = http.Get(srv.URL + "/data/" + name1)
		if err != nil {
			t.Fatal(err)
		}
		got1, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got1, pack1) {
			t.Fatalf("GET revived pack1 after restart = (%d, %q), want (200, %q)", resp.StatusCode, got1, pack1)
		}
	})
}
