package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

var errExportDestIO = errors.New("export destination")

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
	AllRepos      bool
	DataRemote    remote.RemoteStore
	MetaRemote    remote.RemoteStore
	MetaKey       []byte
	DataDir       string
	FromSegments  bool
	Resume        bool
	Logger        *slog.Logger
}

// ExportReport summarizes objects written during an export operation.
type ExportReport struct {
	Repos           []string `json:"repos,omitempty"`
	ObjectsExported int64    `json:"objects_exported"`
	BytesExported   int64    `json:"bytes_exported"`
	SkippedExisting int64    `json:"objects_already_present"`
	LocalHits       int64    `json:"objects_from_data_dir"`
	RemoteSegments  int      `json:"segments_read"`
	Warnings        int      `json:"segments_with_warnings"`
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
		return ExportReport{}, errors.New("export needs a destination directory")
	}
	if cfg.FromSegments && cfg.DataDir != "" {
		return ExportReport{}, errors.New("export from segments cannot use a data directory")
	}
	if cfg.FromSegments && cfg.Resume {
		return ExportReport{}, errors.New("export from segments cannot resume")
	}
	if cfg.DataRemote == nil && cfg.DataDir == "" {
		return ExportReport{}, errors.New("export needs a data remote or a data directory")
	}
	if len(cfg.MetaKey) != 0 && len(cfg.MetaKey) != store.MetaKeySize {
		return ExportReport{}, fmt.Errorf("catalog backup key must be %d bytes, got %d", store.MetaKeySize, len(cfg.MetaKey))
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
	if cfg.AllRepos && repoSpecified {
		return ExportReport{}, errors.New("export of all repositories cannot name one repository")
	}
	if err := format.ValidateRepoName(cfg.Repo); err != nil {
		return ExportReport{}, fmt.Errorf("repository %q: %w", cfg.Repo, err)
	}
	if err := validateDestDir(cfg.DestDir, cfg.Resume, cfg.AllRepos); err != nil {
		return ExportReport{}, err
	}

	if cfg.FromSegments {
		return exportFromRawSegments(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.AllRepos, cfg.DataRemote, logger)
	}
	if cfg.DataDir != "" {
		return exportFromLocalDataDir(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.AllRepos, cfg.DataDir, cfg.DataRemote, cfg.Resume, logger)
	}
	return exportFromRemoteMeta(ctx, cfg.DestDir, cfg.Repo, repoSpecified, cfg.AllRepos, cfg.DataRemote, metaRemote, cfg.MetaKey, cfg.Resume, logger)
}

// ErrExportNeedsDataRemote indicates an export from a data directory alone that
// needs objects the data directory no longer holds.
var ErrExportNeedsDataRemote = errors.New("the data directory no longer holds every object to export")

// ErrExportRepoAmbiguous indicates an export that named no repository although several exist.
var ErrExportRepoAmbiguous = errors.New("more than one repository could be exported")

func formatAmbiguousRepoError(repos []string) error {
	formatted := make([]string, len(repos))
	for i, r := range repos {
		if r == "" {
			formatted[i] = `"" (root)`
		} else {
			formatted[i] = r
		}
	}
	return fmt.Errorf("%w: %s", ErrExportRepoAmbiguous, strings.Join(formatted, ", "))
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

func validateDestDir(destDir string, resume, allRepos bool) error {
	info, err := os.Stat(destDir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("destination %s exists and is not a directory", destDir)
		}
		entries, rerr := os.ReadDir(destDir)
		if rerr != nil {
			return fmt.Errorf("read destination directory %s: %w", destDir, rerr)
		}
		if len(entries) == 0 {
			return nil
		}
		if !resume {
			return fmt.Errorf("destination directory %s must be empty", destDir)
		}
		maxRepoDepth := 0
		if allRepos {
			maxRepoDepth = 2
		}
		return validateResumeDir(destDir, 0, maxRepoDepth)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination directory %s: %w", destDir, err)
	}
	return nil
}

