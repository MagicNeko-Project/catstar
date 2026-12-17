package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
	"github.com/MagicNeko-Project/segproxy/internal/proxy"
	"github.com/MagicNeko-Project/segproxy/internal/remote"
	"github.com/MagicNeko-Project/segproxy/internal/store"
)

// The admin API is the daemon's control endpoint on a Unix socket. Each
// answer is one JSON object: a report on success, an adminFailure otherwise.
// The commands print the same report types, so a command's output is the
// same whether the daemon produced it or the command did.

type flushReport struct {
	CatalogBackupSequence uint64 `json:"catalog_backup_sequence"`
}

// undeleteReport and deleteRepoReport carry a nil CatalogBackupSequence when
// the command published no catalog backup: an undelete found nothing to
// change, or the command ran directly on a data directory without a data
// remote.
type undeleteReport struct {
	ObjectsUndeleted      int64   `json:"objects_undeleted"`
	CatalogBackupSequence *uint64 `json:"catalog_backup_sequence"`
}

type deleteRepoReport struct {
	Repo                  string  `json:"repo"`
	ObjectsTombstoned     int64   `json:"objects_tombstoned"`
	ResticLocksRemoved    int     `json:"restic_locks_removed"`
	CatalogBackupSequence *uint64 `json:"catalog_backup_sequence"`
}

type statusReport struct {
	Degraded              bool               `json:"degraded"`
	DataRemote            proxy.RemoteHealth `json:"data_remote"`
	CatalogRemote         proxy.RemoteHealth `json:"catalog_remote"`
	PinnedObjectsMissing  int                `json:"pinned_objects_missing"`
	CatalogBackupSequence uint64             `json:"catalog_backup_sequence"`
	Segments              int                `json:"segments"`
	StagedBytes           int64              `json:"staged_bytes"`
	StagingCapBytes       int64              `json:"staging_cap_bytes"`
	CacheBytes            int64              `json:"cache_bytes"`
}

type adminFailure struct {
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"`
}

// undeleteObjects undeletes the matching objects. With a flusher it also
// publishes a catalog backup that records the change.
func undeleteObjects(ctx context.Context, st *store.Store, flusher *proxy.Flusher, repoFilter *string, sinceUnix int64, types []format.ObjectType) (undeleteReport, error) {
	undeleted, err := st.Undelete(ctx, repoFilter, sinceUnix, types)
	if err != nil {
		return undeleteReport{}, err
	}
	report := undeleteReport{ObjectsUndeleted: undeleted}
	if undeleted == 0 || flusher == nil {
		return report, nil
	}
	flusher.MarkMetaDirty()
	report.CatalogBackupSequence, err = publishCatalogBackup(ctx, st, flusher)
	return report, err
}

// deleteRepository tombstones every object of repo and removes its restic
// locks. With a flusher it also publishes a catalog backup that records the
// change.
func deleteRepository(ctx context.Context, st *store.Store, flusher *proxy.Flusher, repo string) (deleteRepoReport, error) {
	deleted, err := st.DeleteRepo(ctx, repo, time.Now().Unix())
	if err != nil {
		return deleteRepoReport{}, err
	}
	if flusher != nil {
		flusher.MarkMetaDirty()
	}
	report := deleteRepoReport{Repo: repo, ObjectsTombstoned: deleted.Tombstoned}
	report.ResticLocksRemoved, err = st.RemoveRepoLocks(repo)
	if err != nil {
		return report, fmt.Errorf("the repository is deleted in the catalog, but its restic locks could not be removed: %w", err)
	}
	if flusher == nil {
		return report, nil
	}
	report.CatalogBackupSequence, err = publishCatalogBackup(ctx, st, flusher)
	return report, err
}

// errChangeNotPublished marks a catalog change that was committed locally but
// could not be published; repeating the command would not help.
var errChangeNotPublished = errors.New("the change is recorded in the catalog but no catalog backup was published")

func publishCatalogBackup(ctx context.Context, st *store.Store, flusher *proxy.Flusher) (*uint64, error) {
	if err := flusher.PublishMetaIfDirty(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", errChangeNotPublished, err)
	}
	// The publish has completed and cannot be undone, so a cancellation that
	// arrives now must not turn its report into a failure.
	sequence, err := st.MetaSeq(context.WithoutCancel(ctx))
	if err != nil {
		return nil, fmt.Errorf("read catalog backup sequence: %w", err)
	}
	return &sequence, nil
}

