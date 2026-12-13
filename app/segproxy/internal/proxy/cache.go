package proxy

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/MagicNeko-Project/segproxy/internal/store"
)

const (
	ioBufferSize            = 64 * 1024
	minFreeDiskBytes        = 512 << 20 // 512 MiB
	chtimesThrottle         = time.Hour
	stagingWaitInterval     = 30 * time.Second
	nonCacheRefreshInterval = 10 * time.Second
	nonCacheEvictRefreshMin = 1 * time.Second
)

var (
	// ErrStagingFull indicates the staging byte cap could not be satisfied before wait timeout.
	ErrStagingFull = errors.New("staging capacity reached")
	// ErrInsufficientDisk indicates host free filesystem space dropped below minimum headroom.
	ErrInsufficientDisk = errors.New("insufficient free filesystem space")
)

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, ioBufferSize)
		return &b
	},
}

func getIOBuf() *[]byte {
	return bufPool.Get().(*[]byte)
}

func putIOBuf(b *[]byte) {
	if b != nil {
		bufPool.Put(b)
	}
}

// FlusherTrigger decouples HTTP ingestion backpressure from background segment flushing.
type FlusherTrigger interface {
	Trigger()
	TriggerPressure()
	FlushAndPublish(ctx context.Context) error
	FlushAndPublishBestEffort(ctx context.Context) error
	MarkMetaDirty()
}

// ReaderPins tracks active remote segment reads so DRAINING segments are never deleted mid-read.
type ReaderPins struct {
	mu       sync.Mutex
	counts   map[string]int
	deleting map[string]bool
}

func NewReaderPins() *ReaderPins {
	return &ReaderPins{
		counts:   make(map[string]int),
		deleting: make(map[string]bool),
	}
}

// Acquire increments the active reader count for segID unless deletion has started.
func (p *ReaderPins) Acquire(segID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deleting[segID] {
		return false
	}
	p.counts[segID]++
	return true
}

// Release decrements the active reader count for segID.
func (p *ReaderPins) Release(segID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.counts[segID]
	if n <= 1 {
		delete(p.counts, segID)
		return
	}
	p.counts[segID] = n - 1
}

// TryMarkDeleting atomically marks segID as deleting if active reader count is zero.
func (p *ReaderPins) TryMarkDeleting(segID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts[segID] > 0 {
		return false
	}
	p.deleting[segID] = true
	return true
}

// UnmarkDeleting clears the deleting marker if remote deletion failed or completed.
func (p *ReaderPins) UnmarkDeleting(segID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.deleting, segID)
}

// StagingBudget enforces backpressure on staged+flushing data packs without starving metadata commits.
type StagingBudget struct {
	mu     sync.Mutex
	cap    int64
	used   int64
	notify chan struct{}
}

func NewStagingBudget(capBytes int64, initialUsed int64) *StagingBudget {
	return &StagingBudget{
		cap:    capBytes,
		used:   initialUsed,
		notify: make(chan struct{}),
	}
}

func (b *StagingBudget) SetUsed(n int64) {
	b.mu.Lock()
	b.used = max(0, n)
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
}

