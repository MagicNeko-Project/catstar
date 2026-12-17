package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

const (
	schemaVersionValue = "1"
	MetaKeySize        = 32
	maxSnapshotBytes   = 2 << 30 // 2 GiB decompression bomb guard

	bumpMetaDirtySQL = `INSERT INTO kv(key, value) VALUES('meta_dirty', '1') ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`
)

// ErrKeyRequired indicates an encrypted snapshot cannot be decoded without a 32-byte key.
var ErrKeyRequired = errors.New("catalog backup is encrypted and no key was given")

// ErrUnencryptedSnapshot indicates a plaintext snapshot was encountered while a meta key is configured.
var ErrUnencryptedSnapshot = errors.New("catalog backup is not encrypted although a key was given")

// ErrRepoNotFound indicates the target repository does not exist in active state.
var ErrRepoNotFound = errors.New("repository not found")

// ErrNoCatalog indicates a directory that holds no catalog and so is not a data directory.
var ErrNoCatalog = errors.New("no catalog found")

// ErrDataDirLocked indicates another process holds the data directory lock.
var ErrDataDirLocked = errors.New("data directory is in use")

// FileLock holds an exclusive advisory flock(2) on <data-dir>/proxy.lock.
type FileLock struct {
	file *os.File
}

func flockFile(f *os.File, how int) error {
	rawConn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var flockErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		for {
			flockErr = unix.Flock(int(fd), how)
			if !errors.Is(flockErr, unix.EINTR) {
				break
			}
		}
	}); ctrlErr != nil {
		return ctrlErr
	}
	return flockErr
}

// AcquireLock opens and takes a non-blocking exclusive flock on <dataDir>/proxy.lock.
func AcquireLock(dataDir string) (*FileLock, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	lockPath := filepath.Join(dataDir, "proxy.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open data directory lock: %w", err)
	}
	if err := flockFile(f, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrDataDirLocked, dataDir)
		}
		return nil, fmt.Errorf("lock data directory %s: %w", dataDir, err)
	}
	return &FileLock{file: f}, nil
}

// Release unlocks and closes the lock file.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = flockFile(l.file, unix.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}

// EnsureLayout creates dataDir subdirectories and verifies they reside on a single filesystem.
func EnsureLayout(dataDir string) error {
	relDirs := []string{
		"",
		"locks",
		"meta",
		filepath.Join("meta", "config"),
		filepath.Join("meta", "keys"),
		filepath.Join("meta", "snapshots"),
		filepath.Join("meta", "index"),
		"staging",
		"cache",
		"tmp",
	}
	for _, rel := range relDirs {
		d := filepath.Join(dataDir, rel)
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("create directory %s: %w", d, err)
		}
	}

	var baseStat unix.Stat_t
	if err := unix.Stat(dataDir, &baseStat); err != nil {
		return fmt.Errorf("inspect data directory %s: %w", dataDir, err)
	}
	for _, rel := range relDirs[1:] {
		p := filepath.Join(dataDir, rel)
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err != nil {
			return fmt.Errorf("inspect %s: %w", p, err)
		}
		if st.Dev != baseStat.Dev {
			return fmt.Errorf("directory %s is on a different filesystem than %s; the whole data directory must be on one filesystem", p, dataDir)
		}
	}
	return nil
}

// Store owns meta.db (dual writer/reader pools) and local directory path helpers.
type Store struct {
	dataDir  string
	dbPath   string
	writer   *sql.DB
	reader   *sql.DB
	segIDGen format.ULIDGenerator
}

type rowScanner interface {
	Scan(dest ...any) error
}

// CatalogPath returns the location of the catalog database inside dataDir.
func CatalogPath(dataDir string) string {
	return filepath.Join(dataDir, "meta.db")
}

// Open initializes or opens meta.db under dataDir.
func Open(dataDir string) (*Store, error) {
	if err := EnsureLayout(dataDir); err != nil {
		return nil, err
	}
	dbPath := CatalogPath(dataDir)

	writerDSN := buildSQLiteDSN(dbPath, false)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open catalog for writing: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if err := initSchema(writer); err != nil {
		_ = writer.Close()
		return nil, err
	}

	readerDSN := buildSQLiteDSN(dbPath, true)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open catalog for reading: %w", err)
	}
	reader.SetMaxOpenConns(4)
	reader.SetMaxIdleConns(4)

	st := &Store{
		dataDir: dataDir,
		dbPath:  dbPath,
		writer:  writer,
		reader:  reader,
	}
	var maxSegID string
	if err := reader.QueryRow(`SELECT COALESCE(MAX(seg_id), '') FROM segments`).Scan(&maxSegID); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read newest segment ID: %w", err)
	}
	if maxSegID != "" {
		if err := st.segIDGen.Seed(maxSegID); err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("continue segment IDs after %q: %w", maxSegID, err)
		}
	}
	return st, nil
}

