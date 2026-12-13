package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

// SegmentRecord mirrors a row in the segments table.
type SegmentRecord struct {
	SegID      string
	TotalBytes int64
	State      string // ACTIVE | DRAINING | DELETED
	CreatedAt  int64
	DrainUntil int64
}

// CompactCandidate describes an ACTIVE segment eligible for compaction.
type CompactCandidate struct {
	SegID         string
	TotalBytes    int64
	RetainedBytes int64
}

// FlushedItemPlacement records an object's offset inside a newly uploaded segment.
type FlushedItemPlacement struct {
	Repo          string
	Type          format.ObjectType
	Name          string
	SHA256        [32]byte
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

// CompactMove describes an object relocated from oldSegID to newSegID at newPayloadOffset.
type CompactMove struct {
	Repo             string
	Type             format.ObjectType
	Name             string
	OldSegID         string
	NewSegID         string
	NewPayloadOffset int64
}

// PurgedObjectRef identifies an expired object removed from SQLite during compaction.
type PurgedObjectRef struct {
	Repo        string
	Type        format.ObjectType
	Name        string
	SHA256      [32]byte
	Size        int64
	PinnedLocal bool
	StagingName string
}

// RecoveredSegmentObject describes a verified RSEG record discovered in a remote segment.
type RecoveredSegmentObject struct {
	Repo          string
	Type          format.ObjectType
	Name          string
	Size          int64
	SHA256        [32]byte
	PayloadOffset int64
}

// ObjectKey returns a collision-free map key for (repo, objType, name).
func ObjectKey(repo string, objType format.ObjectType, name string) string {
	return repo + "\x00" + string(objType) + "/" + name
}

// ClaimStagedBatch packs STAGED objects by descending size up to maxSegmentBytes, refuses
// batches smaller than minSegmentBytes when positive, and transitions claimed rows to FLUSHING in RSEG order.
func (s *Store) ClaimStagedBatch(ctx context.Context, minSegmentBytes, maxSegmentBytes int64, metadataOnly bool) ([]ObjectRecord, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `
		SELECT repo, type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
		FROM objects
		WHERE sync_state = 'STAGED'`
	if metadataOnly {
		query += ` AND type != 'data'`
	}

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}

	var staged []ObjectRecord
	for rows.Next() {
		rec, err := scanObjectRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		staged = append(staged, rec)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	candidates := selectStagedBatch(staged, minSegmentBytes, maxSegmentBytes)
	if len(candidates) == 0 {
		return nil, nil
	}

	for i := range candidates {
		c := &candidates[i]
		if _, err := tx.ExecContext(ctx, `
			UPDATE objects SET sync_state = 'FLUSHING'
			WHERE repo = ? AND type = ? AND name = ? AND sync_state = 'STAGED' AND gen = ?`,
			c.Repo, string(c.Type), c.Name, c.Gen); err != nil {
			return nil, err
		}
		c.SyncState = "FLUSHING"
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func rsegTypeRank(t format.ObjectType) int {
	switch t {
	case format.TypeConfig:
		return 1
	case format.TypeKeys:
		return 2
	case format.TypeData:
		return 3
	case format.TypeIndex:
		return 4
	case format.TypeSnapshots:
		return 5
	default:
		return 6
	}
}

func sortBySizeDesc(items []ObjectRecord) {
	slices.SortFunc(items, func(a, b ObjectRecord) int {
		if c := cmp.Compare(b.Size, a.Size); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		if c := cmp.Compare(rsegTypeRank(a.Type), rsegTypeRank(b.Type)); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

func sortRSEGOrder(items []ObjectRecord) {
	slices.SortFunc(items, func(a, b ObjectRecord) int {
		if c := cmp.Compare(rsegTypeRank(a.Type), rsegTypeRank(b.Type)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

// selectStagedBatch packs staged objects purely by descending size up to maxSegmentBytes so
// oversized items flush solo and smaller items fill remaining room regardless of age or type,
// enforces minSegmentBytes when positive, and returns the batch sorted in canonical RSEG order.
func selectStagedBatch(staged []ObjectRecord, minSegmentBytes, maxSegmentBytes int64) []ObjectRecord {
	if len(staged) == 0 {
		return nil
	}

	sorted := append([]ObjectRecord(nil), staged...)
	sortBySizeDesc(sorted)

	var chosen []ObjectRecord
	var total int64
	for _, rec := range sorted {
		recSize := int64(format.RSEGHeaderSizeForRepo(rec.Repo)) + rec.Size
		if len(chosen) > 0 && maxSegmentBytes > 0 && recSize > maxSegmentBytes-total {
			continue
		}
		chosen = append(chosen, rec)
		total += recSize
	}

	if len(chosen) == 0 || (minSegmentBytes > 0 && total < minSegmentBytes) {
		return nil
	}
	sortRSEGOrder(chosen)
	return chosen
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
			WHERE repo = ? AND type = ? AND name = ? AND sync_state = 'FLUSHING' AND gen = ?`,
			item.Repo, string(item.Type), item.Name, item.Gen)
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
			WHERE repo = ? AND type = ? AND name = ? AND sync_state = 'FLUSHING' AND gen = ?
			RETURNING live_state`,
			segID, p.PayloadOffset, p.Repo, string(p.Type), p.Name, p.Gen).Scan(&liveState)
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
	if _, err := tx.ExecContext(ctx, bumpMetaDirtySQL); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	_ = s.segIDGen.Seed(segID)
	return outcomes, nil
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
					THEN o.size + 48 + CASE WHEN o.repo != '' THEN 2 + LENGTH(o.repo) ELSE 0 END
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

// CompactSkipCounts summarizes segments held back from reclamation by safety windows.
type CompactSkipCounts struct {
	MinSegmentAge  int
	TombstoneGrace int
	DrainDelay     int
}

// CountCompactSkipped reports how many segments were held back by min_segment_age, tombstone_grace, or drain_delay.
func (s *Store) CountCompactSkipped(ctx context.Context, maxCreatedAt int64, graceCutoff int64, threshold float64, nowUnix int64) (CompactSkipCounts, error) {
	var counts CompactSkipCounts
	if err := s.reader.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN created_at >= ? AND CAST(retained_bytes AS REAL) / total_bytes < ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN created_at < ? AND CAST(retained_bytes AS REAL) / total_bytes >= ? AND CAST(active_bytes AS REAL) / total_bytes < ? THEN 1 ELSE 0 END), 0)
		FROM (
			SELECT
				s.created_at,
				s.total_bytes,
				COALESCE(SUM(
					CASE
						WHEN o.live_state = 'ACTIVE'
						  OR (o.live_state = 'TOMBSTONED' AND o.tombstoned_at > ?)
						THEN o.size + 48 + CASE WHEN o.repo != '' THEN 2 + LENGTH(o.repo) ELSE 0 END
						ELSE 0
					END
				), 0) AS retained_bytes,
				COALESCE(SUM(
					CASE
						WHEN o.live_state = 'ACTIVE'
						THEN o.size + 48 + CASE WHEN o.repo != '' THEN 2 + LENGTH(o.repo) ELSE 0 END
						ELSE 0
					END
				), 0) AS active_bytes
			FROM segments s
			LEFT JOIN objects o ON o.seg_id = s.seg_id
			WHERE s.state = 'ACTIVE'
			  AND s.total_bytes > 0
			GROUP BY s.seg_id
		)`, maxCreatedAt, threshold, maxCreatedAt, threshold, threshold, graceCutoff).Scan(&counts.MinSegmentAge, &counts.TombstoneGrace); err != nil {
		return CompactSkipCounts{}, err
	}
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM segments WHERE state = 'DRAINING' AND drain_until > ?`, nowUnix).Scan(&counts.DrainDelay); err != nil {
		return CompactSkipCounts{}, err
	}
	return counts, nil
}

// SegmentRetainedObjects returns all objects in segID that are ACTIVE or within tombstone grace.
func (s *Store) SegmentRetainedObjects(ctx context.Context, segID string, graceCutoff int64) (map[string]ObjectRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT repo, type, name, size, sha256, live_state, sync_state, gen, staging_name, seg_id, payload_offset, pinned_local, created_at, tombstoned_at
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
		out[ObjectKey(rec.Repo, rec.Type, rec.Name)] = rec
	}
	return out, rows.Err()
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
			WHERE repo = ? AND type = ? AND name = ? AND seg_id = ?`,
			m.NewSegID, m.NewPayloadOffset, m.Repo, string(m.Type), m.Name, m.OldSegID); err != nil {
			return nil, err
		}
	}

	var purged []PurgedObjectRef
	for _, oldID := range sourceSegIDs {
		rows, err := tx.QueryContext(ctx, `
			DELETE FROM objects
			WHERE live_state = 'TOMBSTONED' AND tombstoned_at <= ? AND seg_id = ?
			RETURNING repo, type, name, sha256, size, pinned_local, COALESCE(staging_name, '')`, graceCutoff, oldID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var repo, tStr, name, stagingName string
			var shaBytes []byte
			var size int64
			var pinned int
			if err := rows.Scan(&repo, &tStr, &name, &shaBytes, &size, &pinned, &stagingName); err != nil {
				_ = rows.Close()
				return nil, err
			}
			var sha [32]byte
			copy(sha[:], shaBytes)
			purged = append(purged, PurgedObjectRef{
				Repo:        repo,
				Type:        format.ObjectType(tStr),
				Name:        name,
				SHA256:      sha,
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
		RETURNING repo, type, name, sha256, size, pinned_local, COALESCE(staging_name, '')`, graceCutoff)
	if err != nil {
		return nil, err
	}
	for localRows.Next() {
		var repo, tStr, name, stagingName string
		var shaBytes []byte
		var size int64
		var pinned int
		if err := localRows.Scan(&repo, &tStr, &name, &shaBytes, &size, &pinned, &stagingName); err != nil {
			_ = localRows.Close()
			return nil, err
		}
		var sha [32]byte
		copy(sha[:], shaBytes)
		purged = append(purged, PurgedObjectRef{
			Repo:        repo,
			Type:        format.ObjectType(tStr),
			Name:        name,
			SHA256:      sha,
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
		if _, err := tx.ExecContext(ctx, bumpMetaDirtySQL); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, seg := range newSegments {
		_ = s.segIDGen.Seed(seg.SegID)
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

// MarkSegmentDeleted sets segment state to DELETED and marks metadata dirty.
func (s *Store) MarkSegmentDeleted(ctx context.Context, segID string) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE segments SET state = 'DELETED' WHERE seg_id = ? AND state != 'DELETED'`, segID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := tx.ExecContext(ctx, bumpMetaDirtySQL); err != nil {
			return err
		}
	}
	return tx.Commit()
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
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repos (repo, created_at) VALUES (?, ?)`, item.Repo, createdAt); err != nil {
			return err
		}
		pinned := 0
		if format.IsPinnedMetadata(item.Type) {
			pinned = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO objects (repo, type, name, size, sha256, live_state, sync_state, gen, seg_id, payload_offset, pinned_local, created_at)
			VALUES (?, ?, ?, ?, ?, 'ACTIVE', 'REMOTE', 1, ?, ?, ?, ?)
			ON CONFLICT(repo, type, name) DO UPDATE SET
				size = excluded.size,
				sha256 = excluded.sha256,
				live_state = CASE
					WHEN objects.live_state = 'TOMBSTONED' AND objects.sync_state = 'REMOTE' AND objects.sha256 = excluded.sha256
					THEN 'TOMBSTONED'
					ELSE 'ACTIVE'
				END,
				sync_state = 'REMOTE',
				gen = objects.gen + 1,
				staging_name = NULL,
				seg_id = excluded.seg_id,
				payload_offset = excluded.payload_offset,
				pinned_local = excluded.pinned_local,
				created_at = excluded.created_at,
				tombstoned_at = CASE
					WHEN objects.live_state = 'TOMBSTONED' AND objects.sync_state = 'REMOTE' AND objects.sha256 = excluded.sha256
					THEN objects.tombstoned_at
					ELSE NULL
				END
			WHERE excluded.created_at >= COALESCE(
				(SELECT s.created_at FROM segments s WHERE s.seg_id = objects.seg_id),
				objects.created_at
			)`,
			item.Repo, string(item.Type), item.Name, item.Size, item.SHA256[:], segID, item.PayloadOffset, pinned, createdAt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = s.segIDGen.Seed(segID)
	return nil
}