func (b *StagingBudget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

func (b *StagingBudget) Cap() int64 {
	return b.cap
}

// Reserve blocks until n bytes fit within staging cap (triggering flusher), or returns ErrStagingFull/ctx.Err().
func (b *StagingBudget) Reserve(ctx context.Context, n int64, trigger FlusherTrigger) error {
	if n <= 0 {
		return nil
	}
	if b.cap <= 0 {
		b.mu.Lock()
		b.used += n
		b.mu.Unlock()
		return nil
	}

	deadline := time.NewTimer(stagingWaitInterval)
	defer deadline.Stop()

	for {
		b.mu.Lock()
		// Allow a single oversized object when staging is otherwise empty.
		if b.used+n <= b.cap || b.used == 0 {
			b.used += n
			b.mu.Unlock()
			return nil
		}
		ch := b.notify
		b.mu.Unlock()

		if trigger != nil {
			trigger.TriggerPressure()
		}

		select {
		case <-ch:
		case <-deadline.C:
			return ErrStagingFull
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Release frees n reserved bytes and wakes waiting uploaders.
func (b *StagingBudget) Release(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
}

type cacheEntry struct {
	name        string
	size        int64
	lastAccess  time.Time
	lastChtimes time.Time
}

// CacheManager maintains an in-memory LRU over <data-dir>/cache/ and enforces diskCap.
type CacheManager struct {
	mu                sync.Mutex
	nonCacheScanMu    sync.Mutex
	store             *store.Store
	staging           *StagingBudget
	diskCap           int64
	lru               *list.List
	entries           map[string]*list.Element
	pins              map[string]int
	evictPending      bool
	bytes             int64
	nonCacheBytes     int64
	nonCacheUpdatedAt time.Time
}

func NewCacheManager(st *store.Store, diskCapBytes int64, staging *StagingBudget) (*CacheManager, error) {
	m := &CacheManager{
		store:   st,
		staging: staging,
		diskCap: diskCapBytes,
		lru:     list.New(),
		entries: make(map[string]*list.Element),
		pins:    make(map[string]int),
	}
	if err := m.RebuildFromDisk(); err != nil {
		return nil, err
	}
	return m, nil
}

// RebuildFromDisk scans cache/ via ReadDir and populates LRU ordered oldest -> newest by ModTime.
func (m *CacheManager) RebuildFromDisk() error {
	dirEntries, err := os.ReadDir(m.store.CacheDir())
	if err != nil {
		return fmt.Errorf("read cache dir: %w", err)
	}

	type diskItem struct {
		name  string
		size  int64
		mtime time.Time
	}
	items := make([]diskItem, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.IsDir() || strings.HasPrefix(de.Name(), ".tmp-") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		items = append(items, diskItem{
			name:  de.Name(),
			size:  info.Size(),
			mtime: info.ModTime(),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].mtime.Before(items[j].mtime)
	})

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lru.Init()
	m.entries = make(map[string]*list.Element, len(items))
	m.bytes = 0
	m.nonCacheUpdatedAt = time.Time{}
	for _, it := range items {
		elem := m.lru.PushBack(&cacheEntry{
			name:        it.name,
			size:        it.size,
			lastAccess:  it.mtime,
			lastChtimes: it.mtime,
		})
		m.entries[it.name] = elem
		m.bytes += it.size
	}
	return nil
}

// Touch updates LRU recency for name and throttles os.Chtimes to once per hour.
func (m *CacheManager) Touch(name string, now time.Time) {
	var needChtimes bool
	m.mu.Lock()
	if elem, ok := m.entries[name]; ok {
		ent := elem.Value.(*cacheEntry)
		ent.lastAccess = now
		m.lru.MoveToBack(elem)
		if now.Sub(ent.lastChtimes) >= chtimesThrottle {
			ent.lastChtimes = now
			needChtimes = true
		}
	}
	m.mu.Unlock()

	if needChtimes {
		_ = os.Chtimes(m.store.CachePath(name), now, now)
	}
}

// Put registers or refreshes a complete cached data pack and evicts oldest entries if total disk exceeds diskCap.
func (m *CacheManager) Put(name string, size int64, now time.Time) {
	m.mu.Lock()
	if elem, ok := m.entries[name]; ok {
		ent := elem.Value.(*cacheEntry)
		m.bytes -= ent.size
		ent.size = size
		ent.lastAccess = now
		ent.lastChtimes = now
		m.bytes += size
		m.lru.MoveToBack(elem)
	} else {
		elem := m.lru.PushBack(&cacheEntry{
			name:        name,
			size:        size,
			lastAccess:  now,
			lastChtimes: now,
		})
		m.entries[name] = elem
		m.bytes += size
	}
	m.mu.Unlock()

	m.EvictIfNeeded()
}

// CacheBytes returns current tracked bytes in cache/.
func (m *CacheManager) CacheBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytes
}

// Pin protects a cache entry from LRU eviction while a caller opens or populates it.
func (m *CacheManager) Pin(name string) {
	m.mu.Lock()
	m.pins[name]++
	m.mu.Unlock()
}

// Unpin releases a cache entry pin and triggers deferred eviction if needed.
func (m *CacheManager) Unpin(name string) {
	m.mu.Lock()
	if n := m.pins[name]; n <= 1 {
		delete(m.pins, name)
	} else {
		m.pins[name] = n - 1
	}
	shouldEvict := m.evictPending
	m.mu.Unlock()

	if shouldEvict {
		m.EvictIfNeeded()
	}
}

func (m *CacheManager) stagingBytes() int64 {
	if m.staging == nil {
		return 0
	}
	return m.staging.Used()
}

// EvictIfNeeded shrinks cache/ LRU until total managed disk usage is <= diskCap.
func (m *CacheManager) EvictIfNeeded() {
	if m.diskCap <= 0 {
		return
	}

	stagingBytes := m.stagingBytes()
	now := time.Now()
	m.mu.Lock()
	if !m.needsNonCacheRefreshLocked(now, stagingBytes) {
		m.evictLocked(m.nonCacheBytes, stagingBytes)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	m.nonCacheScanMu.Lock()
	defer m.nonCacheScanMu.Unlock()

	stagingBytes = m.stagingBytes()
	now = time.Now()
	m.mu.Lock()
	if !m.needsNonCacheRefreshLocked(now, stagingBytes) {
		m.evictLocked(m.nonCacheBytes, stagingBytes)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	nonCache := m.nonCacheDiskBytes()
	scannedAt := time.Now()
	stagingBytes = m.stagingBytes()

	m.mu.Lock()
	m.nonCacheBytes = nonCache
	m.nonCacheUpdatedAt = scannedAt
	m.evictLocked(nonCache, stagingBytes)
	m.mu.Unlock()
}

func (m *CacheManager) needsNonCacheRefreshLocked(now time.Time, stagingBytes int64) bool {
	if m.nonCacheUpdatedAt.IsZero() {
		return true
	}
	age := now.Sub(m.nonCacheUpdatedAt)
	if m.nonCacheBytes+stagingBytes+m.bytes > m.diskCap {
		return age >= nonCacheEvictRefreshMin
	}
	return age >= nonCacheRefreshInterval
}

func (m *CacheManager) evictLocked(nonCache int64, stagingBytes int64) {
	m.evictPending = false
	for m.lru.Len() > 0 && nonCache+stagingBytes+m.bytes > m.diskCap {
		var victim *list.Element
		for el := m.lru.Front(); el != nil; el = el.Next() {
			ent := el.Value.(*cacheEntry)
			if m.pins[ent.name] == 0 {
				victim = el
				break
			}
		}
		if victim == nil {
			m.evictPending = true
			return
		}
		ent := victim.Value.(*cacheEntry)
		m.lru.Remove(victim)
		delete(m.entries, ent.name)
		m.bytes -= ent.size
		_ = os.Remove(m.store.CachePath(ent.name))
	}
}

func (m *CacheManager) nonCacheDiskBytes() int64 {
	var total int64
	for _, p := range []string{
		m.store.DBPath(),
		m.store.DBPath() + "-wal",
		m.store.DBPath() + "-shm",
	} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	dirs := []string{
		filepath.Join(m.store.DataDir(), "meta"),
		m.store.TmpDir(),
	}
	if m.staging == nil {
		dirs = append(dirs, m.store.StagingDir())
	}
	for _, dir := range dirs {
		total += dirFileBytes(dir)
	}
	return total
}

func dirFileBytes(root string) int64 {
	var sum int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			sum += info.Size()
		}
		return nil
	})
	return sum
}

// CheckFreeDisk verifies dataDir filesystem has at least minFreeBytes available to unprivileged users.
func CheckFreeDisk(dataDir string, minFreeBytes int64) error {
	if minFreeBytes <= 0 {
		return nil
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dataDir, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", dataDir, err)
	}
	avail := uint64(st.Bavail) * uint64(st.Bsize)
	if avail < uint64(minFreeBytes) {
		return fmt.Errorf("%w: %d bytes available < %d required", ErrInsufficientDisk, avail, minFreeBytes)
	}
	return nil
}