// NewSegmentID mints a strictly monotonic segment ULID seeded from this store's history.
func (s *Store) NewSegmentID() string {
	return s.segIDGen.Next(time.Now().UTC())
}

func buildSQLiteDSN(dbPath string, readOnly bool) string {
	q := url.Values{}
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
		q.Add("_pragma", "cache_size(-4096)")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
		q.Add("_pragma", "cache_size(-8192)")
	}
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "mmap_size(0)")
	q.Add("_pragma", "temp_store(FILE)")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}

func initSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS kv (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS segments (
			seg_id      TEXT PRIMARY KEY,
			total_bytes INTEGER NOT NULL,
			state       TEXT NOT NULL CHECK (state IN ('ACTIVE', 'DRAINING', 'DELETED')),
			created_at  INTEGER NOT NULL,
			drain_until INTEGER
		);`,
		`CREATE TABLE IF NOT EXISTS repos (
			repo       TEXT PRIMARY KEY,
			created_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS objects (
			repo           TEXT NOT NULL DEFAULT '',
			type           TEXT NOT NULL CHECK (type IN ('config', 'keys', 'snapshots', 'index', 'data')),
			name           TEXT NOT NULL,
			size           INTEGER NOT NULL,
			sha256         BLOB NOT NULL,
			live_state     TEXT NOT NULL CHECK (live_state IN ('ACTIVE', 'TOMBSTONED')),
			sync_state     TEXT NOT NULL CHECK (sync_state IN ('STAGED', 'FLUSHING', 'REMOTE')),
			gen            INTEGER NOT NULL DEFAULT 1,
			staging_name   TEXT,
			seg_id         TEXT REFERENCES segments(seg_id),
			payload_offset INTEGER,
			pinned_local   INTEGER NOT NULL DEFAULT 0,
			created_at     INTEGER NOT NULL,
			tombstoned_at  INTEGER,
			PRIMARY KEY (repo, type, name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_live_type  ON objects(repo, type, live_state);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_sync       ON objects(sync_state);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_seg        ON objects(seg_id) WHERE seg_id IS NOT NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_objects_tombstoned ON objects(tombstoned_at) WHERE live_state = 'TOMBSTONED';`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("create catalog schema: %w", err)
		}
	}

	defaults := map[string]string{
		"schema_version":       schemaVersionValue,
		"meta_seq":             "0",
		"inflight_meta_seq":    "0",
		"meta_dirty":           "0",
		"repo_initialized":     "0",
		"writer_id":            format.NewULID(),
		"last_meta_publish_at": "0",
	}
	for k, v := range defaults {
		if _, err := db.Exec(`INSERT OR IGNORE INTO kv (key, value) VALUES (?, ?)`, k, v); err != nil {
			return fmt.Errorf("initialize catalog setting %s: %w", k, err)
		}
	}

	var ver string
	if err := db.QueryRow(`SELECT value FROM kv WHERE key = 'schema_version'`).Scan(&ver); err != nil {
		return fmt.Errorf("read catalog schema version: %w", err)
	}
	if ver != schemaVersionValue {
		return fmt.Errorf("catalog schema version %q is not supported (this build uses %q)", ver, schemaVersionValue)
	}
	return nil
}

// Close closes both reader and writer SQLite pools.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var err1, err2 error
	if s.reader != nil {
		err1 = s.reader.Close()
	}
	if s.writer != nil {
		err2 = s.writer.Close()
	}
	return errors.Join(err1, err2)
}

func (s *Store) DataDir() string { return s.dataDir }
func (s *Store) DBPath() string  { return s.dbPath }
func (s *Store) LocksDir(repo string) string {
	if repo == "" {
		return filepath.Join(s.dataDir, "locks")
	}
	return filepath.Join(s.dataDir, "locks", "repos", filepath.FromSlash(repo), "locks")
}
func (s *Store) StagingDir() string           { return filepath.Join(s.dataDir, "staging") }
func (s *Store) CacheDir() string             { return filepath.Join(s.dataDir, "cache") }
func (s *Store) TmpDir() string               { return filepath.Join(s.dataDir, "tmp") }
func (s *Store) CachePath(name string) string { return filepath.Join(s.dataDir, "cache", name) }
func (s *Store) StagingPath(stagingName string) string {
	return filepath.Join(s.dataDir, "staging", stagingName)
}
func (s *Store) MetaPath(repo string, t format.ObjectType, sha [32]byte) string {
	base := filepath.Join(s.dataDir, "meta")
	if repo != "" {
		base = filepath.Join(base, "repos", filepath.FromSlash(repo))
	}
	return filepath.Join(base, string(t), hex.EncodeToString(sha[:]))
}

func (s *Store) getKV(ctx context.Context, key string) (string, error) {
	var val string
	err := s.reader.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&val)
	return val, err
}

func (s *Store) getKVUint64(ctx context.Context, key string) (uint64, error) {
	raw, err := s.getKV(ctx, key)
	if err != nil {
		return 0, err
	}
	out, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("catalog setting %s has an unreadable value %q: %w", key, raw, err)
	}
	return out, nil
}

func (s *Store) setKV(ctx context.Context, key, val string) error {
	_, err := s.writer.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

func (s *Store) MetaSeq(ctx context.Context) (uint64, error) {
	return s.getKVUint64(ctx, "meta_seq")
}

func (s *Store) InflightMetaSeq(ctx context.Context) (uint64, error) {
	return s.getKVUint64(ctx, "inflight_meta_seq")
}

func (s *Store) MetaDirtyGen(ctx context.Context) (uint64, error) {
	v, err := s.getKV(ctx, "meta_dirty")
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	gen, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("catalog setting meta_dirty has an unreadable value %q: %w", v, err)
	}
	return gen, nil
}

func (s *Store) IsMetaDirty(ctx context.Context) (bool, error) {
	gen, err := s.MetaDirtyGen(ctx)
	return gen > 0, err
}

func (s *Store) WriterID(ctx context.Context) (string, error) {
	return s.getKV(ctx, "writer_id")
}

func (s *Store) RotateWriterID(ctx context.Context) (string, error) {
	id := format.NewULID()
	if err := s.setKV(ctx, "writer_id", id); err != nil {
		return "", err
	}
	return id, nil
}

// IsDataRemoteVerified reports whether this data-dir has previously connected to data-remote
// or already holds persisted repository state.
func (s *Store) IsDataRemoteVerified(ctx context.Context) (bool, error) {
	if val, err := s.getKV(ctx, "data_remote_verified"); err == nil && val == "1" {
		return true, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if seq, err := s.MetaSeq(ctx); err != nil {
		return false, err
	} else if seq > 0 {
		return true, nil
	}
	var exists int
	err := s.reader.QueryRowContext(ctx, `
		SELECT 1 WHERE EXISTS (SELECT 1 FROM segments)
		   OR EXISTS (SELECT 1 FROM objects)
		   OR EXISTS (SELECT 1 FROM repos)`).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// MarkDataRemoteVerified records that data-remote connectivity and /segments/ setup succeeded.
func (s *Store) MarkDataRemoteVerified(ctx context.Context) error {
	return s.setKV(ctx, "data_remote_verified", "1")
}

// EnsureRepo registers repo in the repos table idempotently and marks metadata dirty if newly created.
func (s *Store) EnsureRepo(ctx context.Context, repo string, nowUnix int64) error {
	if err := format.ValidateRepoName(repo); err != nil {
		return err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repos (repo, created_at) VALUES (?, ?)`, repo, nowUnix)
	if err != nil {
		return err
	}
	if repo == "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('repo_initialized', '1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return err
		}
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := tx.ExecContext(ctx, bumpMetaDirtySQL); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RepoExists reports whether repo is registered in repos or owns any ACTIVE object.
func (s *Store) RepoExists(ctx context.Context, repo string) (bool, error) {
	var exists int
	err := s.reader.QueryRowContext(ctx, `
		SELECT 1 FROM repos WHERE repo = ?
		UNION
		SELECT 1 FROM objects WHERE repo = ? AND live_state = 'ACTIVE'
		LIMIT 1`, repo, repo).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ListRepos returns all active repository names sorted ascending.
func (s *Store) ListRepos(ctx context.Context) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT repo FROM repos
		UNION
		SELECT DISTINCT repo FROM objects WHERE live_state = 'ACTIVE'
		ORDER BY repo ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRepoResult summarizes the state changes from DeleteRepo.
type DeleteRepoResult struct {
	Tombstoned int64
}

// DeleteRepo removes repo from the active registry and tombstones all of its ACTIVE objects.
// Returns ErrRepoNotFound if repo is neither registered nor owns any ACTIVE objects.
func (s *Store) DeleteRepo(ctx context.Context, repo string, nowUnix int64) (DeleteRepoResult, error) {
	if err := format.ValidateRepoName(repo); err != nil {
		return DeleteRepoResult{}, err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return DeleteRepoResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	delRepoRes, err := tx.ExecContext(ctx, `DELETE FROM repos WHERE repo = ?`, repo)
	if err != nil {
		return DeleteRepoResult{}, err
	}
	repoRemoved, _ := delRepoRes.RowsAffected()

	tombRes, err := tx.ExecContext(ctx, `
		UPDATE objects
		SET live_state = 'TOMBSTONED', tombstoned_at = ?
		WHERE repo = ? AND live_state = 'ACTIVE'`, nowUnix, repo)
	if err != nil {
		return DeleteRepoResult{}, err
	}
	tombstoned, _ := tombRes.RowsAffected()

	if repoRemoved == 0 && tombstoned == 0 {
		return DeleteRepoResult{}, ErrRepoNotFound
	}
	if repo == "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('repo_initialized', '0') ON CONFLICT(key) DO UPDATE SET value='0'`); err != nil {
			return DeleteRepoResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, bumpMetaDirtySQL); err != nil {
		return DeleteRepoResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return DeleteRepoResult{}, err
	}
	return DeleteRepoResult{Tombstoned: tombstoned}, nil
}

// RemoveRepoLocks deletes local lock files belonging to repo without disturbing sibling or child repos.
// Returns the number of lock files removed (excluding temporary .tmp-* files).
func (s *Store) RemoveRepoLocks(repo string) (int, error) {
	if err := format.ValidateRepoName(repo); err != nil {
		return 0, err
	}
	locksDir := s.LocksDir(repo)
	entries, err := os.ReadDir(locksDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(locksDir, ent.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		if !strings.HasPrefix(ent.Name(), ".tmp-") {
			removed++
		}
	}
	if repo != "" {
		if err := os.RemoveAll(locksDir); err != nil {
			return removed, err
		}
		reposRoot := filepath.Join(s.dataDir, "locks", "repos")
		for dir := filepath.Dir(locksDir); dir != reposRoot && dir != s.dataDir && dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
			if err := os.Remove(dir); err != nil {
				break
			}
		}
	}
	return removed, nil
}

// BeginMetaPublish records inflight_meta_seq before uploading a metadata snapshot.
func (s *Store) BeginMetaPublish(ctx context.Context, nextSeq uint64) error {
	return s.setKV(ctx, "inflight_meta_seq", strconv.FormatUint(nextSeq, 10))
}

// AdvanceMetaSeq updates meta_seq and clears inflight_meta_seq after recovering an in-flight publish, preserving meta_dirty.
func (s *Store) AdvanceMetaSeq(ctx context.Context, seq uint64) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('meta_seq', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.FormatUint(seq, 10)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('inflight_meta_seq', '0') ON CONFLICT(key) DO UPDATE SET value='0'`); err != nil {
		return err
	}
	return tx.Commit()
}

// CommitMetaPublish updates meta_seq, clears inflight_meta_seq, records publish timestamp,
// and resets meta_dirty to 0 only if no newer metadata mutation occurred since expectedDirtyGen.
func (s *Store) CommitMetaPublish(ctx context.Context, seq uint64, expectedDirtyGen uint64, nowUnix int64) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	updates := map[string]string{
		"meta_seq":             strconv.FormatUint(seq, 10),
		"inflight_meta_seq":    "0",
		"last_meta_publish_at": strconv.FormatInt(nowUnix, 10),
	}
	for k, v := range updates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE kv SET value = '0' WHERE key = 'meta_dirty' AND value = ?`, strconv.FormatUint(expectedDirtyGen, 10)); err != nil {
		return err
	}
	return tx.Commit()
}

// AbortMetaPublish clears inflight_meta_seq after a failed upload so future publishes can retry cleanly.
func (s *Store) AbortMetaPublish(ctx context.Context) error {
	return s.setKV(ctx, "inflight_meta_seq", "0")
}

// CheckpointWAL truncates the SQLite WAL file.
func (s *Store) CheckpointWAL(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	return s.writer.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &logFrames, &checkpointed)
}
