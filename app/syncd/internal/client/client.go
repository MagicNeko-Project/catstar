package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/config"
)

const (
	defaultHTTPTimeout           = 15 * time.Second
	conflictMarker               = ".sync-conflict-"
	maxPeerCompletionConcurrency = 8
	DefaultInspectLimit          = 50
	MaxSkippedEntries            = 100
)

// Client queries a running Syncthing instance over its local Unix control socket.
type Client struct {
	socketPath string
	apiKey     string
	httpClient *http.Client
}

// New constructs a Unix-socket Syncthing REST client. If apiKey is empty, the key
// is read from config.APIKeyPath(socketPath).
func New(socketPath, apiKey string) (*Client, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, errors.New("control socket path is empty")
	}
	if apiKey == "" {
		keyPath := config.APIKeyPath(socketPath)
		loaded, err := config.ReadSecretFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("load API key from %q: %w", keyPath, err)
		}
		apiKey = loaded
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}

	return &Client{
		socketPath: socketPath,
		apiKey:     apiKey,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   defaultHTTPTimeout,
		},
	}, nil
}

// SystemStatus reflects /rest/system/status.
type SystemStatus struct {
	MyID      string    `json:"myID"`
	Uptime    int64     `json:"uptime"`
	StartTime time.Time `json:"startTime"`
}

// SystemVersion reflects /rest/system/version.
type SystemVersion struct {
	Version     string `json:"version"`
	LongVersion string `json:"longVersion"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
}

// ConnectionInfo reflects one peer entry in /rest/system/connections.
type ConnectionInfo struct {
	Connected     bool      `json:"connected"`
	Paused        bool      `json:"paused"`
	Address       string    `json:"address"`
	Type          string    `json:"type"`
	ClientVersion string    `json:"clientVersion"`
	IsLocal       bool      `json:"isLocal"`
	InBytesTotal  int64     `json:"inBytesTotal"`
	OutBytesTotal int64     `json:"outBytesTotal"`
	StartedAt     time.Time `json:"startedAt"`
}

// ConnectionsResponse reflects /rest/system/connections.
type ConnectionsResponse struct {
	Connections map[string]ConnectionInfo `json:"connections"`
	Total       ConnectionInfo            `json:"total"`
}

// FolderConfigSummary reflects one folder entry in /rest/config/folders.
type FolderConfigSummary struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Path   string `json:"path"`
	Type   string `json:"type"`
	Paused bool   `json:"paused"`
}

// DeviceConfigSummary reflects one device entry in /rest/config/devices.
type DeviceConfigSummary struct {
	DeviceID  string `json:"deviceID"`
	Name      string `json:"name"`
	Paused    bool   `json:"paused"`
	Untrusted bool   `json:"untrusted"`
}

// FolderDBStatus reflects /rest/db/status?folder=<id> overlaid with config metadata.
type FolderDBStatus struct {
	ID                      string `json:"id"`
	Label                   string `json:"label,omitempty"`
	Path                    string `json:"path,omitempty"`
	Mode                    string `json:"mode,omitempty"`
	State                   string `json:"state"`
	Error                   string `json:"error,omitempty"`
	GlobalFiles             int64  `json:"globalFiles"`
	GlobalBytes             int64  `json:"globalBytes"`
	GlobalTotalItems        int64  `json:"globalTotalItems"`
	LocalFiles              int64  `json:"localFiles"`
	LocalBytes              int64  `json:"localBytes"`
	NeedFiles               int64  `json:"needFiles"`
	NeedBytes               int64  `json:"needBytes"`
	NeedTotalItems          int64  `json:"needTotalItems"`
	InSyncFiles             int64  `json:"inSyncFiles"`
	InSyncBytes             int64  `json:"inSyncBytes"`
	ReceiveOnlyTotalItems   int64  `json:"receiveOnlyTotalItems,omitempty"`
	ReceiveOnlyChangedBytes int64  `json:"receiveOnlyChangedBytes,omitempty"`
	Errors                  int64  `json:"errors"`
	PullErrors              int64  `json:"pullErrors"`
}

// NormalizeFolderMode maps Syncthing's API folder type to the YAML mode vocabulary.
func NormalizeFolderMode(syncthingType string) string {
	switch syncthingType {
	case "sendreceive":
		return config.FolderModeSync
	case "sendonly":
		return config.FolderModeSend
	case "receiveonly":
		return config.FolderModeReceive
	case "receiveencrypted":
		return config.FolderModeReceiveEncrypted
	default:
		return syncthingType
	}
}

// StatusReport aggregates overall node, connection, and per-folder status.
type StatusReport struct {
	DeviceID       string           `json:"device_id"`
	Version        string           `json:"version"`
	UptimeSeconds  int64            `json:"uptime_seconds"`
	ConnectedPeers int              `json:"connected_peers"`
	TotalPeers     int              `json:"total_peers"`
	InBytesTotal   int64            `json:"in_bytes_total"`
	OutBytesTotal  int64            `json:"out_bytes_total"`
	InBytesPerSec  *int64           `json:"in_bytes_per_sec,omitempty"`
	OutBytesPerSec *int64           `json:"out_bytes_per_sec,omitempty"`
	Folders        []FolderDBStatus `json:"folders"`
}

// PeerStatus describes a single remote peer's identity, live connection state, and sync completion.
type PeerStatus struct {
	Name          string    `json:"name"`
	DeviceID      string    `json:"device_id"`
	Connected     bool      `json:"connected"`
	Paused        bool      `json:"paused"`
	Untrusted     bool      `json:"untrusted,omitempty"`
	Address       string    `json:"address,omitempty"`
	Type          string    `json:"type,omitempty"`
	ClientVersion string    `json:"client_version,omitempty"`
	InBytesTotal  int64     `json:"in_bytes_total"`
	OutBytesTotal int64     `json:"out_bytes_total"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	Completion    float64   `json:"completion"`
	GlobalBytes   int64     `json:"global_bytes"`
	GlobalItems   int64     `json:"global_items"`
	NeedBytes     int64     `json:"need_bytes"`
	NeedItems     int64     `json:"need_items"`
	NeedDeletes   int64     `json:"need_deletes"`
	RemoteState   string    `json:"remote_state,omitempty"`
}