func buildAdminMux(
	st *store.Store,
	dataRemote remote.RemoteStore,
	catalogRemote remote.RemoteStore,
	catalogBackupKey []byte,
	cacheMgr *proxy.CacheManager,
	staging *proxy.StagingBudget,
	pins *proxy.ReaderPins,
	flusher *proxy.Flusher,
	compactor *proxy.Compactor,
) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /flush", func(w http.ResponseWriter, r *http.Request) {
		if err := flusher.FlushAndPublish(r.Context()); err != nil {
			writeAdminFailure(w, err)
			return
		}
		sequence, err := st.MetaSeq(context.WithoutCancel(r.Context()))
		if err != nil {
			writeAdminFailure(w, fmt.Errorf("read catalog backup sequence: %w", err))
			return
		}
		writeAdminReport(w, flushReport{CatalogBackupSequence: sequence})
	})
	mux.HandleFunc("POST /compact", func(w http.ResponseWriter, r *http.Request) {
		report, err := compactor.CompactOnceReport(r.Context())
		if err != nil {
			writeAdminFailure(w, err)
			return
		}
		writeAdminReport(w, report)
	})
	mux.HandleFunc("POST /undelete", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		sinceUnix, err := parseSince(query.Get("since"))
		if err != nil {
			writeAdminFailure(w, usageErrorf("since: %v", err))
			return
		}
		types, err := parseObjectTypes(query.Get("type"))
		if err != nil {
			writeAdminFailure(w, usageErrorf("type: %v", err))
			return
		}
		var repoFilter *string
		if query.Has("repo") {
			repo := query.Get("repo")
			if err := format.ValidateRepoName(repo); err != nil {
				writeAdminFailure(w, usageErrorf("repo: %v", err))
				return
			}
			repoFilter = &repo
		}
		report, err := undeleteObjects(r.Context(), st, flusher, repoFilter, sinceUnix, types)
		if err != nil {
			writeAdminFailure(w, err)
			return
		}
		writeAdminReport(w, report)
	})
	mux.HandleFunc("POST /delete-repo", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if !query.Has("repo") {
			writeAdminFailure(w, usageErrorf("repo is required"))
			return
		}
		repo := query.Get("repo")
		if err := format.ValidateRepoName(repo); err != nil {
			writeAdminFailure(w, usageErrorf("repo: %v", err))
			return
		}
		report, err := deleteRepository(r.Context(), st, flusher, repo)
		if err != nil {
			writeAdminFailure(w, err)
			return
		}
		writeAdminReport(w, report)
	})
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, r *http.Request) {
		sampleCount, samplePct, err := parseSampleSpec(r.URL.Query().Get("sample"))
		if err != nil {
			writeAdminFailure(w, usageErrorf("sample: %v", err))
			return
		}
		report, err := proxy.Verify(r.Context(), proxy.VerifyConfig{
			Store:         st,
			DataRemote:    dataRemote,
			MetaRemote:    catalogRemote,
			MetaKey:       catalogBackupKey,
			Pins:          pins,
			SampleCount:   sampleCount,
			SamplePercent: samplePct,
		})
		if err != nil {
			writeAdminFailure(w, err)
			return
		}
		writeAdminReport(w, report)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		sequence, err := st.MetaSeq(r.Context())
		if err != nil {
			writeAdminFailure(w, fmt.Errorf("read catalog backup sequence: %w", err))
			return
		}
		segments, err := st.ActiveSegments(r.Context())
		if err != nil {
			writeAdminFailure(w, fmt.Errorf("count segments: %w", err))
			return
		}
		flusherStatus := flusher.StatusSnapshot()
		writeAdminReport(w, statusReport{
			Degraded:              flusherStatus.Degraded,
			DataRemote:            flusherStatus.DataRemote,
			CatalogRemote:         flusherStatus.MetaRemote,
			PinnedObjectsMissing:  flusherStatus.UnhydratedMetaCount,
			CatalogBackupSequence: sequence,
			Segments:              len(segments),
			StagedBytes:           staging.Used(),
			StagingCapBytes:       staging.Cap(),
			CacheBytes:            cacheMgr.CacheBytes(),
		})
	})
	return mux
}

func writeAdminReport(w http.ResponseWriter, report any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(report)
}

