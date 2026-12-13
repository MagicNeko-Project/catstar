package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

var errExportDestIO = errors.New("export destination I/O")

type destErrorWriter struct {
	w io.Writer
}

func (d destErrorWriter) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	return n, nil
}

// ExportConfig configures exporting a segproxy repository into a standard local restic repository.
type ExportConfig struct {
	DestDir       string
	Repo          string
	RepoSpecified bool
	DataRemote    remote.RemoteStore
	MetaRemote    remote.RemoteStore
	MetaKey       []byte
	DataDir       string
	FromSegments  bool
	Logger        *slog.Logger
}

// ExportReport summarizes objects written during an export operation.
type ExportReport struct {
	ObjectsExported int64 `json:"objects_exported"`
	BytesExported   int64 `json:"bytes_exported"`
	LocalHits       int64 `json:"local_hits"`
	RemoteSegments  int   `json:"remote_segments"`
	Warnings        int   `json:"warnings"`
}

// Export materializes a standard local restic repository into cfg.DestDir without modifying remote state.
//
// Three modes are supported:
//   - Default (DataDir == "", FromSegments == false): restores the newest valid remote meta-{seq}
//     into a temporary directory, replays any newer tail .seg files, and streams each referenced
//     remote .seg sequentially once.
//   - Local-accelerated (DataDir != "", FromSegments == false): locks and reads local meta.db,
//     copies SHA-256 verified files from meta/, staging/, and cache/ first, and streams only
//     remaining remote segments.
//   - Raw segments (FromSegments == true): ignores meta-{seq} and streams every remote .seg file
//     chronologically, writing all SHA-256 verified records into DestDir.
func Export(ctx context.Context, cfg ExportConfig) (ExportReport, error) {
	if cfg.DestDir == "" {
		return ExportReport{}, errors.New("ExportConfig missing DestDir")
	}
	if cfg.FromSegments && cfg.DataDir != "" {
		return ExportReport{}, errors.New("FromSegments cannot be combined with DataDir")
	}
	if cfg.DataRemote == nil && cfg.DataDir == "" {
		return ExportReport{}, errors.New("ExportConfig requires DataRemote")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return ExportReport{}, fmt.Errorf("meta key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	repoSpecified := cfg.RepoSpecified || cfg.Repo != ""
	if err := format.ValidateRepoName(cfg.Repo); err != nil {
		return ExportReport{}, fmt.Errorf("invalid repo %q: %w", cfg.Repo, err)
	}
	if err := validateEmptyDestDir(cfg.DestDir); err != nil {
		return ExportReport{}, err
	}

	if cfg.FromSegments {
		return exportFromRawSegments(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.DataRemote, logger)
	}
	if cfg.DataDir != "" {
		return exportFromLocalDataDir(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.DataDir, cfg.DataRemote, logger)
	}
	return exportFromRemoteMeta(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.DataRemote, metaRemote, cfg.MetaKey, logger)
}

func formatAmbiguousRepoError(repos []string) error {
	formatted := make([]string, len(repos))
	for i, r := range repos {
		if r == "" {
			formatted[i] = `"" (root)`
		} else {
			formatted[i] = r
		}
	}
	return fmt.Errorf("multiple or named repositories exist; specify --repo (available: %s)", strings.Join(formatted, ", "))
}

func resolveExportRepo(ctx context.Context, st *store.Store, requested string, specified bool) (string, error) {
	if specified {
		return requested, nil
	}
	repos, err := st.ListRepos(ctx)
	if err != nil {
		return "", err
	}
	if len(repos) == 0 || (len(repos) == 1 && repos[0] == "") {
		return "", nil
	}
	return "", formatAmbiguousRepoError(repos)
}

func validateEmptyDestDir(destDir string) error {
	info, err := os.Stat(destDir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("destination %s exists and is not a directory", destDir)
		}
		entries, rerr := os.ReadDir(destDir)
		if rerr != nil {
			return fmt.Errorf("read destination directory %s: %w", destDir, rerr)
		}
		if len(entries) > 0 {
			return fmt.Errorf("destination directory %s must be empty", destDir)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat destination directory %s: %w", destDir, err)
	}
	return nil
}

func initResticRepoLayout(destDir string) error {
	for _, sub := range []string{"", "keys", "snapshots", "index", "locks", "data"} {
		if err := os.MkdirAll(filepath.Join(destDir, sub), 0o750); err != nil {
			return fmt.Errorf("%w: create restic directory %s: %w", errExportDestIO, sub, err)
		}
	}
	for i := range 256 {
		bucket := hex.EncodeToString([]byte{byte(i)})
		if err := os.MkdirAll(filepath.Join(destDir, "data", bucket), 0o750); err != nil {
			return fmt.Errorf("%w: create restic data bucket %s: %w", errExportDestIO, bucket, err)
		}
	}
	return nil
}

func exportObjectPath(destDir string, objType format.ObjectType, name string) (string, error) {
	if objType == format.TypeConfig {
		return filepath.Join(destDir, "config"), nil
	}
	if objType == format.TypeData {
		if len(name) < 2 {
			return "", fmt.Errorf("invalid data pack name %q", name)
		}
		return filepath.Join(destDir, "data", name[:2], name), nil
	}
	return filepath.Join(destDir, string(objType), name), nil
}

func exportFromRemoteMeta(
	ctx context.Context,
	destDir string,
	requestedRepo string,
	repoSpecified bool,
	dataRemote remote.RemoteStore,
	metaRemote remote.RemoteStore,
	metaKey []byte,
	logger *slog.Logger,
) (ExportReport, error) {
	workDir, err := os.MkdirTemp("", "segproxy-export-*")
	if err != nil {
		return ExportReport{}, fmt.Errorf("create export temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	if err := store.EnsureLayout(workDir); err != nil {
		return ExportReport{}, err
	}

	tmpDir := filepath.Join(workDir, "tmp")
	dbPath := filepath.Join(workDir, "meta.db")
	if _, err := restoreLatestMetaSnapshot(ctx, metaRemote, tmpDir, dbPath, metaKey, logger); err != nil {
		return ExportReport{}, err
	}

	st, err := store.Open(workDir)
	if err != nil {
		return ExportReport{}, err
	}
	defer func() { _ = st.Close() }()

	if _, err := st.PurgeUnuploadedOnBootstrap(ctx); err != nil {
		return ExportReport{}, fmt.Errorf("purge unuploaded staged rows: %w", err)
	}
	if err := replayTailSegments(ctx, st, dataRemote, logger); err != nil {
		return ExportReport{}, fmt.Errorf("replay tail segments: %w", err)
	}

	targetRepo, err := resolveExportRepo(ctx, st, requestedRepo, repoSpecified)
	if err != nil {
		return ExportReport{}, err
	}
	objs, err := st.ActiveRemoteObjects(ctx, &targetRepo)
	if err != nil {
		return ExportReport{}, err
	}

	if err := initResticRepoLayout(destDir); err != nil {
		return ExportReport{}, err
	}

	var report ExportReport
	if err := exportObjectsFromSegments(ctx, destDir, dataRemote, objs, &report, logger); err != nil {
		return report, err
	}
	return report, nil
}

func exportFromLocalDataDir(
	ctx context.Context,
	destDir string,
	requestedRepo string,
	repoSpecified bool,
	dataDir string,
	dataRemote remote.RemoteStore,
	logger *slog.Logger,
) (ExportReport, error) {
	dbPath := filepath.Join(dataDir, "meta.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return ExportReport{}, fmt.Errorf("local metadata database not found at %s", dbPath)
	}

	lock, err := store.AcquireLock(dataDir)
	if err != nil {
		return ExportReport{}, err
	}
	defer func() { _ = lock.Release() }()

	st, err := store.Open(dataDir)
	if err != nil {
		return ExportReport{}, err
	}
	defer func() { _ = st.Close() }()

	targetRepo, err := resolveExportRepo(ctx, st, requestedRepo, repoSpecified)
	if err != nil {
		return ExportReport{}, err
	}
	objs, err := st.ActiveAllObjects(ctx, &targetRepo)
	if err != nil {
		return ExportReport{}, err
	}

	if err := initResticRepoLayout(destDir); err != nil {
		return ExportReport{}, err
	}

	var (
		report       ExportReport
		remoteNeeded []store.ObjectRecord
	)
	for _, rec := range objs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		dstPath, err := exportObjectPath(destDir, rec.Type, rec.Name)
		if err != nil {
			return report, err
		}
		if copied, err := tryCopyVerifiedLocalObject(st, rec, dstPath); err != nil {
			return report, err
		} else if copied {
			report.ObjectsExported++
			report.BytesExported += rec.Size
			report.LocalHits++
			continue
		}
		if rec.SyncState != "REMOTE" || rec.SegID == "" {
			return report, fmt.Errorf("local-only object %s/%s missing or corrupt in %s", rec.Type, rec.Name, dataDir)
		}
		remoteNeeded = append(remoteNeeded, rec)
	}

	if len(remoteNeeded) > 0 {
		if dataRemote == nil {
			return report, fmt.Errorf("--data-remote is required to export %d non-local object(s)", len(remoteNeeded))
		}
		if err := exportObjectsFromSegments(ctx, destDir, dataRemote, remoteNeeded, &report, logger); err != nil {
			return report, err
		}
	}
	return report, nil
}

func tryCopyVerifiedLocalObject(st *store.Store, rec store.ObjectRecord, dstPath string) (bool, error) {
	candidates := make([]string, 0, 3)
	if format.IsPinnedMetadata(rec.Type) {
		candidates = append(candidates, st.MetaPath(rec.Repo, rec.Type, rec.SHA256))
	}
	if rec.StagingName != "" {
		candidates = append(candidates, st.StagingPath(rec.StagingName))
	}
	if rec.Type == format.TypeData {
		candidates = append(candidates, st.CachePath(rec.Name))
	}

	for _, srcPath := range candidates {
		f, err := os.Open(srcPath)
		if err != nil {
			continue
		}
		info, serr := f.Stat()
		if serr != nil || info.IsDir() || info.Size() != rec.Size {
			_ = f.Close()
			continue
		}
		werr := writeVerifiedExportFile(dstPath, f, uint64(rec.Size), rec.SHA256)
		_ = f.Close()
		if werr == nil {
			return true, nil
		}
		if errors.Is(werr, errExportDestIO) {
			return false, werr
		}
	}
	return false, nil
}

func exportObjectsFromSegments(
	ctx context.Context,
	destDir string,
	dataRemote remote.RemoteStore,
	objs []store.ObjectRecord,
	report *ExportReport,
	logger *slog.Logger,
) error {
	bySeg := make(map[string]map[string]store.ObjectRecord)
	for _, rec := range objs {
		if rec.SegID == "" {
			return fmt.Errorf("active object %s/%s has no backing segment", rec.Type, rec.Name)
		}
		m := bySeg[rec.SegID]
		if m == nil {
			m = make(map[string]store.ObjectRecord)
			bySeg[rec.SegID] = m
		}
		m[store.ObjectKey(rec.Repo, rec.Type, rec.Name)] = rec
	}

	segIDs := make([]string, 0, len(bySeg))
	for segID := range bySeg {
		segIDs = append(segIDs, segID)
	}
	sort.Strings(segIDs)

	for _, segID := range segIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		needed := bySeg[segID]
		if err := streamExportSegment(ctx, destDir, dataRemote, segID, needed, report); err != nil {
			return err
		}
		logger.Debug("exported objects from segment", "seg_id", segID)
	}
	return nil
}

func streamExportSegment(
	ctx context.Context,
	destDir string,
	dataRemote remote.RemoteStore,
	segID string,
	needed map[string]store.ObjectRecord,
	report *ExportReport,
) error {
	rc, _, err := dataRemote.GetStream(ctx, "/segments/"+segID+".seg")
	if err != nil {
		return fmt.Errorf("stream segment %s: %w", segID, err)
	}
	defer func() { _ = rc.Close() }()
	report.RemoteSegments++

	var offset int64
	for len(needed) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, rerr := format.ReadRSEGHeader(rc)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read RSEG header in %s at offset %d: %w", segID, offset, rerr)
		}
		if hdr.PayloadLen > math.MaxInt64 {
			return fmt.Errorf("segment %s record at offset %d exceeds int64 length", segID, offset)
		}

		name := format.ObjectNameFromDigest(hdr.Type, hdr.SHA256)
		key := store.ObjectKey(hdr.Repo, hdr.Type, name)
		hdrSize := int64(hdr.HeaderSize())
		payloadOffset := offset + hdrSize

		rec, want := needed[key]
		if want && rec.PayloadOffset == payloadOffset && uint64(rec.Size) == hdr.PayloadLen && rec.SHA256 == hdr.SHA256 {
			dstPath, err := exportObjectPath(destDir, rec.Type, rec.Name)
			if err != nil {
				return err
			}
			if err := writeVerifiedExportFile(dstPath, rc, hdr.PayloadLen, hdr.SHA256); err != nil {
				return fmt.Errorf("export %s from %s: %w", key, segID, err)
			}
			delete(needed, key)
			report.ObjectsExported++
			report.BytesExported += rec.Size
		} else {
			if _, err := io.CopyN(io.Discard, rc, int64(hdr.PayloadLen)); err != nil {
				return fmt.Errorf("skip record %s in %s: %w", key, segID, err)
			}
		}

		offset += hdrSize + int64(hdr.PayloadLen)
	}

	if len(needed) > 0 {
		return fmt.Errorf("segment %s ended with %d expected object(s) missing", segID, len(needed))
	}
	return nil
}