func validateResumeDir(dir string, depth, maxRepoDepth int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read destination directory %s: %w", dir, err)
	}
	for _, ent := range entries {
		name := ent.Name()
		switch name {
		case "data", "index", "keys", "locks", "snapshots":
			if !ent.IsDir() {
				return fmt.Errorf("cannot resume export into %s: %s is not a directory", dir, name)
			}
		case "config":
			if ent.IsDir() {
				return fmt.Errorf("cannot resume export into %s: config is a directory", dir)
			}
		default:
			if strings.HasPrefix(name, ".tmp-") && !ent.IsDir() {
				continue
			}
			if depth < maxRepoDepth && ent.IsDir() && !strings.Contains(name, "/") && format.ValidateRepoName(name) == nil {
				if err := validateResumeDir(filepath.Join(dir, name), depth+1, maxRepoDepth); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("cannot resume export into %s: unexpected entry %q (not a restic repository)", dir, name)
		}
	}
	return nil
}

func verifyAllReposResumeConfigMatch(destDir string, repos []string, objs []store.ObjectRecord) error {
	byRepo := make(map[string][]store.ObjectRecord, len(repos))
	for _, rec := range objs {
		byRepo[rec.Repo] = append(byRepo[rec.Repo], rec)
	}
	for _, repo := range repos {
		if err := verifyResumeConfigMatch(repoDestDir(destDir, true, repo), byRepo[repo]); err != nil {
			return err
		}
	}
	return nil
}

func verifyResumeConfigMatch(destDir string, objs []store.ObjectRecord) error {
	cfgPath := filepath.Join(destDir, "config")
	info, err := os.Stat(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: inspect %s: %w", errExportDestIO, cfgPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: %s is a directory", errExportDestIO, cfgPath)
	}

	for _, rec := range objs {
		if rec.Type != format.TypeConfig {
			continue
		}
		matches, _, verr := verifyExistingExportFile(cfgPath, rec.Size, rec.SHA256)
		if verr != nil {
			return verr
		}
		if !matches {
			return fmt.Errorf("destination %s already contains a different repository config; refusing to resume into a mismatched repository", destDir)
		}
		return nil
	}
	return fmt.Errorf("destination %s already contains a config file, but source repository has no config; refusing to resume", destDir)
}

func verifyExistingExportFile(dstPath string, expectedSize int64, expectedSHA [32]byte) (matches bool, exists bool, err error) {
	f, err := os.Open(dstPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("%w: open %s: %w", errExportDestIO, dstPath, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return false, true, fmt.Errorf("%w: inspect %s: %w", errExportDestIO, dstPath, err)
	}
	if info.IsDir() {
		return false, true, fmt.Errorf("%w: %s is a directory", errExportDestIO, dstPath)
	}
	if info.Size() != expectedSize {
		return false, true, nil
	}

	hasher := sha256.New()
	bufPtr := getIOBuf()
	_, copyErr := io.CopyBuffer(hasher, f, *bufPtr)
	putIOBuf(bufPtr)
	if copyErr != nil {
		return false, true, fmt.Errorf("%w: read %s: %w", errExportDestIO, dstPath, copyErr)
	}
	return subtleEqualHash(hasher.Sum(nil), expectedSHA[:]), true, nil
}

func purgeExportTempFiles(destDir string) {
	_ = filepath.WalkDir(destDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			_ = os.Remove(p)
		}
		return nil
	})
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

func repoDestDir(destDir string, allRepos bool, repo string) string {
	if !allRepos || repo == "" {
		return destDir
	}
	return filepath.Join(destDir, filepath.FromSlash(repo))
}

func exportObjectPath(destDir string, allRepos bool, repo string, objType format.ObjectType, name string) (string, error) {
	base := repoDestDir(destDir, allRepos, repo)
	if objType == format.TypeConfig {
		return filepath.Join(base, "config"), nil
	}
	if objType == format.TypeData {
		if len(name) < 2 {
			return "", fmt.Errorf("invalid data pack name %q", name)
		}
		return filepath.Join(base, "data", name[:2], name), nil
	}
	return filepath.Join(base, string(objType), name), nil
}