func writeAdminFailure(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if _, isUsage := errors.AsType[*usageError](err); isUsage {
		status = http.StatusBadRequest
	}
	if errors.Is(err, store.ErrRepoNotFound) {
		status = http.StatusNotFound
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(adminFailure{Error: err.Error(), Hint: hintFor(err)})
}

var (
	errNoDaemonListening = errors.New("no daemon is listening")
	errAdminSocketDenied = errors.New("permission denied")
)

// daemonError is a failure the daemon reported through the admin API.
type daemonError struct {
	message string
	hint    string
}

func (e *daemonError) Error() string { return e.message }

// adminClient talks to a running daemon over its admin socket.
type adminClient struct {
	socketPath string
	httpClient *http.Client
}

func newAdminClient(socketPath string) *adminClient {
	return &adminClient{socketPath: socketPath, httpClient: unixHTTPClient(socketPath)}
}

func unixHTTPClient(socketPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
}

// request sends one admin API request and decodes a successful answer into
// report. A refusal by the daemon is returned as a daemonError.
func (a *adminClient) request(ctx context.Context, method, endpoint string, query url.Values, report any) error {
	target := url.URL{Scheme: "http", Host: "unix", Path: endpoint, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return a.describeTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read daemon answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var failure adminFailure
		if json.Unmarshal(body, &failure) != nil || failure.Error == "" {
			return fmt.Errorf("daemon answered %s", resp.Status)
		}
		return &daemonError{message: failure.Error, hint: failure.Hint}
	}
	if err := json.Unmarshal(body, report); err != nil {
		return fmt.Errorf("decode daemon answer: %w", err)
	}
	return nil
}

func (a *adminClient) describeTransportError(err error) error {
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%w on %s", errNoDaemonListening, a.socketPath)
	}
	if errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("%w on admin socket %s", errAdminSocketDenied, a.socketPath)
	}
	// net/http wraps the cause with the placeholder request URL, which says
	// nothing an operator can act on.
	cause := err
	if urlError, ok := errors.AsType[*url.Error](err); ok {
		cause = urlError.Err
	}
	return fmt.Errorf("contact daemon: %w", cause)
}

// singleWriterHint leaves the recovery choice to the operator because the right
// option depends on which data directory should continue and what may be discarded.
const singleWriterHint = "the newest catalog backup on the catalog remote was not published from this data directory, or is unreadable; make sure only one daemon uses these remotes, then choose a recovery from 'Single writer' in the README. 'segproxy bootstrap' replaces this data directory's catalog and discards its staged objects"

// hintFor returns the next action to suggest for a failed operation, or ""
// when there is none. Command-line errors, admin API failures and the daemon's
// final log record all take their hint from here.
func hintFor(err error) string {
	if reported, ok := errors.AsType[*daemonError](err); ok {
		return reported.hint
	}
	switch {
	case errors.Is(err, errNoDaemonListening):
		return "check that the daemon is running and that --admin-sock is its admin socket; undelete, delete-repo and verify can also work on a stopped daemon with --data-dir"
	case errors.Is(err, errAdminSocketDenied):
		return "the admin socket is open only to the user the daemon runs as"
	case errors.Is(err, store.ErrNoCatalog):
		return "--data-dir must name the data directory of a stopped daemon"
	case errors.Is(err, store.ErrDataDirLocked):
		return "another segproxy process holds this data directory. undelete, delete-repo and verify can go through the running daemon instead: drop --data-dir and the remote flags. Other commands need that process stopped"
	case errors.Is(err, proxy.ErrNoCatalogBackup):
		return "check --data-remote and --catalog-remote; if every catalog backup is lost, --from-segments works from the segments alone, and deleted objects reappear"
	case errors.Is(err, store.ErrKeyRequired):
		return "give the key with --catalog-backup-key-file"
	case errors.Is(err, proxy.ErrExportRepoAmbiguous):
		return "pass --repo with one of these names, or --all-repos"
	case errors.Is(err, proxy.ErrExportNeedsDataRemote):
		return "add --data-remote so the missing objects can be read from it"
	case errors.Is(err, errChangeNotPublished) && errors.Is(err, proxy.ErrSplitBrainFence):
		return "the change exists only in this data directory's catalog, and a bootstrap would discard it: run the command again after recovering. " + singleWriterHint
	case errors.Is(err, proxy.ErrSplitBrainFence):
		return singleWriterHint
	case errors.Is(err, errChangeNotPublished):
		return "do not repeat the command; the daemon publishes a catalog backup of the change once it can"
	}
	return ""
}