type dbCompletionResponse struct {
	Completion  float64 `json:"completion"`
	GlobalBytes int64   `json:"globalBytes"`
	NeedBytes   int64   `json:"needBytes"`
	GlobalItems int64   `json:"globalItems"`
	NeedItems   int64   `json:"needItems"`
	NeedDeletes int64   `json:"needDeletes"`
	RemoteState string  `json:"remoteState"`
}

// FolderTarget identifies a local folder to scan for Syncthing conflict files.
type FolderTarget struct {
	ID   string
	Path string
}

// ConflictFile describes a discovered Syncthing conflict copy on disk.
type ConflictFile struct {
	FolderID string    `json:"folder_id"`
	RelPath  string    `json:"rel_path"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mod_time"`
}

// SkippedFolder records a folder root or subpath that could not be scanned for
// conflicts (for example, unmounted or unreadable).
type SkippedFolder struct {
	FolderID string `json:"folder_id"`
	Path     string `json:"path"`
	Reason   string `json:"reason"`
}

// ConflictReport holds discovered conflict files and any unmounted/unreadable skipped paths.
type ConflictReport struct {
	Conflicts        []ConflictFile  `json:"conflicts"`
	Skipped          []SkippedFolder `json:"skipped,omitempty"`
	SkippedTruncated int             `json:"skipped_truncated,omitempty"`
}

// NeedItem describes one needed or locally changed file entry returned by Syncthing's DB API.
type NeedItem struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	Deleted bool   `json:"deleted"`
}