func exportFromRawSegments(
	ctx context.Context,
	destDir string,
	targetRepo string,
	repoSpecified bool,
	dataRemote remote.RemoteStore,
	logger *slog.Logger,
) (ExportReport, error) {
	logger.Warn("exporting from raw segments cannot observe metadata tombstones; previously deleted snapshots and objects in uncompacted segments may reappear")
	entries, err := dataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return ExportReport{}, fmt.Errorf("list remote /segments/: %w", err)
	}

	var segIDs []string
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name, ".seg") {
			continue
		}
		segID := strings.TrimSuffix(ent.Name, ".seg")
		if _, err := format.ParseULIDTime(segID); err != nil {
			logger.Warn("skipping non-ULID segment file", "file", ent.Name)
			continue
		}
		segIDs = append(segIDs, segID)
	}
	sort.Strings(segIDs)

	_, destStatErr := os.Stat(destDir)
	destPreExisted := destStatErr == nil

	var (
		report            ExportReport
		exported          = make(map[string]int64)
		seenRepos         = make(map[string]struct{})
		hasNonRootRepo    bool
		layoutInitialized bool
	)

	for _, segID := range segIDs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		rc, _, err := dataRemote.GetStream(ctx, "/segments/"+segID+".seg")
		if err != nil {
			return report, fmt.Errorf("stream segment %s: %w", segID, err)
		}
		report.RemoteSegments++

		var offset int64
		for {
			if ctx.Err() != nil {
				_ = rc.Close()
				return report, ctx.Err()
			}
			hdr, rerr := format.ReadRSEGHeader(rc)
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				if ctx.Err() != nil {
					_ = rc.Close()
					return report, ctx.Err()
				}
				logger.Warn("truncated/corrupt RSEG header during raw export", "seg_id", segID, "offset", offset, "err", rerr)
				report.Warnings++
				break
			}
			if hdr.PayloadLen > math.MaxInt64 {
				logger.Warn("invalid payload length during raw export", "seg_id", segID, "offset", offset)
				report.Warnings++
				break
			}

			seenRepos[hdr.Repo] = struct{}{}
			if hdr.Repo != "" {
				hasNonRootRepo = true
			}

			name := format.ObjectNameFromDigest(hdr.Type, hdr.SHA256)
			hdrSize := int64(hdr.HeaderSize())
			if hdr.Repo != targetRepo || (!repoSpecified && hasNonRootRepo) {
				if _, err := io.CopyN(io.Discard, rc, int64(hdr.PayloadLen)); err != nil {
					if ctx.Err() != nil {
						_ = rc.Close()
						return report, ctx.Err()
					}
					logger.Warn("truncated skipped-repo payload during raw export", "seg_id", segID, "repo", hdr.Repo, "err", err)
					report.Warnings++
					break
				}
				offset += hdrSize + int64(hdr.PayloadLen)
				continue
			}
			if !layoutInitialized {
				if err := initResticRepoLayout(destDir); err != nil {
					_ = rc.Close()
					return report, err
				}
				layoutInitialized = true
			}
			key := string(hdr.Type) + "/" + name
			dstPath, err := exportObjectPath(destDir, hdr.Type, name)
			if err != nil {
				_ = rc.Close()
				return report, err
			}

			if _, seen := exported[key]; seen && hdr.Type != format.TypeConfig {
				if _, err := io.CopyN(io.Discard, rc, int64(hdr.PayloadLen)); err != nil {
					if ctx.Err() != nil {
						_ = rc.Close()
						return report, ctx.Err()
					}
					logger.Warn("truncated duplicate payload during raw export", "seg_id", segID, "key", key, "err", err)
					report.Warnings++
					break
				}
				offset += hdrSize + int64(hdr.PayloadLen)
				continue
			}

			if err := writeVerifiedExportFile(dstPath, rc, hdr.PayloadLen, hdr.SHA256); err != nil {
				if ctx.Err() != nil {
					_ = rc.Close()
					return report, ctx.Err()
				}
				if errors.Is(err, errExportDestIO) {
					_ = rc.Close()
					return report, fmt.Errorf("write %s: %w", dstPath, err)
				}
				logger.Warn("corrupt/truncated payload during raw export", "seg_id", segID, "key", key, "err", err)
				report.Warnings++
				break
			}

			if prevSize, seen := exported[key]; seen {
				report.BytesExported += int64(hdr.PayloadLen) - prevSize
			} else {
				report.ObjectsExported++
				report.BytesExported += int64(hdr.PayloadLen)
			}
			exported[key] = int64(hdr.PayloadLen)
			offset += hdrSize + int64(hdr.PayloadLen)
		}
		_ = rc.Close()
	}

	if !repoSpecified && hasNonRootRepo {
		if layoutInitialized {
			cleanupExportDest(destDir, destPreExisted)
		}
		repos := make([]string, 0, len(seenRepos))
		for r := range seenRepos {
			repos = append(repos, r)
		}
		sort.Strings(repos)
		return ExportReport{}, formatAmbiguousRepoError(repos)
	}
	if !layoutInitialized {
		if err := initResticRepoLayout(destDir); err != nil {
			return ExportReport{}, err
		}
	}

	return report, nil
}

func cleanupExportDest(destDir string, preExisted bool) {
	if !preExisted {
		_ = os.RemoveAll(destDir)
		return
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		_ = os.RemoveAll(filepath.Join(destDir, ent.Name()))
	}
}

func writeVerifiedExportFile(dstPath string, r io.Reader, expectedLen uint64, expectedSHA [32]byte) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	tmpPath := filepath.Join(filepath.Dir(dstPath), ".tmp-"+format.NewULID())
	defer func() { _ = os.Remove(tmpPath) }()

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	if expectedLen == 0 {
		if sha256.Sum256(nil) != expectedSHA {
			_ = f.Close()
			return errors.New("zero-byte digest mismatch")
		}
	} else {
		if err := copyAndVerifyPayload(destErrorWriter{w: f}, r, expectedLen, expectedSHA); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	return nil
}
