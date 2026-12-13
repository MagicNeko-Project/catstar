package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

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

// ActiveAllObjects returns all ACTIVE objects regardless of sync_state.
func (s *Store) ActiveAllObjects(ctx context.Context) ([]ObjectRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE live_state = 'ACTIVE'`)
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