func initExportLayouts(destDir string, allRepos bool, repos []string) error {
	if !allRepos {
		return initResticRepoLayout(destDir)
	}
	if len(repos) == 0 {
		if err := os.MkdirAll(destDir, 0o750); err != nil {
			return fmt.Errorf("%w: create %s: %w", errExportDestIO, destDir, err)
		}
		return nil
	}
	for _, repo := range repos {
		if err := initResticRepoLayout(repoDestDir(destDir, true, repo)); err != nil {
			return err
		}
	}
	return nil
}

func exportFromRemoteMeta(
	ctx context.Context,
	destDir string,
	requestedRepo string,
	repoSpecified bool,
	allRepos bool,
	dataRemote remote.RemoteStore,
	metaRemote remote.RemoteStore,
	metaKey []byte,
	resume bool,
	logger *slog.Logger,
) (ExportReport, error) {
	workDir, err := os.MkdirTemp("", "segproxy-export-*")
	if err != nil {
		return ExportReport{}, fmt.Errorf("create temporary export directory: %w", err)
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
		return ExportReport{}, fmt.Errorf("drop staged objects that were never flushed: %w", err)
	}
	segmentsWithWarnings, err := replayTailSegments(ctx, st, dataRemote, logger)
	if err != nil {
		return ExportReport{}, fmt.Errorf("add segments newer than the catalog backup: %w", err)
	}

	var (
		exportedRepos []string
		objs          []store.ObjectRecord
	)
	if allRepos {
		exportedRepos, err = st.ListRepos(ctx)
		if err != nil {
			return ExportReport{}, err
		}
		objs, err = st.ActiveRemoteObjects(ctx, nil)
		if err != nil {
			return ExportReport{}, err
		}
		if resume {
			if err := verifyAllReposResumeConfigMatch(destDir, exportedRepos, objs); err != nil {
				return ExportReport{}, err
			}
		}
	} else {
		targetRepo, rerr := resolveExportRepo(ctx, st, requestedRepo, repoSpecified)
		if rerr != nil {
			return ExportReport{}, rerr
		}
		objs, err = st.ActiveRemoteObjects(ctx, &targetRepo)
		if err != nil {
			return ExportReport{}, err
		}
		if resume {
			if err := verifyResumeConfigMatch(destDir, objs); err != nil {
				return ExportReport{}, err
			}
		}
	}

	if err := initExportLayouts(destDir, allRepos, exportedRepos); err != nil {
		return ExportReport{}, err
	}
	if resume {
		purgeExportTempFiles(destDir)
	}

	report := ExportReport{Repos: exportedRepos, Warnings: segmentsWithWarnings}
	needed := objs
	if resume {
		needed = make([]store.ObjectRecord, 0, len(objs))
		for _, rec := range objs {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			dstPath, perr := exportObjectPath(destDir, allRepos, rec.Repo, rec.Type, rec.Name)
			if perr != nil {
				return report, perr
			}
			matches, exists, verr := verifyExistingExportFile(dstPath, rec.Size, rec.SHA256)
			if verr != nil {
				return report, verr
			}
			if matches {
				report.SkippedExisting++
				continue
			}
			if exists {
				logger.Warn("corrupt export file found", "path", dstPath)
			}
			needed = append(needed, rec)
		}
	}

	if err := exportObjectsFromSegments(ctx, destDir, allRepos, dataRemote, needed, &report, logger); err != nil {
		return report, err
	}
	return report, nil
}