// FolderFileError describes a per-file sync failure from /rest/folder/errors.
type FolderFileError struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// FolderInspect holds live diagnostic details for a single folder.
type FolderInspect struct {
	ID                      string            `json:"id"`
	Label                   string            `json:"label,omitempty"`
	Path                    string            `json:"path,omitempty"`
	Mode                    string            `json:"mode,omitempty"`
	State                   string            `json:"state"`
	Paused                  bool              `json:"paused,omitempty"`
	Error                   string            `json:"error,omitempty"`
	NeedTotalItems          int64             `json:"need_total_items"`
	NeedBytes               int64             `json:"need_bytes"`
	Errors                  int64             `json:"errors"`
	ReceiveOnlyTotalItems   int64             `json:"receive_only_total_items,omitempty"`
	ReceiveOnlyChangedBytes int64             `json:"receive_only_changed_bytes,omitempty"`
	Progress                []NeedItem        `json:"progress,omitempty"`
	Queued                  []NeedItem        `json:"queued,omitempty"`
	Rest                    []NeedItem        `json:"rest,omitempty"`
	FileErrors              []FolderFileError `json:"file_errors,omitempty"`
	LocalChanged            []NeedItem        `json:"local_changed,omitempty"`
}

// InspectReport aggregates per-folder diagnostic details bounded by Limit.
type InspectReport struct {
	Limit   int             `json:"limit"`
	Folders []FolderInspect `json:"folders"`
}

type dbNeedResponse struct {
	Progress []NeedItem `json:"progress"`
	Queued   []NeedItem `json:"queued"`
	Rest     []NeedItem `json:"rest"`
}

type folderErrorsResponse struct {
	Folder string            `json:"folder"`
	Errors []FolderFileError `json:"errors"`
}

type dbLocalChangedResponse struct {
	Files []NeedItem `json:"files"`
}

// Status fetches system status, version, connection totals, and per-folder DB status.
func (c *Client) Status(ctx context.Context) (StatusReport, error) {
	var sys SystemStatus
	if err := c.getJSON(ctx, "/rest/system/status", &sys); err != nil {
		return StatusReport{}, err
	}

	var ver SystemVersion
	if err := c.getJSON(ctx, "/rest/system/version", &ver); err != nil {
		return StatusReport{}, err
	}

	var conns ConnectionsResponse
	if err := c.getJSON(ctx, "/rest/system/connections", &conns); err != nil {
		return StatusReport{}, err
	}

	var cfgFolders []FolderConfigSummary
	if err := c.getJSON(ctx, "/rest/config/folders", &cfgFolders); err != nil {
		return StatusReport{}, err
	}
	slices.SortFunc(cfgFolders, func(a, b FolderConfigSummary) int {
		return strings.Compare(a.ID, b.ID)
	})

	connectedPeers := 0
	totalPeers := 0
	for devID, info := range conns.Connections {
		if devID == sys.MyID {
			continue
		}
		totalPeers++
		if info.Connected {
			connectedPeers++
		}
	}

	folders := make([]FolderDBStatus, 0, len(cfgFolders))
	for _, f := range cfgFolders {
		mode := NormalizeFolderMode(f.Type)
		if f.Paused {
			folders = append(folders, FolderDBStatus{
				ID:    f.ID,
				Label: f.Label,
				Path:  f.Path,
				Mode:  mode,
				State: "paused",
			})
			continue
		}
		var dbStatus FolderDBStatus
		q := url.Values{}
		q.Set("folder", f.ID)
		if err := c.getJSON(ctx, "/rest/db/status?"+q.Encode(), &dbStatus); err != nil {
			if ctx.Err() != nil {
				return StatusReport{}, ctx.Err()
			}
			dbStatus.State = "error"
			dbStatus.Error = err.Error()
		} else if dbStatus.State == "" {
			dbStatus.State = "unknown"
		}
		dbStatus.ID = f.ID
		dbStatus.Label = f.Label
		dbStatus.Path = f.Path
		dbStatus.Mode = mode
		folders = append(folders, dbStatus)
	}

	return StatusReport{
		DeviceID:       sys.MyID,
		Version:        ver.Version,
		UptimeSeconds:  sys.Uptime,
		ConnectedPeers: connectedPeers,
		TotalPeers:     totalPeers,
		InBytesTotal:   conns.Total.InBytesTotal,
		OutBytesTotal:  conns.Total.OutBytesTotal,
		Folders:        folders,
	}, nil
}

