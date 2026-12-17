package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

// VerifyConfig configures read-only remote inventory and random SHA-256 byte-range sampling.
type VerifyConfig struct {
	Store         *store.Store
	DataRemote    remote.RemoteStore
	MetaRemote    remote.RemoteStore
	MetaKey       []byte
	Pins          *ReaderPins
	SamplePercent float64
	SampleCount   int
}

// VerifyReport summarizes remote consistency and sample verification results.
type VerifyReport struct {
	ActiveSegments   int      `json:"segments_checked"`
	MissingSegments  []string `json:"missing_segments"`
	SizeMismatches   []string `json:"size_mismatches"`
	LatestMetaFile   string   `json:"catalog_backup_file,omitempty"`
	MetaVerified     bool     `json:"catalog_backup_verified"`
	MetaError        string   `json:"catalog_backup_error,omitempty"`
	SamplesAttempted int      `json:"samples_checked"`
	SamplesFailed    []string `json:"failed_samples"`
}

// HasProblems reports whether any check failed or could not be completed.
func (r VerifyReport) HasProblems() bool {
	catalogBackupUnverified := r.LatestMetaFile != "" && !r.MetaVerified
	return len(r.MissingSegments) > 0 || len(r.SizeMismatches) > 0 || len(r.SamplesFailed) > 0 || r.MetaError != "" || catalogBackupUnverified
}

// Verify performs read-only remote inventory verification and optional SHA-256 range sampling.
func Verify(ctx context.Context, cfg VerifyConfig) (VerifyReport, error) {
	if cfg.Store == nil || cfg.DataRemote == nil {
		return VerifyReport{}, errors.New("verify needs a catalog and a data remote")
	}
	metaRemote := cfg.MetaRemote
	if metaRemote == nil {
		metaRemote = cfg.DataRemote
	}

	// The problem lists start empty rather than nil so the report always encodes them as JSON arrays.
	report := VerifyReport{
		MissingSegments: []string{},
		SizeMismatches:  []string{},
		SamplesFailed:   []string{},
	}

	activeSegs, err := cfg.Store.ActiveSegments(ctx)
	if err != nil {
		return report, err
	}
	report.ActiveSegments = len(activeSegs)

	remoteSegEntries, err := cfg.DataRemote.List(ctx, "/segments")
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return report, fmt.Errorf("list segments on the data remote: %w", err)
	}
	remoteByID := make(map[string]remote.RemoteEntry, len(remoteSegEntries))
	for _, e := range remoteSegEntries {
		if before, ok := strings.CutSuffix(e.Name, ".seg"); ok {
			remoteByID[before] = e
		}
	}

	for _, seg := range activeSegs {
		ent, ok := remoteByID[seg.SegID]
		if !ok {
			report.MissingSegments = append(report.MissingSegments, seg.SegID)
			continue
		}
		if ent.Size >= 0 && ent.Size != seg.TotalBytes {
			report.SizeMismatches = append(report.SizeMismatches, fmt.Sprintf("%s (catalog %d bytes, remote %d bytes)", seg.SegID, seg.TotalBytes, ent.Size))
		}
	}

	// Verify latest remote meta snapshot readability/integrity (strictly read-only).
	metaEntries, merr := metaRemote.List(ctx, "/meta")
	if merr != nil && !errors.Is(merr, remote.ErrNotFound) {
		report.MetaError = merr.Error()
	} else if parsed := ParseMetaEntries(metaEntries); len(parsed) > 0 {
		latest := parsed[len(parsed)-1]
		report.LatestMetaFile = latest.Name
		tmpMeta := filepath.Join(cfg.Store.TmpDir(), "verify-"+format.NewULID()+"-"+latest.Name)
		tmpDB := filepath.Join(cfg.Store.TmpDir(), "verify-"+format.NewULID()+".db")
		defer func() {
			_ = os.Remove(tmpMeta)
			_ = os.Remove(tmpDB)
		}()
		if derr := downloadToFile(ctx, metaRemote, "/meta/"+latest.Name, tmpMeta); derr != nil {
			report.MetaError = derr.Error()
		} else if _, ierr := store.ImportSnapshot(ctx, tmpMeta, latest.Name, tmpDB, cfg.MetaKey); ierr != nil {
			report.MetaError = ierr.Error()
		} else {
			report.MetaVerified = true
		}
	} else {
		// No catalog backup is normal before the first publish, and a problem after it.
		publishedSequence, err := cfg.Store.MetaSeq(ctx)
		if err != nil {
			return report, err
		}
		if publishedSequence > 0 {
			report.MetaError = fmt.Sprintf("%s, although sequence %d was published", ErrNoCatalogBackup, publishedSequence)
		}
	}

	// Sample ACTIVE REMOTE objects directly from dataRemote bypassing local cache.
	if cfg.SampleCount > 0 || cfg.SamplePercent > 0 {
		objs, err := cfg.Store.ActiveRemoteObjects(ctx, nil)
		if err != nil {
			return report, err
		}
		k := cfg.SampleCount
		if cfg.SamplePercent > 0 {
			pctCount := int((float64(len(objs)) * cfg.SamplePercent) / 100.0)
			if pctCount < 1 && len(objs) > 0 {
				pctCount = 1
			}
			k = max(k, pctCount)
		}
		k = min(k, len(objs))
		if k > 0 {
			perm := rand.Perm(len(objs))
			for i := range k {
				if err := ctx.Err(); err != nil {
					return report, err
				}
				obj := objs[perm[i]]
				pinnedSegID := ""
				if cfg.Pins != nil && obj.Size > 0 {
					if cfg.Pins.Acquire(obj.SegID) {
						pinnedSegID = obj.SegID
					} else {
						refreshed, ok, lerr := cfg.Store.LookupActiveObject(ctx, obj.Repo, obj.Type, obj.Name)
						if lerr != nil || !ok || refreshed.SyncState != "REMOTE" || refreshed.SegID == "" {
							continue
						}
						obj = refreshed
						if obj.Size > 0 {
							if !cfg.Pins.Acquire(obj.SegID) {
								continue
							}
							pinnedSegID = obj.SegID
						}
					}
				}
				report.SamplesAttempted++
				verr := verifyRemoteObjectRange(ctx, cfg.DataRemote, obj)
				if pinnedSegID != "" {
					cfg.Pins.Release(pinnedSegID)
				}
				if verr != nil {
					report.SamplesFailed = append(report.SamplesFailed, fmt.Sprintf("%s: %v", store.ObjectLabel(obj.Repo, obj.Type, obj.Name), verr))
				}
			}
		}
	}

	// A check cut short by cancellation records its last read as a failure;
	// that is an interrupted run, not a problem found on the remotes.
	if err := ctx.Err(); err != nil {
		return report, err
	}
	return report, nil
}

func verifyRemoteObjectRange(ctx context.Context, dataRemote remote.RemoteStore, obj store.ObjectRecord) error {
	if obj.Size == 0 {
		if sha256.Sum256(nil) != obj.SHA256 {
			return errors.New("SHA-256 mismatch for an empty object")
		}
		return nil
	}
	rc, err := dataRemote.GetRange(ctx, "/segments/"+obj.SegID+".seg", obj.PayloadOffset, obj.PayloadOffset+obj.Size-1)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return copyAndVerifyPayload(io.Discard, rc, uint64(obj.Size), obj.SHA256)
}
