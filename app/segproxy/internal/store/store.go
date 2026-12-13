package store

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

const (
	schemaVersionValue = "1"
	MetaKeySize        = 32
	maxSnapshotBytes   = 2 << 30 // 2 GiB decompression bomb guard
)

// ErrKeyRequired indicates an encrypted snapshot cannot be decoded without a 32-byte key.
var ErrKeyRequired = errors.New("meta key file required to decrypt encrypted snapshot")

// FileLock holds an exclusive advisory flock(2) on <data-dir>/proxy.lock.
type FileLock struct {
	file *os.File
}

// AcquireLock opens and takes a non-blocking exclusive flock on <dataDir>/proxy.lock.
func AcquireLock(dataDir string) (*FileLock, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	lockPath := filepath.Join(dataDir, "proxy.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire exclusive lock %s (is another segproxy running?): %w", lockPath, err)
	}
	return &FileLock{file: f}, nil
}

// Release unlocks and closes the lock file.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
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
		return fmt.Errorf("stat data dir %s: %w", dataDir, err)
	}
	for _, rel := range relDirs[1:] {
		p := filepath.Join(dataDir, rel)
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err != nil {
			return fmt.Errorf("stat %s: %w", p, err)
		}
		if st.Dev != baseStat.Dev {
			return fmt.Errorf("directory %s resides on a different filesystem from %s (atomic rename requires single filesystem)", p, dataDir)
		}
	}
	return nil
}

// Store owns meta.db (dual writer/reader pools) and local directory path helpers.
type Store struct {
	dataDir string
	dbPath  string
	writer  *sql.DB
	reader  *sql.DB
}

// ObjectRecord mirrors a row in the objects table.
type ObjectRecord struct {
	Type          format.ObjectType
	Name          string
	Size          int64
	SHA256        [32]byte
	LiveState     string // ACTIVE | TOMBSTONED
	SyncState     string // STAGED | FLUSHING | REMOTE
	Gen           int64
	StagingName   string
	SegID         string
	PayloadOffset int64
	PinnedLocal   bool
	CreatedAt     int64
	TombstonedAt  int64
	HasTombstone  bool
}

// SegmentRecord mirrors a row in the segments table.
type SegmentRecord struct {
	SegID      string
	TotalBytes int64
	State      string // ACTIVE | DRAINING | DELETED
	CreatedAt  int64
	DrainUntil int64
}

// ListItem represents a single entry returned by restic REST LIST endpoints.
type ListItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// UpsertStatus describes the outcome of staging a newly uploaded object.
type UpsertStatus int

const (
	UpsertStaged UpsertStatus = iota
	UpsertIdempotent
	UpsertResurrectedRemote
	UpsertConflict
)

// UpsertResult captures the state change from UpsertStagedObject.
type UpsertResult struct {
	Status          UpsertStatus
	Gen             int64
	PrevStagingName string
	PrevSize        int64
}

// DeleteOutcome describes how DELETE affected an object.
type DeleteOutcome int

const (
	DeleteNoop DeleteOutcome = iota
	DeleteRemovedStagedData
	DeleteTombstoned
)

// DeleteResult captures the effect of DeleteObject.
type DeleteResult struct {
	Outcome     DeleteOutcome
	StagingName string
	Size        int64
}

// CompactCandidate describes an ACTIVE segment eligible for compaction.
type CompactCandidate struct {
	SegID         string
	TotalBytes    int64
	RetainedBytes int64
}

// Open initializes or opens meta.db under dataDir.
func Open(dataDir string) (*Store, error) {
	if err := EnsureLayout(dataDir); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "meta.db")

	writerDSN := buildSQLiteDSN(dbPath, false)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open writer sqlite: %w", err)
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
		return nil, fmt.Errorf("open reader sqlite: %w", err)
	}
	reader.SetMaxOpenConns(4)
	reader.SetMaxIdleConns(4)

	return &Store{
		dataDir: dataDir,
		dbPath:  dbPath,
		writer:  writer,
		reader:  reader,
	}, nil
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
		`CREATE TABLE IF NOT EXISTS objects (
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
			PRIMARY KEY (type, name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_live_type  ON objects(type, live_state);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_sync       ON objects(sync_state);`,
		`CREATE INDEX IF NOT EXISTS idx_objects_seg        ON objects(seg_id) WHERE seg_id IS NOT NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_objects_tombstoned ON objects(tombstoned_at) WHERE live_state = 'TOMBSTONED';`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("init schema: %w", err)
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
			return fmt.Errorf("seed kv %s: %w", k, err)
		}
	}

	var ver string
	if err := db.QueryRow(`SELECT value FROM kv WHERE key = 'schema_version'`).Scan(&ver); err != nil {
		return fmt.Errorf("check schema_version: %w", err)
	}
	if ver != schemaVersionValue {
		return fmt.Errorf("unsupported schema_version %q, want %q", ver, schemaVersionValue)
	}
	return nil
}

// Close closes both reader and writer SQLite pools.
func (s *Store) Close() error {
	var err1, err2 error
	if s.reader != nil {
		err1 = s.reader.Close()
	}
	if s.writer != nil {
		err2 = s.writer.Close()
	}
	return errors.Join(err1, err2)
}