// Peers returns live connection status for all configured remote devices.
func (c *Client) Peers(ctx context.Context) ([]PeerStatus, error) {
	var sys SystemStatus
	if err := c.getJSON(ctx, "/rest/system/status", &sys); err != nil {
		return nil, err
	}
	var devices []DeviceConfigSummary
	if err := c.getJSON(ctx, "/rest/config/devices", &devices); err != nil {
		return nil, err
	}
	var conns ConnectionsResponse
	if err := c.getJSON(ctx, "/rest/system/connections", &conns); err != nil {
		return nil, err
	}

	peers := make([]PeerStatus, 0, len(devices))
	for _, dev := range devices {
		if dev.DeviceID == sys.MyID {
			continue
		}
		conn := conns.Connections[dev.DeviceID]
		peers = append(peers, PeerStatus{
			Name:          dev.Name,
			DeviceID:      dev.DeviceID,
			Connected:     conn.Connected,
			Paused:        dev.Paused || conn.Paused,
			Untrusted:     dev.Untrusted,
			Address:       conn.Address,
			Type:          conn.Type,
			ClientVersion: conn.ClientVersion,
			InBytesTotal:  conn.InBytesTotal,
			OutBytesTotal: conn.OutBytesTotal,
			StartedAt:     conn.StartedAt,
		})
	}
	slices.SortFunc(peers, func(a, b PeerStatus) int {
		if cmpName := strings.Compare(a.Name, b.Name); cmpName != 0 {
			return cmpName
		}
		return strings.Compare(a.DeviceID, b.DeviceID)
	})

	if len(peers) > 0 {
		compCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		sem := make(chan struct{}, min(len(peers), maxPeerCompletionConcurrency))
		var (
			wg       sync.WaitGroup
			errMu    sync.Mutex
			firstErr error
		)
		recordErr := func(err error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
				cancel()
			}
			errMu.Unlock()
		}

	fanout:
		for i := range peers {
			if peers[i].Paused {
				peers[i].RemoteState = "paused"
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-compCtx.Done():
				break fanout
			}
			wg.Add(1)
			go func(idx int, deviceID string) {
				defer wg.Done()
				defer func() { <-sem }()
				if compCtx.Err() != nil {
					return
				}
				var comp dbCompletionResponse
				q := url.Values{}
				q.Set("device", deviceID)
				if err := c.getJSON(compCtx, "/rest/db/completion?"+q.Encode(), &comp); err != nil {
					if compCtx.Err() != nil || isHTTPStatus(err, http.StatusNotFound) {
						return
					}
					recordErr(err)
					return
				}
				peers[idx].Completion = comp.Completion
				peers[idx].GlobalBytes = comp.GlobalBytes
				peers[idx].GlobalItems = comp.GlobalItems
				peers[idx].NeedBytes = comp.NeedBytes
				peers[idx].NeedItems = comp.NeedItems
				peers[idx].NeedDeletes = comp.NeedDeletes
				peers[idx].RemoteState = comp.RemoteState
			}(i, peers[i].DeviceID)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if firstErr != nil {
			return nil, firstErr
		}
	}

	return peers, nil
}

// FolderTargets retrieves folder IDs and paths from the running Syncthing API.
func (c *Client) FolderTargets(ctx context.Context) ([]FolderTarget, error) {
	var cfgFolders []FolderConfigSummary
	if err := c.getJSON(ctx, "/rest/config/folders", &cfgFolders); err != nil {
		return nil, err
	}
	targets := make([]FolderTarget, 0, len(cfgFolders))
	for _, f := range cfgFolders {
		targets = append(targets, FolderTarget{ID: f.ID, Path: f.Path})
	}
	slices.SortFunc(targets, func(a, b FolderTarget) int {
		return strings.Compare(a.ID, b.ID)
	})
	return targets, nil
}