func exportFromLocalDataDir(
	ctx context.Context,
	destDir string,
	requestedRepo string,
	repoSpecified bool,
	allRepos bool,
	dataDir string,
	dataRemote remote.RemoteStore,
	resume bool,
	logger *slog.Logger,
) (ExportReport, error) {
	dbPath := store.CatalogPath(dataDir)
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return ExportReport{}, fmt.Errorf("%w in %s", store.ErrNoCatalog, dataDir)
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

	var (
		exportedRepos []string
		objs          []store.ObjectRecord
	)
	if allRepos {
		exportedRepos, err = st.ListRepos(ctx)
		if err != nil {
			return ExportReport{}, err
		}
		objs, err = st.ActiveAllObjects(ctx, nil)
		if err != nil {
			return ExportReport{}, err
		}
		if resume {
			if err := verifyAllReposResumeConfigMatch(destDir, exportedRepos, objs); err != nil {
				return ExportReport{}, err
			}
		}
	} else {
		targetRepo, rerr := resolveExportRepo(ctx, st, requestedRepo, repoSpecified)
		if rerr != nil {
			return ExportReport{}, rerr
		}
		objs, err = st.ActiveAllObjects(ctx, &targetRepo)
		if err != nil {
			return ExportReport{}, err
		}
		if resume {
			if err := verifyResumeConfigMatch(destDir, objs); err != nil {
				return ExportReport{}, err
			}
		}
	}

	if err := initExportLayouts(destDir, allRepos, exportedRepos); err != nil {
		return ExportReport{}, err
	}
	if resume {
		purgeExportTempFiles(destDir)
	}

	var (
		report       = ExportReport{Repos: exportedRepos}
		remoteNeeded []store.ObjectRecord
	)
	for _, rec := range objs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		dstPath, err := exportObjectPath(destDir, allRepos, rec.Repo, rec.Type, rec.Name)
		if err != nil {
			return report, err
		}
		if resume {
			matches, exists, verr := verifyExistingExportFile(dstPath, rec.Size, rec.SHA256)
			if verr != nil {
				return report, verr
			}
			if matches {
				report.SkippedExisting++
				continue
			}
			if exists {
				logger.Warn("corrupt export file found", "path", dstPath)
			}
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
			return report, fmt.Errorf("object %s/%s exists only in %s and is missing or corrupt there", rec.Type, rec.Name, dataDir)
		}
		remoteNeeded = append(remoteNeeded, rec)
	}

	if len(remoteNeeded) > 0 {
		if dataRemote == nil {
			return report, fmt.Errorf("%w: %d objects", ErrExportNeedsDataRemote, len(remoteNeeded))
		}
		if err := exportObjectsFromSegments(ctx, destDir, allRepos, dataRemote, remoteNeeded, &report, logger); err != nil {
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
		vpr := newVerifyingPayloadReader(f, rec.Size, rec.SHA256, false)
		werr := writeExportFile(dstPath, vpr)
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
	allRepos bool,
	dataRemote remote.RemoteStore,
	objs []store.ObjectRecord,
	report *ExportReport,
	logger *slog.Logger,
) error {
	bySeg := make(map[string][]store.ObjectRecord)
	for _, rec := range objs {
		if rec.SegID == "" {
			return fmt.Errorf("object %s/%s is not in any segment", rec.Type, rec.Name)
		}
		bySeg[rec.SegID] = append(bySeg[rec.SegID], rec)
	}

	for _, segID := range slices.Sorted(maps.Keys(bySeg)) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stats, err := FetchSegmentObjects(ctx, dataRemote, segID, bySeg[segID], SegmentFetchOptions{}, func(rec store.ObjectRecord, payload io.Reader) error {
			dstPath, perr := exportObjectPath(destDir, allRepos, rec.Repo, rec.Type, rec.Name)
			if perr != nil {
				return perr
			}
			if werr := writeExportFile(dstPath, payload); werr != nil {
				return fmt.Errorf("export %s from segment %s: %w", store.ObjectLabel(rec.Repo, rec.Type, rec.Name), segID, werr)
			}
			report.ObjectsExported++
			report.BytesExported += rec.Size
			return nil
		})
		if stats.RangeRequests > 0 {
			report.RemoteSegments++
		}
		if err != nil {
			return err
		}
		logger.Debug("segment exported", "segment", segID, "range_requests", stats.RangeRequests)
	}
	return nil
}