func (s *Store) DataDir() string            { return s.dataDir }
func (s *Store) DBPath() string             { return s.dbPath }
func (s *Store) LocksDir() string           { return filepath.Join(s.dataDir, "locks") }
func (s *Store) StagingDir() string         { return filepath.Join(s.dataDir, "staging") }
func (s *Store) CacheDir() string           { return filepath.Join(s.dataDir, "cache") }
func (s *Store) TmpDir() string             { return filepath.Join(s.dataDir, "tmp") }
func (s *Store) CachePath(name string) string { return filepath.Join(s.dataDir, "cache", name) }
func (s *Store) StagingPath(stagingName string) string {
	return filepath.Join(s.dataDir, "staging", stagingName)
}
func (s *Store) MetaPath(t format.ObjectType, name string) string {
	if t == format.TypeConfig {
		return filepath.Join(s.dataDir, "meta", "config")
	}
	return filepath.Join(s.dataDir, "meta", string(t), name)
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
		return 0, fmt.Errorf("parse kv %s=%q: %w", key, raw, err)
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

func (s *Store) IsMetaDirty(ctx context.Context) (bool, error) {
	v, err := s.getKV(ctx, "meta_dirty")
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v == "1", nil
}

func (s *Store) MarkMetaDirtyKV(ctx context.Context) error {
	return s.setKV(ctx, "meta_dirty", "1")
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

func (s *Store) SetRepoInitialized(ctx context.Context) error {
	return s.setKV(ctx, "repo_initialized", "1")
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

// CommitMetaPublish updates meta_seq, clears inflight_meta_seq, and records publish timestamp.
func (s *Store) CommitMetaPublish(ctx context.Context, seq uint64, nowUnix int64) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	updates := map[string]string{
		"meta_seq":             strconv.FormatUint(seq, 10),
		"inflight_meta_seq":    "0",
		"meta_dirty":           "0",
		"last_meta_publish_at": strconv.FormatInt(nowUnix, 10),
	}
	for k, v := range updates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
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

// UpsertStagedObject inserts or updates an ingested object atomically.
func (s *Store) UpsertStagedObject(ctx context.Context, objType format.ObjectType, name string, size int64, sha [32]byte, stagingName string, nowUnix int64) (UpsertResult, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return UpsertResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingSHA     []byte
		existingSize    int64
		liveState       string
		syncState       string
		gen             int64
		prevStagingName sql.NullString
		segID           sql.NullString
		segState        sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT o.sha256, o.size, o.live_state, o.sync_state, o.gen, o.staging_name, o.seg_id, s.state
		FROM objects o
		LEFT JOIN segments s ON s.seg_id = o.seg_id
		WHERE o.type = ? AND o.name = ?`, string(objType), name).
		Scan(&existingSHA, &existingSize, &liveState, &syncState, &gen, &prevStagingName, &segID, &segState)

	pinned := 0
	if format.IsPinnedMetadata(objType) {
		pinned = 1
	}

	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO objects (type, name, size, sha256, live_state, sync_state, gen, staging_name, pinned_local, created_at)
			VALUES (?, ?, ?, ?, 'ACTIVE', 'STAGED', 1, ?, ?, ?)`,
			string(objType), name, size, sha[:], stagingName, pinned, nowUnix)
		if err != nil {
			return UpsertResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return UpsertResult{}, err
		}
		return UpsertResult{Status: UpsertStaged, Gen: 1}, nil
	}
	if err != nil {
		return UpsertResult{}, err
	}

	sameHash := len(existingSHA) == 32 && string(existingSHA) == string(sha[:])

	if liveState == "ACTIVE" {
		if objType == format.TypeConfig || !sameHash {
			return UpsertResult{Status: UpsertConflict, Gen: gen}, nil
		}
		return UpsertResult{Status: UpsertIdempotent, Gen: gen}, nil
	}

	// liveState == "TOMBSTONED": resurrect directly only if backed by an ACTIVE REMOTE segment with matching hash.
	if syncState == "REMOTE" && sameHash && segID.Valid && segState.Valid && segState.String == "ACTIVE" {
		_, err = tx.ExecContext(ctx, `
			UPDATE objects
			SET live_state = 'ACTIVE', tombstoned_at = NULL
			WHERE type = ? AND name = ?`, string(objType), name)
		if err != nil {
			return UpsertResult{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('meta_dirty', '1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return UpsertResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return UpsertResult{}, err
		}
		return UpsertResult{Status: UpsertResurrectedRemote, Gen: gen}, nil
	}

	newGen := gen + 1
	var oldStaging string
	var oldSize int64
	if syncState == "STAGED" && prevStagingName.Valid {
		oldStaging = prevStagingName.String
		oldSize = existingSize
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE objects
		SET size = ?, sha256 = ?, live_state = 'ACTIVE', sync_state = 'STAGED',
		    gen = ?, staging_name = ?, seg_id = NULL, payload_offset = NULL,
		    pinned_local = ?, created_at = ?, tombstoned_at = NULL
		WHERE type = ? AND name = ?`,
		size, sha[:], newGen, stagingName, pinned, nowUnix, string(objType), name)
	if err != nil {
		return UpsertResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return UpsertResult{}, err
	}
	return UpsertResult{
		Status:          UpsertStaged,
		Gen:             newGen,
		PrevStagingName: oldStaging,
		PrevSize:        oldSize,
	}, nil
}

// LookupActiveObject fetches metadata for a non-tombstoned object.
func (s *Store) LookupActiveObject(ctx context.Context, objType format.ObjectType, name string) (ObjectRecord, bool, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE type = ? AND name = ? AND live_state = 'ACTIVE'`, string(objType), name)
	rec, err := scanObjectRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectRecord{}, false, nil
	}
	if err != nil {
		return ObjectRecord{}, false, err
	}
	return rec, true, nil
}

// LookupObjectAnyState fetches an object regardless of live_state (for recovery/cleanup).
func (s *Store) LookupObjectAnyState(ctx context.Context, objType format.ObjectType, name string) (ObjectRecord, bool, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE type = ? AND name = ?`, string(objType), name)
	rec, err := scanObjectRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectRecord{}, false, nil
	}
	if err != nil {
		return ObjectRecord{}, false, err
	}
	return rec, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanObjectRow(r rowScanner) (ObjectRecord, error) {
	var (
		typeStr       string
		shaSlice      []byte
		stagingName   sql.NullString
		segID         sql.NullString
		payloadOffset sql.NullInt64
		pinnedInt     int
		tombstonedAt  sql.NullInt64
		rec           ObjectRecord
	)
	err := r.Scan(
		&typeStr, &rec.Name, &rec.Size, &shaSlice,
		&rec.LiveState, &rec.SyncState, &rec.Gen,
		&stagingName, &segID, &payloadOffset,
		&pinnedInt, &rec.CreatedAt, &tombstonedAt,
	)
	if err != nil {
		return ObjectRecord{}, err
	}
	if len(shaSlice) != 32 {
		return ObjectRecord{}, fmt.Errorf("corrupt sha256 length %d for %s/%s", len(shaSlice), typeStr, rec.Name)
	}
	rec.Type = format.ObjectType(typeStr)
	copy(rec.SHA256[:], shaSlice)
	rec.StagingName = stagingName.String
	rec.SegID = segID.String
	rec.PayloadOffset = payloadOffset.Int64
	rec.PinnedLocal = pinnedInt == 1
	rec.HasTombstone = tombstonedAt.Valid
	rec.TombstonedAt = tombstonedAt.Int64
	return rec, nil
}

// ListActiveObjects streams active (name, size) entries for objType to fn.
func (s *Store) ListActiveObjects(ctx context.Context, objType format.ObjectType, fn func(ListItem) error) error {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT name, size FROM objects
		WHERE type = ? AND live_state = 'ACTIVE'
		ORDER BY name ASC`, string(objType))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var item ListItem
		if err := rows.Scan(&item.Name, &item.Size); err != nil {
			return err
		}
		if err := fn(item); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DeleteObject removes a staged data object or marks an uploaded/metadata object TOMBSTONED.
func (s *Store) DeleteObject(ctx context.Context, objType format.ObjectType, name string, nowUnix int64) (DeleteResult, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return DeleteResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		size        int64
		liveState   string
		syncState   string
		stagingName sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT size, live_state, sync_state, staging_name
		FROM objects WHERE type = ? AND name = ?`, string(objType), name).
		Scan(&size, &liveState, &syncState, &stagingName)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && liveState == "TOMBSTONED") {
		return DeleteResult{Outcome: DeleteNoop}, nil
	}
	if err != nil {
		return DeleteResult{}, err
	}

	if objType == format.TypeData && syncState == "STAGED" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE type = ? AND name = ? AND sync_state = 'STAGED'`, string(objType), name); err != nil {
			return DeleteResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{
			Outcome:     DeleteRemovedStagedData,
			StagingName: stagingName.String,
			Size:        size,
		}, nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE objects
		SET live_state = 'TOMBSTONED', tombstoned_at = ?
		WHERE type = ? AND name = ?`, nowUnix, string(objType), name); err != nil {
		return DeleteResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('meta_dirty', '1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
		return DeleteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{Outcome: DeleteTombstoned, Size: size}, nil
}

// ClaimStagedBatch selects STAGED objects in RSEG priority order up to maxSegmentBytes and marks them FLUSHING.
func (s *Store) ClaimStagedBatch(ctx context.Context, maxSegmentBytes int64, metadataOnly bool) ([]ObjectRecord, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE sync_state = 'STAGED'`
	if metadataOnly {
		query += ` AND type != 'data'`
	}
	query += `
		ORDER BY CASE type
			WHEN 'config' THEN 1
			WHEN 'keys' THEN 2
			WHEN 'data' THEN 3
			WHEN 'index' THEN 4
			WHEN 'snapshots' THEN 5
		END, created_at ASC, name ASC`

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}

	var candidates []ObjectRecord
	var total int64
	for rows.Next() {
		rec, err := scanObjectRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		recSize := int64(format.RSEGHeaderSize) + rec.Size
		if len(candidates) > 0 && maxSegmentBytes > 0 && total+recSize > maxSegmentBytes {
			break
		}
		candidates = append(candidates, rec)
		total += recSize
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(candidates) == 0 {
		return nil, nil
	}

	for i := range candidates {
		c := &candidates[i]
		if _, err := tx.ExecContext(ctx, `
			UPDATE objects SET sync_state = 'FLUSHING'
			WHERE type = ? AND name = ? AND sync_state = 'STAGED' AND gen = ?`,
			string(c.Type), c.Name, c.Gen); err != nil {
			return nil, err
		}
		c.SyncState = "FLUSHING"
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return candidates, nil
}

// RevertFlushingToStaged rolls claimed items back to STAGED after an upload failure.
// Returns any items whose gen/state had already been superseded in SQLite.
func (s *Store) RevertFlushingToStaged(ctx context.Context, items []ObjectRecord) ([]ObjectRecord, error) {
	if len(items) == 0 {
		return nil, nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var superseded []ObjectRecord
	for _, item := range items {
		res, err := tx.ExecContext(ctx, `
			UPDATE objects SET sync_state = 'STAGED'
			WHERE type = ? AND name = ? AND sync_state = 'FLUSHING' AND gen = ?`,
			string(item.Type), item.Name, item.Gen)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			superseded = append(superseded, item)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return superseded, nil
}

// RevertAllFlushing recovers any objects left in FLUSHING after an unclean shutdown.
func (s *Store) RevertAllFlushing(ctx context.Context) (int64, error) {
	res, err := s.writer.ExecContext(ctx, `UPDATE objects SET sync_state = 'STAGED' WHERE sync_state = 'FLUSHING'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FlushedItemPlacement records an object's offset inside a newly uploaded segment.
type FlushedItemPlacement struct {
	Type          format.ObjectType
	Name          string
	Gen           int64
	StagingName   string
	PayloadOffset int64
}

// FlushedObjectOutcome reports the post-commit status of a flushed placement.
type FlushedObjectOutcome struct {
	FlushedItemPlacement
	LiveState  string
	Superseded bool
}

// CommitFlushedSegment inserts segID as ACTIVE and marks matching FLUSHING rows REMOTE while preserving live_state.
func (s *Store) CommitFlushedSegment(ctx context.Context, segID string, totalBytes int64, nowUnix int64, placements []FlushedItemPlacement) ([]FlushedObjectOutcome, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO segments (seg_id, total_bytes, state, created_at)
		VALUES (?, ?, 'ACTIVE', ?)`, segID, totalBytes, nowUnix); err != nil {
		return nil, err
	}

	outcomes := make([]FlushedObjectOutcome, 0, len(placements))
	for _, p := range placements {
		var liveState string
		err := tx.QueryRowContext(ctx, `
			UPDATE objects
			SET sync_state = 'REMOTE', seg_id = ?, payload_offset = ?, staging_name = NULL
			WHERE type = ? AND name = ? AND sync_state = 'FLUSHING' AND gen = ?
			RETURNING live_state`,
			segID, p.PayloadOffset, string(p.Type), p.Name, p.Gen).Scan(&liveState)
		if errors.Is(err, sql.ErrNoRows) {
			outcomes = append(outcomes, FlushedObjectOutcome{
				FlushedItemPlacement: p,
				Superseded:           true,
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		outcomes = append(outcomes, FlushedObjectOutcome{
			FlushedItemPlacement: p,
			LiveState:            liveState,
		})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return outcomes, nil
}

// StagedAndFlushingDataBytes returns total un-promoted data pack bytes currently in staging/.
func (s *Store) StagedAndFlushingDataBytes(ctx context.Context) (int64, error) {
	var total sql.NullInt64
	err := s.reader.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(size), 0) FROM objects
		WHERE type = 'data' AND sync_state IN ('STAGED', 'FLUSHING')`).Scan(&total)
	return total.Int64, err
}

// StagedStats returns total bytes (including 48B headers), oldest created_at, and whether metadata is staged.
func (s *Store) StagedStats(ctx context.Context) (totalSegBytes int64, oldestCreatedAt int64, hasAny bool, hasMeta bool, err error) {
	var oldest sql.NullInt64
	var count, metaCount int64
	err = s.reader.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(size + 48), 0),
			MIN(created_at),
			COUNT(*),
			COALESCE(SUM(CASE WHEN type != 'data' THEN 1 ELSE 0 END), 0)
		FROM objects
		WHERE sync_state = 'STAGED'`).Scan(&totalSegBytes, &oldest, &count, &metaCount)
	return totalSegBytes, oldest.Int64, count > 0, metaCount > 0, err
}

// ActiveStagingNames returns the set of staging_name values referenced by STAGED or FLUSHING rows.
func (s *Store) ActiveStagingNames(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT staging_name FROM objects
		WHERE sync_state IN ('STAGED', 'FLUSHING') AND staging_name IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	names := make(map[string]struct{})
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names[n] = struct{}{}
	}
	return names, rows.Err()
}

// CompactCandidates returns ACTIVE segments older than maxCreatedAt whose retained byte ratio is below threshold.
func (s *Store) CompactCandidates(ctx context.Context, maxCreatedAt int64, graceCutoff int64, threshold float64) ([]CompactCandidate, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			s.seg_id,
			s.total_bytes,
			COALESCE(SUM(
				CASE
					WHEN o.live_state = 'ACTIVE'
					  OR (o.live_state = 'TOMBSTONED' AND o.tombstoned_at > ?)
					THEN o.size + 48
					ELSE 0
				END
			), 0) AS retained_bytes
		FROM segments s
		LEFT JOIN objects o ON o.seg_id = s.seg_id
		WHERE s.state = 'ACTIVE'
		  AND s.created_at < ?
		  AND s.total_bytes > 0
		GROUP BY s.seg_id
		HAVING CAST(retained_bytes AS REAL) / s.total_bytes < ?
		ORDER BY s.created_at ASC`, graceCutoff, maxCreatedAt, threshold)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []CompactCandidate
	for rows.Next() {
		var c CompactCandidate
		if err := rows.Scan(&c.SegID, &c.TotalBytes, &c.RetainedBytes); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SegmentRetainedObjects returns all objects in segID that are ACTIVE or within tombstone grace.
func (s *Store) SegmentRetainedObjects(ctx context.Context, segID string, graceCutoff int64) (map[string]ObjectRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE seg_id = ?
		  AND (live_state = 'ACTIVE' OR (live_state = 'TOMBSTONED' AND tombstoned_at > ?))`, segID, graceCutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]ObjectRecord)
	for rows.Next() {
		rec, err := scanObjectRow(rows)
		if err != nil {
			return nil, err
		}
		out[string(rec.Type)+"/"+rec.Name] = rec
	}
	return out, rows.Err()
}

// CompactMove describes an object relocated from oldSegID to newSegID at newPayloadOffset.
type CompactMove struct {
	Type             format.ObjectType
	Name             string
	OldSegID         string
	NewSegID         string
	NewPayloadOffset int64
}

// PurgedObjectRef identifies an expired object removed from SQLite during compaction.
type PurgedObjectRef struct {
	Type        format.ObjectType
	Name        string
	Size        int64
	PinnedLocal bool
	StagingName string
}

// CommitCompaction atomically records compacted segments, relocates retained objects (preserving live_state),
// deletes expired tombstones, and transitions compacted source segments to DRAINING only when zero objects remain on them.
func (s *Store) CommitCompaction(
	ctx context.Context,
	newSegments []SegmentRecord,
	moves []CompactMove,
	sourceSegIDs []string,
	graceCutoff int64,
	drainUntil int64,
) ([]PurgedObjectRef, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, seg := range newSegments {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO segments (seg_id, total_bytes, state, created_at)
			VALUES (?, ?, 'ACTIVE', ?)`, seg.SegID, seg.TotalBytes, seg.CreatedAt); err != nil {
			return nil, err
		}
	}

	for _, m := range moves {
		if _, err := tx.ExecContext(ctx, `
			UPDATE objects
			SET seg_id = ?, payload_offset = ?
			WHERE type = ? AND name = ? AND seg_id = ?`,
			m.NewSegID, m.NewPayloadOffset, string(m.Type), m.Name, m.OldSegID); err != nil {
			return nil, err
		}
	}

	var purged []PurgedObjectRef
	for _, oldID := range sourceSegIDs {
		rows, err := tx.QueryContext(ctx, `
			DELETE FROM objects
			WHERE live_state = 'TOMBSTONED' AND tombstoned_at <= ? AND seg_id = ?
			RETURNING type, name, size, pinned_local, COALESCE(staging_name, '')`, graceCutoff, oldID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tStr, name, stagingName string
			var size int64
			var pinned int
			if err := rows.Scan(&tStr, &name, &size, &pinned, &stagingName); err != nil {
				_ = rows.Close()
				return nil, err
			}
			purged = append(purged, PurgedObjectRef{
				Type:        format.ObjectType(tStr),
				Name:        name,
				Size:        size,
				PinnedLocal: pinned == 1,
				StagingName: stagingName,
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()

		// Only transition oldID to DRAINING if zero objects still point to it (guards against mid-compaction resurrection).
		var remaining int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE seg_id = ?`, oldID).Scan(&remaining); err != nil {
			return nil, err
		}
		if remaining == 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE segments SET state = 'DRAINING', drain_until = ?
				WHERE seg_id = ? AND state = 'ACTIVE'`, drainUntil, oldID); err != nil {
				return nil, err
			}
		}
	}

	// Purge expired local-only tombstones (seg_id IS NULL).
	localRows, err := tx.QueryContext(ctx, `
		DELETE FROM objects
		WHERE live_state = 'TOMBSTONED' AND tombstoned_at <= ? AND seg_id IS NULL AND sync_state = 'STAGED'
		RETURNING type, name, size, pinned_local, COALESCE(staging_name, '')`, graceCutoff)
	if err != nil {
		return nil, err
	}
	for localRows.Next() {
		var tStr, name, stagingName string
		var size int64
		var pinned int
		if err := localRows.Scan(&tStr, &name, &size, &pinned, &stagingName); err != nil {
			_ = localRows.Close()
			return nil, err
		}
		purged = append(purged, PurgedObjectRef{
			Type:        format.ObjectType(tStr),
			Name:        name,
			Size:        size,
			PinnedLocal: pinned == 1,
			StagingName: stagingName,
		})
	}
	if err := localRows.Err(); err != nil {
		_ = localRows.Close()
		return nil, err
	}
	_ = localRows.Close()

	if len(newSegments) > 0 || len(sourceSegIDs) > 0 || len(purged) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('meta_dirty', '1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return purged, nil
}

// DrainingSegmentsReady returns seg_ids in DRAINING state whose drain_until <= nowUnix.
func (s *Store) DrainingSegmentsReady(ctx context.Context, nowUnix int64) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT seg_id FROM segments
		WHERE state = 'DRAINING' AND drain_until IS NOT NULL AND drain_until <= ?
		ORDER BY created_at ASC`, nowUnix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkSegmentDeleted sets segment state to DELETED.
func (s *Store) MarkSegmentDeleted(ctx context.Context, segID string) error {
	_, err := s.writer.ExecContext(ctx, `UPDATE segments SET state = 'DELETED' WHERE seg_id = ?`, segID)
	return err
}

// KnownSegmentIDs returns all segment IDs recorded in segments table regardless of state.
func (s *Store) KnownSegmentIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT seg_id FROM segments`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// ActiveSegments returns all segments with state = 'ACTIVE'.
func (s *Store) ActiveSegments(ctx context.Context) ([]SegmentRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT seg_id, total_bytes, state, created_at, COALESCE(drain_until, 0)
		FROM segments WHERE state = 'ACTIVE' ORDER BY seg_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []SegmentRecord
	for rows.Next() {
		var rec SegmentRecord
		if err := rows.Scan(&rec.SegID, &rec.TotalBytes, &rec.State, &rec.CreatedAt, &rec.DrainUntil); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ActivePinnedObjects returns all ACTIVE pinned metadata objects (config, keys, snapshots, index).
func (s *Store) ActivePinnedObjects(ctx context.Context) ([]ObjectRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE pinned_local = 1 AND live_state = 'ACTIVE'
		ORDER BY seg_id ASC, payload_offset ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ObjectRecord
	for rows.Next() {
		rec, err := scanObjectRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ActiveRemoteObjects returns all ACTIVE objects with sync_state = 'REMOTE'.
func (s *Store) ActiveRemoteObjects(ctx context.Context) ([]ObjectRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE live_state = 'ACTIVE' AND sync_state = 'REMOTE'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ObjectRecord
	for rows.Next() {
		rec, err := scanObjectRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Undelete revives TOMBSTONED objects tombstoned at or after sinceUnix whose backing segment (if any) is ACTIVE.
// If types is empty, all object types are eligible.
func (s *Store) Undelete(ctx context.Context, sinceUnix int64, types []format.ObjectType) (int64, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	const baseCondition = `
		live_state = 'TOMBSTONED'
		AND tombstoned_at >= ?
		AND (seg_id IS NULL OR EXISTS (SELECT 1 FROM segments s WHERE s.seg_id = objects.seg_id AND s.state = 'ACTIVE'))`

	var count int64
	if len(types) == 0 {
		res, err := tx.ExecContext(ctx, `UPDATE objects SET live_state = 'ACTIVE', tombstoned_at = NULL WHERE `+baseCondition, sinceUnix)
		if err != nil {
			return 0, err
		}
		count, _ = res.RowsAffected()
	} else {
		for _, t := range types {
			res, err := tx.ExecContext(ctx, `UPDATE objects SET live_state = 'ACTIVE', tombstoned_at = NULL WHERE `+baseCondition+` AND type = ?`, sinceUnix, string(t))
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			count += n
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// PurgeUnuploadedOnBootstrap removes STAGED/FLUSHING rows that never reached remote before disk loss.
func (s *Store) PurgeUnuploadedOnBootstrap(ctx context.Context) (int64, error) {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM objects WHERE sync_state IN ('STAGED', 'FLUSHING')`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecoveredSegmentObject describes a verified RSEG record discovered in a remote segment.
type RecoveredSegmentObject struct {
	Type          format.ObjectType
	Name          string
	Size          int64
	SHA256        [32]byte
	PayloadOffset int64
}

// ApplyRecoveredSegment inserts segID as ACTIVE and upserts verified RSEG objects without clobbering newer entries.
func (s *Store) ApplyRecoveredSegment(ctx context.Context, segID string, totalBytes int64, createdAt int64, items []RecoveredSegmentObject) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingState string
	err = tx.QueryRowContext(ctx, `SELECT state FROM segments WHERE seg_id = ?`, segID).Scan(&existingState)
	if err == nil {
		if existingState != "ACTIVE" {
			return fmt.Errorf("cannot recover into segment %s with state %s", segID, existingState)
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO segments (seg_id, total_bytes, state, created_at)
			VALUES (?, ?, 'ACTIVE', ?)`, segID, totalBytes, createdAt); err != nil {
			return err
		}
	} else {
		return err
	}

	for _, item := range items {
		pinned := 0
		if format.IsPinnedMetadata(item.Type) {
			pinned = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO objects (type, name, size, sha256, live_state, sync_state, gen, seg_id, payload_offset, pinned_local, created_at)
			VALUES (?, ?, ?, ?, 'ACTIVE', 'REMOTE', 1, ?, ?, ?, ?)
			ON CONFLICT(type, name) DO UPDATE SET
				size = excluded.size,
				sha256 = excluded.sha256,
				live_state = 'ACTIVE',
				sync_state = 'REMOTE',
				gen = objects.gen + 1,
				staging_name = NULL,
				seg_id = excluded.seg_id,
				payload_offset = excluded.payload_offset,
				pinned_local = excluded.pinned_local,
				created_at = excluded.created_at,
				tombstoned_at = NULL
			WHERE excluded.created_at >= COALESCE(
				(SELECT s.created_at FROM segments s WHERE s.seg_id = objects.seg_id),
				objects.created_at
			)`,
			string(item.Type), item.Name, item.Size, item.SHA256[:], segID, item.PayloadOffset, pinned, createdAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ExportSnapshot atomically snapshots meta.db via VACUUM INTO, compresses with zstd,
// and optionally wraps with chunked XChaCha20-Poly1305 into destMetaPath.
func (s *Store) ExportSnapshot(ctx context.Context, destMetaPath, remoteFilename string, seq uint64, key []byte) error {
	if len(key) != 0 && len(key) != MetaKeySize {
		return fmt.Errorf("invalid meta key length %d, want 0 or %d", len(key), MetaKeySize)
	}
	writerID, err := s.WriterID(ctx)
	if err != nil {
		return fmt.Errorf("read writer_id: %w", err)
	}

	uid := format.NewULID()
	tmpDBPath := filepath.Join(s.TmpDir(), "snap-"+uid+".db")
	tmpZstPath := filepath.Join(s.TmpDir(), "snap-"+uid+".zst")
	tmpOutPath := destMetaPath + ".tmp-" + uid
	defer func() {
		_ = os.Remove(tmpDBPath)
		_ = os.Remove(tmpZstPath)
		_ = os.Remove(tmpOutPath)
	}()

	escaped := strings.ReplaceAll(tmpDBPath, "'", "''")
	if _, err := s.writer.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped)); err != nil {
		return fmt.Errorf("vacuum snapshot: %w", err)
	}

	if err := compressFileZstd(tmpDBPath, tmpZstPath); err != nil {
		return err
	}

	hdr := format.RMETHeader{
		Version:   1,
		Encrypted: len(key) == MetaKeySize,
		MetaSeq:   seq,
		WriterID:  writerID,
		ChunkSize: format.RMETChunkSize,
	}
	hdrBytes, err := hdr.Encode()
	if err != nil {
		return err
	}

	outFile, err := os.OpenFile(tmpOutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cleanupOut := func() { _ = outFile.Close() }

	if _, err := outFile.Write(hdrBytes[:]); err != nil {
		cleanupOut()
		return err
	}

	zstFile, err := os.Open(tmpZstPath)
	if err != nil {
		cleanupOut()
		return err
	}
	defer func() { _ = zstFile.Close() }()

	if hdr.Encrypted {
		if err := encryptSnapshotStream(outFile, zstFile, hdrBytes, remoteFilename, key, int(hdr.ChunkSize)); err != nil {
			cleanupOut()
			return err
		}
	} else {
		if _, err := io.Copy(outFile, zstFile); err != nil {
			cleanupOut()
			return err
		}
	}

	if err := outFile.Sync(); err != nil {
		cleanupOut()
		return err
	}
	if err := outFile.Close(); err != nil {
		return err
	}
	return os.Rename(tmpOutPath, destMetaPath)
}

func compressFileZstd(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw, err := zstd.NewWriter(dst, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = dst.Close()
		return err
	}
	if _, err := io.Copy(zw, src); err != nil {
		_ = zw.Close()
		_ = dst.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

func encryptSnapshotStream(dst io.Writer, src io.Reader, hdrBytes [format.RMETHeaderSize]byte, remoteFilename string, key []byte, chunkSize int) error {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return err
	}
	var baseNonce [format.RMETNonceSize]byte
	if _, err := io.ReadFull(rand.Reader, baseNonce[:]); err != nil {
		return err
	}
	if _, err := dst.Write(baseNonce[:]); err != nil {
		return err
	}

	buf := make([]byte, chunkSize+1)
	br := bufio.NewReaderSize(src, chunkSize+1)
	var chunkIdx uint64
	var lenPrefix [4]byte

	// 1-byte lookahead guarantees the final chunk carries isFinal=1 even on exact chunkSize multiples.
	n, err := io.ReadFull(br, buf[:chunkSize+1])
	if err != nil && err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}

	for {
		isFinal := false
		chunkLen := n
		var nextByte byte
		hasNext := false

		if n > chunkSize {
			chunkLen = chunkSize
			nextByte = buf[chunkSize]
			hasNext = true
		} else {
			isFinal = true
		}

		nonce := deriveChunkNonce(baseNonce, chunkIdx)
		aad := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, isFinal)
		sealed := aead.Seal(nil, nonce[:], buf[:chunkLen], aad)

		binary.BigEndian.PutUint32(lenPrefix[:], uint32(len(sealed)))
		if _, werr := dst.Write(lenPrefix[:]); werr != nil {
			return werr
		}
		if _, werr := dst.Write(sealed); werr != nil {
			return werr
		}

		if isFinal {
			break
		}
		chunkIdx++
		buf[0] = nextByte
		m := 0
		var rerr error
		if hasNext {
			m, rerr = io.ReadFull(br, buf[1:chunkSize+1])
			if rerr != nil && rerr != io.EOF && !errors.Is(rerr, io.ErrUnexpectedEOF) {
				return rerr
			}
			n = 1 + m
		} else {
			n = 0
		}
	}
	return nil
}

// InspectSnapshotHeader reads and decodes the 64-byte RMET header from r.
func InspectSnapshotHeader(r io.Reader) (format.RMETHeader, error) {
	var raw [format.RMETHeaderSize]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return format.RMETHeader{}, err
	}
	return format.DecodeRMETHeader(raw[:])
}

// ImportSnapshot decrypts (if encrypted), decompresses, and integrity-checks a snapshot file into destDBPath.
func ImportSnapshot(ctx context.Context, srcMetaPath, remoteFilename, destDBPath string, key []byte) (format.RMETHeader, error) {
	if len(key) != 0 && len(key) != MetaKeySize {
		return format.RMETHeader{}, fmt.Errorf("invalid meta key length %d", len(key))
	}
	src, err := os.Open(srcMetaPath)
	if err != nil {
		return format.RMETHeader{}, err
	}
	defer func() { _ = src.Close() }()

	var hdrBytes [format.RMETHeaderSize]byte
	if _, err := io.ReadFull(src, hdrBytes[:]); err != nil {
		return format.RMETHeader{}, fmt.Errorf("read RMET header: %w", err)
	}
	hdr, err := format.DecodeRMETHeader(hdrBytes[:])
	if err != nil {
		return format.RMETHeader{}, err
	}
	if hdr.Encrypted && len(key) != MetaKeySize {
		return hdr, ErrKeyRequired
	}
	if !hdr.Encrypted && len(key) == MetaKeySize {
		return hdr, errors.New("refusing unencrypted snapshot when meta key is configured")
	}

	tmpZstPath := destDBPath + ".zst-" + format.NewULID()
	tmpDBPath := destDBPath + ".tmp-" + format.NewULID()
	defer func() {
		_ = os.Remove(tmpZstPath)
		_ = os.Remove(tmpDBPath)
	}()

	zstOut, err := os.OpenFile(tmpZstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return hdr, err
	}

	if hdr.Encrypted {
		err = decryptSnapshotStream(zstOut, src, hdrBytes, remoteFilename, key, int(hdr.ChunkSize))
	} else {
		var copied int64
		copied, err = io.Copy(zstOut, io.LimitReader(src, maxSnapshotBytes+1))
		if err == nil && copied > maxSnapshotBytes {
			err = errors.New("unencrypted snapshot exceeds maximum size limit")
		}
	}
	closeErr := zstOut.Close()
	if err != nil {
		return hdr, err
	}
	if closeErr != nil {
		return hdr, closeErr
	}

	if err := decompressZstdBounded(tmpZstPath, tmpDBPath); err != nil {
		return hdr, err
	}
	if err := verifySQLiteIntegrity(ctx, tmpDBPath); err != nil {
		return hdr, err
	}
	f, err := os.Open(tmpDBPath)
	if err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	_ = os.Remove(destDBPath + "-wal")
	_ = os.Remove(destDBPath + "-shm")
	if err := os.Rename(tmpDBPath, destDBPath); err != nil {
		return hdr, err
	}
	return hdr, nil
}

func decryptSnapshotStream(dst io.Writer, src io.Reader, hdrBytes [format.RMETHeaderSize]byte, remoteFilename string, key []byte, chunkSize int) error {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return err
	}
	var baseNonce [format.RMETNonceSize]byte
	if _, err := io.ReadFull(src, baseNonce[:]); err != nil {
		return fmt.Errorf("read base nonce: %w", err)
	}

	var lenPrefix [4]byte
	var chunkIdx uint64
	maxCipherChunk := chunkSize + aead.Overhead()
	cipherBuf := make([]byte, maxCipherChunk)
	var totalWritten int64

	for {
		_, err := io.ReadFull(src, lenPrefix[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("truncated encrypted snapshot: missing final chunk")
			}
			return fmt.Errorf("read chunk length: %w", err)
		}
		cipherLen := int(binary.BigEndian.Uint32(lenPrefix[:]))
		if cipherLen < aead.Overhead() || cipherLen > maxCipherChunk {
			return fmt.Errorf("invalid encrypted chunk length %d", cipherLen)
		}
		if _, err := io.ReadFull(src, cipherBuf[:cipherLen]); err != nil {
			return fmt.Errorf("read chunk %d payload: %w", chunkIdx, err)
		}

		// Try isFinal=0 first; if authentication fails, try isFinal=1 (must be last chunk).
		nonce := deriveChunkNonce(baseNonce, chunkIdx)
		aadNonFinal := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, false)
		plain, err := aead.Open(nil, nonce[:], cipherBuf[:cipherLen], aadNonFinal)
		isFinal := false
		if err != nil {
			aadFinal := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, true)
			plain, err = aead.Open(nil, nonce[:], cipherBuf[:cipherLen], aadFinal)
			if err != nil {
				return fmt.Errorf("decrypt chunk %d failed: %w", chunkIdx, err)
			}
			isFinal = true
		}

		totalWritten += int64(len(plain))
		if totalWritten > maxSnapshotBytes {
			return errors.New("encrypted snapshot exceeds maximum size limit")
		}
		if _, err := dst.Write(plain); err != nil {
			return err
		}

		if isFinal {
			var extra [1]byte
			n, err := src.Read(extra[:])
			if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
				return errors.New("unexpected trailing bytes after final encrypted chunk")
			}
			return nil
		}
		chunkIdx++
	}
}