// Inspect queries folder status and selectively fetches needed files, per-file errors,
// and receive-only local changes only for folders with non-zero counts.
func (c *Client) Inspect(ctx context.Context, folderID string, limit int) (InspectReport, error) {
	if limit <= 0 {
		return InspectReport{}, errors.New("inspect limit must be greater than zero")
	}
	folderID = strings.TrimSpace(folderID)

	var cfgFolders []FolderConfigSummary
	if err := c.getJSON(ctx, "/rest/config/folders", &cfgFolders); err != nil {
		return InspectReport{}, err
	}
	slices.SortFunc(cfgFolders, func(a, b FolderConfigSummary) int {
		return strings.Compare(a.ID, b.ID)
	})

	selected := cfgFolders
	if folderID != "" {
		selected = nil
		for _, f := range cfgFolders {
			if f.ID == folderID {
				selected = []FolderConfigSummary{f}
				break
			}
		}
		if len(selected) == 0 {
			return InspectReport{}, fmt.Errorf("folder %q not found", folderID)
		}
	}

	report := InspectReport{
		Limit:   limit,
		Folders: make([]FolderInspect, 0, len(selected)),
	}

	for _, f := range selected {
		entry := FolderInspect{
			ID:     f.ID,
			Label:  f.Label,
			Path:   f.Path,
			Mode:   NormalizeFolderMode(f.Type),
			Paused: f.Paused,
		}
		if f.Paused {
			entry.State = "paused"
			report.Folders = append(report.Folders, entry)
			continue
		}

		var dbStatus FolderDBStatus
		statusQuery := url.Values{}
		statusQuery.Set("folder", f.ID)
		if err := c.getJSON(ctx, "/rest/db/status?"+statusQuery.Encode(), &dbStatus); err != nil {
			if ctx.Err() != nil {
				return InspectReport{}, ctx.Err()
			}
			entry.State = "error"
			entry.Error = err.Error()
			report.Folders = append(report.Folders, entry)
			continue
		}

		if dbStatus.State == "" {
			dbStatus.State = "unknown"
		}

		needItems := max(dbStatus.NeedTotalItems, dbStatus.NeedFiles)
		errCount := max(dbStatus.Errors, dbStatus.PullErrors)
		entry.State = dbStatus.State
		entry.Error = dbStatus.Error
		entry.NeedTotalItems = needItems
		entry.NeedBytes = dbStatus.NeedBytes
		entry.Errors = errCount
		entry.ReceiveOnlyTotalItems = dbStatus.ReceiveOnlyTotalItems
		entry.ReceiveOnlyChangedBytes = dbStatus.ReceiveOnlyChangedBytes

		pageQuery := url.Values{}
		pageQuery.Set("folder", f.ID)
		pageQuery.Set("page", "1")
		pageQuery.Set("perpage", strconv.Itoa(limit))
		encodedPageQuery := pageQuery.Encode()

		recordDetail404 := func(err error) {
			if entry.Error == "" {
				entry.Error = err.Error()
			}
		}

		if needItems > 0 {
			var needResp dbNeedResponse
			if err := c.getJSON(ctx, "/rest/db/need?"+encodedPageQuery, &needResp); err != nil {
				if !isHTTPStatus(err, http.StatusNotFound) {
					return InspectReport{}, err
				}
				recordDetail404(err)
			} else {
				entry.Progress = needResp.Progress
				entry.Queued = needResp.Queued
				entry.Rest = needResp.Rest
			}
		}

		if errCount > 0 {
			var errResp folderErrorsResponse
			if err := c.getJSON(ctx, "/rest/folder/errors?"+encodedPageQuery, &errResp); err != nil {
				if !isHTTPStatus(err, http.StatusNotFound) {
					return InspectReport{}, err
				}
				recordDetail404(err)
			} else {
				entry.FileErrors = errResp.Errors
			}
		}

		if dbStatus.ReceiveOnlyTotalItems > 0 {
			var changedResp dbLocalChangedResponse
			if err := c.getJSON(ctx, "/rest/db/localchanged?"+encodedPageQuery, &changedResp); err != nil {
				if !isHTTPStatus(err, http.StatusNotFound) {
					return InspectReport{}, err
				}
				recordDetail404(err)
			} else {
				entry.LocalChanged = changedResp.Files
			}
		}

		report.Folders = append(report.Folders, entry)
	}

	return report, nil
}