func exportFromRawSegments(
	ctx context.Context,
	destDir string,
	targetRepo string,
	repoSpecified bool,
	allRepos bool,
	dataRemote remote.RemoteStore,
	logger *slog.Logger,
) (ExportReport, error) {
	logger.Warn("tombstones unavailable", "reason", "an export from segments reads no catalog backup, so deleted objects reappear")
	segIDs, err := ListSegmentIDs(ctx, dataRemote, logger)
	if err != nil {
		return ExportReport{}, err
	}

	_, destStatErr := os.Stat(destDir)
	destPreExisted := destStatErr == nil

	var (
		report           ExportReport
		exported         = make(map[string]int64)
		seenRepos        = make(map[string]struct{})
		initializedRepos = make(map[string]bool)
		hasNonRootRepo   bool
	)

	for _, segID := range segIDs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		scanStats, err := ScanSegment(ctx, dataRemote, segID, SegmentScanOptions{StopOnCorrupt: true}, func(rec SegmentRecord, payload io.Reader) error {
			seenRepos[rec.Repo] = struct{}{}
			if rec.Repo != "" {
				hasNonRootRepo = true
			}
			if !allRepos && (rec.Repo != targetRepo || (!repoSpecified && hasNonRootRepo)) {
				return nil
			}
			if !initializedRepos[rec.Repo] {
				if lerr := initResticRepoLayout(repoDestDir(destDir, allRepos, rec.Repo)); lerr != nil {
					return lerr
				}
				initializedRepos[rec.Repo] = true
			}

			key := store.ObjectKey(rec.Repo, rec.Type, rec.Name)
			if _, seen := exported[key]; seen && rec.Type != format.TypeConfig {
				return nil
			}
			dstPath, perr := exportObjectPath(destDir, allRepos, rec.Repo, rec.Type, rec.Name)
			if perr != nil {
				return perr
			}
			if werr := writeExportFile(dstPath, payload); werr != nil {
				return werr
			}

			if prevSize, seen := exported[key]; seen {
				report.BytesExported += rec.Size - prevSize
			} else {
				report.ObjectsExported++
				report.BytesExported += rec.Size
			}
			exported[key] = rec.Size
			return nil
		})
		if err != nil {
			return report, err
		}
		report.RemoteSegments++
		if scanStats.Warning != nil {
			logger.Warn("segment partly read", "segment", segID, "error", scanStats.Warning)
			report.Warnings++
		}
	}

	if allRepos {
		report.Repos = slices.Sorted(maps.Keys(seenRepos))
		if len(seenRepos) == 0 {
			if err := os.MkdirAll(destDir, 0o750); err != nil {
				return ExportReport{}, fmt.Errorf("%w: create %s: %w", errExportDestIO, destDir, err)
			}
		}
		return report, nil
	}

	if !repoSpecified && hasNonRootRepo {
		if len(initializedRepos) > 0 {
			cleanupExportDest(destDir, destPreExisted)
		}
		return ExportReport{}, formatAmbiguousRepoError(slices.Sorted(maps.Keys(seenRepos)))
	}
	if len(initializedRepos) == 0 {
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

func writeExportFile(dstPath string, payload io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	tmpPath := filepath.Join(filepath.Dir(dstPath), ".tmp-"+format.NewULID())
	defer func() { _ = os.Remove(tmpPath) }()

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	bufPtr := getIOBuf()
	_, copyErr := io.CopyBuffer(destErrorWriter{w: f}, payload, *bufPtr)
	putIOBuf(bufPtr)
	if copyErr != nil {
		_ = f.Close()
		return copyErr
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("%w: %w", errExportDestIO, err)
	}
	return nil
}