func decompressZstdBounded(srcZstPath, dstPath string) error {
	src, err := os.Open(srcZstPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	zr, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20))
	if err != nil {
		return err
	}
	defer zr.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(zr, maxSnapshotBytes+1))
	cerr := dst.Close()
	if err != nil {
		return fmt.Errorf("decompress zstd snapshot: %w", err)
	}
	if cerr != nil {
		return cerr
	}
	if n > maxSnapshotBytes {
		return errors.New("decompressed snapshot exceeds maximum size limit")
	}
	return nil
}

func verifySQLiteIntegrity(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, true))
	if err != nil {
		return fmt.Errorf("open restored db: %w", err)
	}
	defer func() { _ = db.Close() }()

	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check;`).Scan(&result); err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("sqlite integrity_check failed: %s", result)
	}
	return nil
}

func deriveChunkNonce(base [format.RMETNonceSize]byte, idx uint64) [format.RMETNonceSize]byte {
	out := base
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], idx)
	for i := 0; i < 8; i++ {
		out[16+i] ^= seqBytes[i]
	}
	return out
}

func buildChunkAAD(remoteFilename string, hdrBytes [format.RMETHeaderSize]byte, idx uint64, isFinal bool) []byte {
	aad := make([]byte, 0, len(remoteFilename)+format.RMETHeaderSize+9)
	aad = append(aad, remoteFilename...)
	aad = append(aad, hdrBytes[:]...)
	var tail [9]byte
	binary.BigEndian.PutUint64(tail[0:8], idx)
	if isFinal {
		tail[8] = 1
	}
	aad = append(aad, tail[:]...)
	return aad
}

// ReadMetaKeyFile reads and validates a 32-byte raw key file.
func ReadMetaKeyFile(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read meta key file: %w", err)
	}
	if len(data) != MetaKeySize {
		return nil, fmt.Errorf("meta key file %s must be exactly %d bytes (got %d)", path, MetaKeySize, len(data))
	}
	return data, nil
}