// Rescan triggers a scan on one folder (optionally scoped to subpaths) or all folders
// when folderID is empty.
func (c *Client) Rescan(ctx context.Context, folderID string, subpaths []string) error {
	if folderID == "" && len(subpaths) > 0 {
		return errors.New("subpaths require a specific folder ID")
	}
	q := make(url.Values)
	if folderID != "" {
		q.Set("folder", folderID)
		for _, sub := range subpaths {
			q.Add("sub", sub)
		}
	}
	endpoint := "/rest/db/scan"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	return c.postEmpty(ctx, endpoint)
}

// Revert triggers /rest/db/revert for a receive or receive_encrypted folder after
// pre-validating folder existence, active running state, mode, and non-zero local changes.
// Returns (false, nil) without posting when there are no local changes to revert.
func (c *Client) Revert(ctx context.Context, folderID string) (bool, error) {
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		return false, errors.New("folder ID is required")
	}

	folder, err := c.lookupActiveFolder(ctx, folderID)
	if err != nil {
		return false, err
	}
	if folder.Type != "receiveonly" && folder.Type != "receiveencrypted" {
		return false, fmt.Errorf("folder %q has mode %q (revert requires %q or %q)",
			folderID, NormalizeFolderMode(folder.Type), config.FolderModeReceive, config.FolderModeReceiveEncrypted)
	}

	dbStatus, err := c.runningFolderDBStatus(ctx, folderID)
	if err != nil {
		return false, err
	}
	if dbStatus.ReceiveOnlyTotalItems == 0 {
		return false, nil
	}

	q := url.Values{}
	q.Set("folder", folderID)
	if err := c.postEmpty(ctx, "/rest/db/revert?"+q.Encode()); err != nil {
		return false, err
	}
	return true, nil
}

// Override triggers /rest/db/override for a send folder after pre-validating
// folder existence, active running state, and sendonly mode.
func (c *Client) Override(ctx context.Context, folderID string) error {
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		return errors.New("folder ID is required")
	}

	folder, err := c.lookupActiveFolder(ctx, folderID)
	if err != nil {
		return err
	}
	if folder.Type != "sendonly" {
		return fmt.Errorf("folder %q has mode %q (override requires %q)",
			folderID, NormalizeFolderMode(folder.Type), config.FolderModeSend)
	}

	if _, err := c.runningFolderDBStatus(ctx, folderID); err != nil {
		return err
	}

	q := url.Values{}
	q.Set("folder", folderID)
	return c.postEmpty(ctx, "/rest/db/override?"+q.Encode())
}

// runningFolderDBStatus fetches /rest/db/status and refuses stopped or errored folders
// so recovery actions do not silently succeed against non-running targets.
func (c *Client) runningFolderDBStatus(ctx context.Context, folderID string) (FolderDBStatus, error) {
	q := url.Values{}
	q.Set("folder", folderID)
	var dbStatus FolderDBStatus
	if err := c.getJSON(ctx, "/rest/db/status?"+q.Encode(), &dbStatus); err != nil {
		return FolderDBStatus{}, err
	}
	switch dbStatus.State {
	case "", "paused", "unknown":
		return FolderDBStatus{}, fmt.Errorf("folder %q is not running", folderID)
	case "error":
		if msg := strings.TrimSpace(dbStatus.Error); msg != "" {
			return FolderDBStatus{}, fmt.Errorf("folder %q is in error state: %s", folderID, msg)
		}
		return FolderDBStatus{}, fmt.Errorf("folder %q is in error state", folderID)
	}
	return dbStatus, nil
}

// lookupActiveFolder pre-validates folder existence and paused state via /rest/config/folders
// because Syncthing's /rest/db/override and /rest/db/revert silently return HTTP 200 on invalid targets.
func (c *Client) lookupActiveFolder(ctx context.Context, folderID string) (FolderConfigSummary, error) {
	var cfgFolders []FolderConfigSummary
	if err := c.getJSON(ctx, "/rest/config/folders", &cfgFolders); err != nil {
		return FolderConfigSummary{}, err
	}
	for _, f := range cfgFolders {
		if f.ID == folderID {
			if f.Paused {
				return FolderConfigSummary{}, fmt.Errorf("folder %q is paused", folderID)
			}
			return f, nil
		}
	}
	return FolderConfigSummary{}, fmt.Errorf("folder %q not found", folderID)
}

// ScanConflicts walks mounted folders (those with both root dir and .stfolder marker)
// and collects Syncthing conflict copies (*.sync-conflict-*). Unreadable folder roots
// or subdirectories are recorded in Skipped (bounded by MaxSkippedEntries) so scanning
// continues for all accessible paths.
func ScanConflicts(targets []FolderTarget) (ConflictReport, error) {
	sorted := slices.Clone(targets)
	slices.SortFunc(sorted, func(a, b FolderTarget) int {
		return strings.Compare(a.ID, b.ID)
	})

	report := ConflictReport{
		Conflicts: []ConflictFile{},
	}

	addSkipped := func(folderID, path, reason string) {
		if len(report.Skipped) < MaxSkippedEntries {
			report.Skipped = append(report.Skipped, SkippedFolder{
				FolderID: folderID,
				Path:     path,
				Reason:   reason,
			})
			return
		}
		report.SkippedTruncated++
	}

	displayWalkPath := func(targetPath, walkRoot, currentPath string) string {
		rel, err := filepath.Rel(walkRoot, currentPath)
		if err != nil {
			return currentPath
		}
		if rel == "." {
			return targetPath
		}
		return filepath.Join(targetPath, rel)
	}

	for _, target := range sorted {
		info, err := os.Stat(target.Path)
		if err != nil {
			reason := err.Error()
			if errors.Is(err, os.ErrNotExist) {
				reason = "folder path does not exist"
			}
			addSkipped(target.ID, target.Path, reason)
			continue
		}
		if !info.IsDir() {
			addSkipped(target.ID, target.Path, "folder path is not a directory")
			continue
		}
		if _, err := os.Stat(filepath.Join(target.Path, ".stfolder")); err != nil {
			reason := err.Error()
			if errors.Is(err, os.ErrNotExist) {
				reason = ".stfolder marker is missing"
			}
			addSkipped(target.ID, target.Path, reason)
			continue
		}

		walkRoot, err := filepath.EvalSymlinks(target.Path)
		if err != nil {
			addSkipped(target.ID, target.Path, err.Error())
			continue
		}

		_ = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if path != walkRoot && errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				addSkipped(target.ID, displayWalkPath(target.Path, walkRoot, path), walkErr.Error())
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if path != walkRoot && (name == ".stfolder" || name == ".stversions") {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".syncthing.") && strings.HasSuffix(name, ".tmp") {
				return nil
			}
			if !strings.Contains(name, conflictMarker) {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				addSkipped(target.ID, displayWalkPath(target.Path, walkRoot, path), err.Error())
				return nil
			}
			rel, err := filepath.Rel(walkRoot, path)
			if err != nil {
				addSkipped(target.ID, path, err.Error())
				return nil
			}
			report.Conflicts = append(report.Conflicts, ConflictFile{
				FolderID: target.ID,
				RelPath:  filepath.ToSlash(rel),
				Size:     fi.Size(),
				ModTime:  fi.ModTime().UTC(),
			})
			return nil
		})
	}

	slices.SortFunc(report.Conflicts, func(a, b ConflictFile) int {
		if cmpID := strings.Compare(a.FolderID, b.FolderID); cmpID != 0 {
			return cmpID
		}
		return strings.Compare(a.RelPath, b.RelPath)
	})
	return report, nil
}

type httpStatusError struct {
	method     string
	path       string
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s %s returned HTTP %d: %s", e.method, e.path, e.statusCode, e.body)
}

func isHTTPStatus(err error, code int) bool {
	statusErr, ok := errors.AsType[*httpStatusError](err)
	return ok && statusErr.statusCode == code
}

func (c *Client) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &httpStatusError{
			method:     http.MethodGet,
			path:       path,
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(body)),
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("decode response from %s: %w", path, err)
	}
	return nil
}

func (c *Client) postEmpty(ctx context.Context, endpoint string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &httpStatusError{
			method:     http.MethodPost,
			path:       endpoint,
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(body)),
		}
	}
	return nil
}
