package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/config"
)

func startMockSyncthingUnixAPI(t *testing.T, expectedKey string, handler http.Handler) (socketPath string) {
	t.Helper()
	dir := t.TempDir()
	socketPath = filepath.Join(dir, "api.sock")
	keyPath := config.APIKeyPath(socketPath)
	if err := os.WriteFile(keyPath, []byte(expectedKey+"\n"), 0o600); err != nil {
		t.Fatalf("write api.key: %v", err)
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", socketPath, err)
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-API-Key") != expectedKey {
				http.Error(w, "CSRF/API key error", http.StatusForbidden)
				return
			}
			handler.ServeHTTP(w, r)
		}),
	}

	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return socketPath
}

func TestClientStatusPeersRescanOverUnixSocket(t *testing.T) {
	const apiKey = "test-ephemeral-api-key-123456"
	const myID = "LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID"
	const peerID = "PEERID1-PEERID1-PEERID1-PEERID1-PEERID1-PEERID1-PEERID1-PEERID1"

	var scannedFolder string
	var scannedSubs []string

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemStatus{
			MyID:      myID,
			Uptime:    420,
			StartTime: time.Now().UTC().Add(-7 * time.Minute),
		})
	})
	mux.HandleFunc("/rest/system/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemVersion{Version: "v2.0.0"})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ConnectionsResponse{
			Connections: map[string]ConnectionInfo{
				myID: {Connected: false},
				peerID: {
					Connected:     true,
					Address:       "10.10.0.2:22000",
					Type:          "tcp-client",
					ClientVersion: "v2.0.0",
					InBytesTotal:  1024,
					OutBytesTotal: 2048,
				},
			},
			Total: ConnectionInfo{
				InBytesTotal:  1024,
				OutBytesTotal: 2048,
			},
		})
	})
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "notes", Label: "Notes", Path: "/srv/notes", Type: "sendreceive"},
			{ID: "archive", Label: "Archive", Path: "/srv/archive", Type: "receiveonly", Paused: true},
		})
	})
	mux.HandleFunc("/rest/config/devices", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]DeviceConfigSummary{
			{DeviceID: myID, Name: "self"},
			{DeviceID: peerID, Name: "nas", Untrusted: false},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("folder") != "notes" {
			http.Error(w, "folder is paused", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(FolderDBStatus{
			State:       "idle",
			GlobalFiles: 12,
			GlobalBytes: 4096,
			InSyncFiles: 12,
			InSyncBytes: 4096,
		})
	})
	mux.HandleFunc("/rest/db/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		scannedFolder = r.URL.Query().Get("folder")
		scannedSubs = r.URL.Query()["sub"]
		w.WriteHeader(http.StatusOK)
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)

	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client failed: %v", err)
	}

	ctx := context.Background()
	status, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if status.DeviceID != myID || status.Version != "v2.0.0" || status.ConnectedPeers != 1 || status.TotalPeers != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}
	if len(status.Folders) != 2 {
		t.Fatalf("expected 2 folders, got %+v", status.Folders)
	}
	if status.Folders[0].ID != "archive" || status.Folders[0].State != "paused" || status.Folders[0].Mode != config.FolderModeReceive || status.Folders[0].Error != "" {
		t.Fatalf("paused folder reported incorrectly: %+v", status.Folders[0])
	}
	if status.Folders[1].ID != "notes" || status.Folders[1].State != "idle" || status.Folders[1].Mode != config.FolderModeSync || status.Folders[1].GlobalFiles != 12 {
		t.Fatalf("unexpected active folder status: %+v", status.Folders[1])
	}

	peers, err := c.Peers(ctx)
	if err != nil {
		t.Fatalf("Peers failed: %v", err)
	}
	if len(peers) != 1 || peers[0].Name != "nas" || !peers[0].Connected || peers[0].Type != "tcp-client" {
		t.Fatalf("unexpected peers: %+v", peers)
	}

	if err := c.Rescan(ctx, "notes", []string{"sub1", "sub2"}); err != nil {
		t.Fatalf("Rescan failed: %v", err)
	}
	if scannedFolder != "notes" || !slices.Equal(scannedSubs, []string{"sub1", "sub2"}) {
		t.Fatalf("unexpected rescan params: folder=%q subs=%v", scannedFolder, scannedSubs)
	}

	// Wrong API key must fail loudly
	badClient, err := New(socketPath, "wrong-key")
	if err != nil {
		t.Fatalf("New bad client: %v", err)
	}
	if _, err := badClient.Status(ctx); err == nil {
		t.Fatal("expected HTTP 403 error with wrong API key")
	}
}

func TestScanConflictsFindsConflictsAndSkipsUnmounted(t *testing.T) {
	base := t.TempDir()
	mounted := filepath.Join(base, "notes")
	unmounted := filepath.Join(base, "missing")

	if err := os.MkdirAll(filepath.Join(mounted, ".stfolder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mounted, ".stversions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mounted, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Regular file (not a conflict)
	if err := os.WriteFile(filepath.Join(mounted, "readme.md"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Real conflict file inside subdirectory
	if err := os.WriteFile(filepath.Join(mounted, "sub", "doc.sync-conflict-20261213-120000-ABCDEFG.md"), []byte("conflict"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Conflict file inside .stversions must be ignored
	if err := os.WriteFile(filepath.Join(mounted, ".stversions", "old.sync-conflict-20261210-120000-ABCDEFG.md"), []byte("archived"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Syncthing temporary sync file must be ignored even if filename contains conflict marker
	if err := os.WriteFile(filepath.Join(mounted, ".syncthing.doc.sync-conflict-20261213-120000-ABCDEFG.md.tmp"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	report, err := ScanConflicts([]FolderTarget{
		{ID: "notes", Path: mounted},
		{ID: "archive", Path: unmounted},
	})
	if err != nil {
		t.Fatalf("ScanConflicts failed: %v", err)
	}
	if len(report.Conflicts) != 1 || report.Conflicts[0].RelPath != "sub/doc.sync-conflict-20261213-120000-ABCDEFG.md" {
		t.Fatalf("unexpected conflicts: %+v", report.Conflicts)
	}
	if len(report.Skipped) != 1 || report.Skipped[0].FolderID != "archive" {
		t.Fatalf("unexpected skipped folders: %+v", report.Skipped)
	}

	// Symlinked folder root (e.g. /srv/sync/notes -> /mnt/tank/notes) must still be traversed.
	symlinkRoot := filepath.Join(base, "notes-link")
	if err := os.Symlink(mounted, symlinkRoot); err != nil {
		t.Fatalf("create folder symlink: %v", err)
	}
	symReport, err := ScanConflicts([]FolderTarget{{ID: "notes-link", Path: symlinkRoot}})
	if err != nil {
		t.Fatalf("ScanConflicts on symlinked root failed: %v", err)
	}
	if len(symReport.Conflicts) != 1 || symReport.Conflicts[0].RelPath != "sub/doc.sync-conflict-20261213-120000-ABCDEFG.md" {
		t.Fatalf("expected conflict inside symlinked root, got %+v", symReport)
	}
}

func TestScanConflictsContinuesPastUnreadablePathsAndCapsSkipped(t *testing.T) {
	// 1. Bounding test: > MaxSkippedEntries skipped paths cap Skipped and count SkippedTruncated.
	missingBase := t.TempDir()
	const totalMissing = MaxSkippedEntries + 7
	targets := make([]FolderTarget, 0, totalMissing)
	for i := range totalMissing {
		targets = append(targets, FolderTarget{
			ID:   fmt.Sprintf("missing-%03d", i),
			Path: filepath.Join(missingBase, fmt.Sprintf("dir-%03d", i)),
		})
	}
	boundedReport, err := ScanConflicts(targets)
	if err != nil {
		t.Fatalf("ScanConflicts bounded failed: %v", err)
	}
	if len(boundedReport.Skipped) != MaxSkippedEntries || boundedReport.SkippedTruncated != 7 {
		t.Fatalf("bounded skipped got len=%d truncated=%d, want len=%d truncated=7",
			len(boundedReport.Skipped), boundedReport.SkippedTruncated, MaxSkippedEntries)
	}

	// 2. Permission-denied subdirectory and folder root do not discard real conflicts.
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission-denied walk test requires non-root Unix")
	}

	base := t.TempDir()
	folderA := filepath.Join(base, "folder-a")
	lockedSubdir := filepath.Join(folderA, "a-locked")
	readableSubdir := filepath.Join(folderA, "z-readable")
	lockedRoot := filepath.Join(base, "folder-locked-root")

	for _, dir := range []string{
		filepath.Join(folderA, ".stfolder"),
		lockedSubdir,
		readableSubdir,
		filepath.Join(lockedRoot, ".stfolder"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Conflict in a lexicographically later subdir proves walk continues after a-locked fails.
	conflictPath := filepath.Join(readableSubdir, "notes.sync-conflict-20261214-090000-ABCDEFG.md")
	if err := os.WriteFile(conflictPath, []byte("conflict"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(lockedSubdir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedSubdir, 0o755) })

	if err := os.Chmod(lockedRoot, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedRoot, 0o755) })

	report, err := ScanConflicts([]FolderTarget{
		{ID: "a-locked-root", Path: lockedRoot},
		{ID: "b-mixed", Path: folderA},
	})
	if err != nil {
		t.Fatalf("ScanConflicts with unreadable paths returned hard error: %v", err)
	}
	if len(report.Conflicts) != 1 || report.Conflicts[0].FolderID != "b-mixed" || report.Conflicts[0].RelPath != "z-readable/notes.sync-conflict-20261214-090000-ABCDEFG.md" {
		t.Fatalf("expected conflict in readable subdir after unreadable paths, got %+v", report.Conflicts)
	}
	if len(report.Skipped) != 2 {
		t.Fatalf("expected 2 skipped entries (locked root + locked subdir), got %+v", report.Skipped)
	}
	if report.Skipped[0].FolderID != "a-locked-root" || report.Skipped[0].Path != lockedRoot || report.Skipped[0].Reason == "" {
		t.Fatalf("unexpected first skipped entry: %+v", report.Skipped[0])
	}
	if report.Skipped[1].FolderID != "b-mixed" || report.Skipped[1].Path != lockedSubdir || report.Skipped[1].Reason == "" {
		t.Fatalf("unexpected second skipped entry: %+v", report.Skipped[1])
	}
}

func TestNormalizeFolderMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"sendreceive", config.FolderModeSync},
		{"sendonly", config.FolderModeSend},
		{"receiveonly", config.FolderModeReceive},
		{"receiveencrypted", config.FolderModeReceiveEncrypted},
		{"custom", "custom"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeFolderMode(tc.in); got != tc.want {
			t.Fatalf("NormalizeFolderMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClientPeersConcurrentCompletion(t *testing.T) {
	const apiKey = "peer-comp-key"
	const myID = "LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID"
	const peerSynced = "PEER001-PEER001-PEER001-PEER001-PEER001-PEER001-PEER001-PEER001"
	const peerSyncing = "PEER002-PEER002-PEER002-PEER002-PEER002-PEER002-PEER002-PEER002"
	const peerPaused = "PEER003-PEER003-PEER003-PEER003-PEER003-PEER003-PEER003-PEER003"

	var completionCalls atomic.Int32
	var pausedCalled atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemStatus{MyID: myID, Uptime: 100})
	})
	mux.HandleFunc("/rest/config/devices", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]DeviceConfigSummary{
			{DeviceID: myID, Name: "self"},
			{DeviceID: peerSyncing, Name: "laptop"},
			{DeviceID: peerSynced, Name: "nas"},
			{DeviceID: peerPaused, Name: "offsite", Paused: true},
		})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ConnectionsResponse{
			Connections: map[string]ConnectionInfo{
				peerSynced:  {Connected: true, Address: "10.0.0.2:22000", Type: "tcp-client"},
				peerSyncing: {Connected: true, Address: "10.0.0.3:22000", Type: "quic-client"},
				peerPaused:  {Connected: false, Paused: true},
			},
		})
	})
	mux.HandleFunc("/rest/db/completion", func(w http.ResponseWriter, r *http.Request) {
		completionCalls.Add(1)
		switch r.URL.Query().Get("device") {
		case peerSynced:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"completion":  100.0,
				"globalBytes": 8192,
				"globalItems": 4,
				"needBytes":   0,
				"needItems":   0,
				"needDeletes": 0,
				"remoteState": "unknown",
			})
		case peerSyncing:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"completion":  84.3,
				"globalBytes": 2000000000,
				"globalItems": 100,
				"needBytes":   325058560,
				"needItems":   12,
				"needDeletes": 2,
				"remoteState": "valid",
			})
		case peerPaused:
			pausedCalled.Store(true)
			http.Error(w, "should not query paused peer", http.StatusInternalServerError)
		default:
			http.Error(w, "unknown device", http.StatusNotFound)
		}
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	peers, err := c.Peers(context.Background())
	if err != nil {
		t.Fatalf("Peers failed: %v", err)
	}
	if len(peers) != 3 {
		t.Fatalf("expected 3 peers, got %+v", peers)
	}
	if pausedCalled.Load() {
		t.Fatal("expected paused peer to skip /rest/db/completion query")
	}
	if got := completionCalls.Load(); got != 2 {
		t.Fatalf("expected 2 completion calls, got %d", got)
	}

	// Peers are sorted by Name: laptop, nas, offsite.
	if peers[0].Name != "laptop" || peers[0].Completion != 84.3 || peers[0].NeedBytes != 325058560 || peers[0].NeedItems != 12 || peers[0].NeedDeletes != 2 || peers[0].RemoteState != "valid" {
		t.Fatalf("unexpected syncing peer: %+v", peers[0])
	}
	if peers[1].Name != "nas" || peers[1].Completion != 100 || peers[1].NeedBytes != 0 || peers[1].RemoteState != "unknown" {
		t.Fatalf("unexpected synced peer: %+v", peers[1])
	}
	if peers[2].Name != "offsite" || !peers[2].Paused || peers[2].RemoteState != "paused" {
		t.Fatalf("unexpected paused peer: %+v", peers[2])
	}
}

func TestClientInspectSelectiveDetailQueriesAndPagination(t *testing.T) {
	const apiKey = "inspect-test-key"

	var needQueries []string
	var errQueries []string
	var localChangedQueries []string
	var statusFolders []string

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "healthy", Path: "/srv/healthy", Type: "sendreceive"},
			{ID: "paused", Path: "/srv/paused", Type: "sendreceive", Paused: true},
			{ID: "troubled", Path: "/srv/troubled", Type: "receiveonly"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		folder := r.URL.Query().Get("folder")
		statusFolders = append(statusFolders, folder)
		switch folder {
		case "healthy":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{
				State:            "idle",
				GlobalFiles:      5,
				GlobalTotalItems: 5,
				InSyncFiles:      5,
			})
		case "troubled":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{
				State:                   "syncing",
				GlobalTotalItems:        10,
				NeedTotalItems:          4,
				NeedBytes:               4096,
				Errors:                  2,
				PullErrors:              2,
				ReceiveOnlyTotalItems:   3,
				ReceiveOnlyChangedBytes: 1024,
			})
		default:
			http.Error(w, "folder not active", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/rest/db/need", func(w http.ResponseWriter, r *http.Request) {
		needQueries = append(needQueries, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"progress": []NeedItem{{Name: "active.bin", Type: "FILE", Size: 2048}},
			"queued":   []NeedItem{{Name: "next.bin", Type: "FILE", Size: 2048}},
			"rest":     []NeedItem{{Name: "old.txt", Type: "FILE", Deleted: true}},
		})
	})
	mux.HandleFunc("/rest/folder/errors", func(w http.ResponseWriter, r *http.Request) {
		errQueries = append(errQueries, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folder": "troubled",
			"errors": []FolderFileError{{Path: "locked.db", Error: "permission denied"}},
		})
	})
	mux.HandleFunc("/rest/db/localchanged", func(w http.ResponseWriter, r *http.Request) {
		localChangedQueries = append(localChangedQueries, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": []NeedItem{
				{Name: "local.txt", Type: "FILE", Size: 1024},
				{Name: "removed.txt", Type: "FILE", Deleted: true},
			},
		})
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	ctx := context.Background()
	report, err := c.Inspect(ctx, "", 25)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if report.Limit != 25 || len(report.Folders) != 3 {
		t.Fatalf("unexpected inspect report: %+v", report)
	}
	if !slices.Equal(statusFolders, []string{"healthy", "troubled"}) {
		t.Fatalf("expected /rest/db/status only for unpaused folders, got %v", statusFolders)
	}
	wantQuery := "folder=troubled&page=1&perpage=25"
	if !slices.Equal(needQueries, []string{wantQuery}) {
		t.Fatalf("unexpected /rest/db/need queries: %v", needQueries)
	}
	if !slices.Equal(errQueries, []string{wantQuery}) {
		t.Fatalf("unexpected /rest/folder/errors queries: %v", errQueries)
	}
	if !slices.Equal(localChangedQueries, []string{wantQuery}) {
		t.Fatalf("unexpected /rest/db/localchanged queries: %v", localChangedQueries)
	}

	troubled := report.Folders[2]
	if troubled.Mode != config.FolderModeReceive || len(troubled.Progress) != 1 || len(troubled.FileErrors) != 1 || len(troubled.LocalChanged) != 2 {
		t.Fatalf("unexpected troubled folder inspect data: %+v", troubled)
	}

	if _, err := c.Inspect(ctx, "missing-folder", 10); err == nil {
		t.Fatal("expected error for unknown folder ID")
	}
	if _, err := c.Inspect(ctx, "", 0); err == nil {
		t.Fatal("expected error for non-positive limit")
	}
}

func TestClientRevertAndOverrideSafetyGates(t *testing.T) {
	const apiKey = "recovery-test-key"

	var revertedFolders []string
	var overriddenFolders []string

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "sync-folder", Path: "/srv/sync", Type: "sendreceive"},
			{ID: "send-folder", Path: "/srv/send", Type: "sendonly"},
			{ID: "send-paused", Path: "/srv/send-paused", Type: "sendonly", Paused: true},
			{ID: "recv-dirty", Path: "/srv/recv-dirty", Type: "receiveonly"},
			{ID: "recv-clean", Path: "/srv/recv-clean", Type: "receiveonly"},
			{ID: "recv-enc-dirty", Path: "/srv/recv-enc", Type: "receiveencrypted"},
			{ID: "recv-paused", Path: "/srv/recv-paused", Type: "receiveonly", Paused: true},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("folder") {
		case "recv-dirty", "recv-enc-dirty":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{
				State:                 "idle",
				ReceiveOnlyTotalItems: 2,
			})
		case "recv-clean":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{
				State:                 "idle",
				ReceiveOnlyTotalItems: 0,
			})
		case "send-folder":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{
				State: "idle",
			})
		default:
			http.Error(w, "unexpected status query", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/rest/db/revert", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		revertedFolders = append(revertedFolders, r.URL.Query().Get("folder"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/rest/db/override", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		overriddenFolders = append(overriddenFolders, r.URL.Query().Get("folder"))
		w.WriteHeader(http.StatusOK)
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	ctx := context.Background()

	// Reject invalid revert targets without posting.
	for _, badFolder := range []string{"", "nonexistent", "recv-paused", "sync-folder", "send-folder"} {
		if reverted, err := c.Revert(ctx, badFolder); err == nil || reverted {
			t.Fatalf("Revert(%q) = (%v, %v), expected error", badFolder, reverted, err)
		}
	}

	// Clean receiveonly folder returns (false, nil) without posting.
	if reverted, err := c.Revert(ctx, "recv-clean"); err != nil || reverted {
		t.Fatalf("Revert(recv-clean) = (%v, %v), want (false, nil)", reverted, err)
	}

	// Dirty receiveonly and receiveencrypted folders post /rest/db/revert.
	for _, okFolder := range []string{"recv-dirty", "recv-enc-dirty"} {
		if reverted, err := c.Revert(ctx, okFolder); err != nil || !reverted {
			t.Fatalf("Revert(%q) = (%v, %v), want (true, nil)", okFolder, reverted, err)
		}
	}
	if !slices.Equal(revertedFolders, []string{"recv-dirty", "recv-enc-dirty"}) {
		t.Fatalf("unexpected reverted folders posted: %v", revertedFolders)
	}

	// Reject invalid override targets without posting.
	for _, badFolder := range []string{"", "nonexistent", "send-paused", "sync-folder", "recv-dirty", "recv-enc-dirty"} {
		if err := c.Override(ctx, badFolder); err == nil {
			t.Fatalf("Override(%q) succeeded, expected error", badFolder)
		}
	}

	// Active sendonly folder posts /rest/db/override.
	if err := c.Override(ctx, "send-folder"); err != nil {
		t.Fatalf("Override(send-folder) failed: %v", err)
	}
	if !slices.Equal(overriddenFolders, []string{"send-folder"}) {
		t.Fatalf("unexpected overridden folders posted: %v", overriddenFolders)
	}
}

func TestClientRevertRejectsStoppedAndErroredFolders(t *testing.T) {
	const apiKey = "revert-state-key"
	var posted atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "recv-stopped", Path: "/srv/stopped", Type: "receiveonly"},
			{ID: "recv-errored", Path: "/srv/errored", Type: "receiveonly"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("folder") {
		case "recv-stopped":
			// Syncthing returns HTTP 200 with empty state when a folder is not running.
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "", ReceiveOnlyTotalItems: 0})
		case "recv-errored":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "error", Error: "folder marker missing", ReceiveOnlyTotalItems: 0})
		default:
			http.Error(w, "unknown folder", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/rest/db/revert", func(w http.ResponseWriter, _ *http.Request) {
		posted.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	if reverted, err := c.Revert(context.Background(), "recv-stopped"); err == nil || reverted || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("Revert(recv-stopped) = (%v, %v), want not-running error", reverted, err)
	}
	if reverted, err := c.Revert(context.Background(), "recv-errored"); err == nil || reverted || !strings.Contains(err.Error(), "folder marker missing") {
		t.Fatalf("Revert(recv-errored) = (%v, %v), want folder error", reverted, err)
	}
	if got := posted.Load(); got != 0 {
		t.Fatalf("expected 0 /rest/db/revert calls, got %d", got)
	}
}

func TestClientOverrideRejectsStoppedAndErroredFolders(t *testing.T) {
	const apiKey = "override-state-key"
	var posted atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "send-empty", Path: "/srv/empty", Type: "sendonly"},
			{ID: "send-paused-state", Path: "/srv/paused-state", Type: "sendonly"},
			{ID: "send-unknown", Path: "/srv/unknown", Type: "sendonly"},
			{ID: "send-errored", Path: "/srv/errored", Type: "sendonly"},
			{ID: "send-errored-no-msg", Path: "/srv/errored-no-msg", Type: "sendonly"},
			{ID: "send-status-fail", Path: "/srv/status-fail", Type: "sendonly"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("folder") {
		case "send-empty":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: ""})
		case "send-paused-state":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "paused"})
		case "send-unknown":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "unknown"})
		case "send-errored":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "error", Error: "folder path missing"})
		case "send-errored-no-msg":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "error"})
		case "send-status-fail":
			http.Error(w, "db unavailable", http.StatusInternalServerError)
		default:
			http.Error(w, "unknown folder", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/rest/db/override", func(w http.ResponseWriter, _ *http.Request) {
		posted.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	ctx := context.Background()
	for _, folder := range []string{"send-empty", "send-paused-state", "send-unknown"} {
		if err := c.Override(ctx, folder); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("Override(%q) = %v, want not-running error", folder, err)
		}
	}
	if err := c.Override(ctx, "send-errored"); err == nil || !strings.Contains(err.Error(), "folder path missing") {
		t.Fatalf("Override(send-errored) = %v, want folder error message", err)
	}
	if err := c.Override(ctx, "send-errored-no-msg"); err == nil || !strings.Contains(err.Error(), "in error state") {
		t.Fatalf("Override(send-errored-no-msg) = %v, want generic error state message", err)
	}
	if err := c.Override(ctx, "send-status-fail"); err == nil || !isHTTPStatus(err, http.StatusInternalServerError) {
		t.Fatalf("Override(send-status-fail) = %v, want HTTP 500 error", err)
	}
	if got := posted.Load(); got != 0 {
		t.Fatalf("expected 0 /rest/db/override calls, got %d", got)
	}
}

func TestClientPeersCompletionErrorsAndCancellation(t *testing.T) {
	const apiKey = "peers-err-key"
	const myID = "LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID-LOCALID"
	const peerOK = "PEER001-PEER001-PEER001-PEER001-PEER001-PEER001-PEER001-PEER001"
	const peerFail = "PEER002-PEER002-PEER002-PEER002-PEER002-PEER002-PEER002-PEER002"

	var failStatus atomic.Int32
	failStatus.Store(http.StatusNotFound)
	var blockPeerFail atomic.Bool
	blocked := make(chan struct{}, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemStatus{MyID: myID})
	})
	mux.HandleFunc("/rest/config/devices", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]DeviceConfigSummary{
			{DeviceID: myID, Name: "self"},
			{DeviceID: peerOK, Name: "alpha"},
			{DeviceID: peerFail, Name: "beta"},
		})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ConnectionsResponse{
			Connections: map[string]ConnectionInfo{
				peerOK:   {Connected: true},
				peerFail: {Connected: true},
			},
		})
	})
	mux.HandleFunc("/rest/db/completion", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("device") == peerOK {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"completion":  100.0,
				"globalBytes": 512,
				"globalItems": 1,
				"remoteState": "unknown",
			})
			return
		}
		if blockPeerFail.Load() {
			select {
			case blocked <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		http.Error(w, "completion error", int(failStatus.Load()))
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	// 1. HTTP 404 for one peer degrades gracefully while other peers populate completion.
	peers, err := c.Peers(context.Background())
	if err != nil {
		t.Fatalf("Peers with single 404 failed: %v", err)
	}
	if len(peers) != 2 || peers[0].Completion != 100 || peers[1].Completion != 0 {
		t.Fatalf("unexpected peers on 404 fallback: %+v", peers)
	}

	// 2. HTTP 500 propagates as an error rather than silently rendering '-'.
	failStatus.Store(http.StatusInternalServerError)
	if _, err := c.Peers(context.Background()); err == nil || !isHTTPStatus(err, http.StatusInternalServerError) {
		t.Fatalf("Peers with HTTP 500 got err=%v, want HTTP 500 error", err)
	}

	// 3. Context cancellation mid-fanout returns ctx.Err() cleanly.
	blockPeerFail.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-blocked
		cancel()
	}()
	if _, err := c.Peers(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Peers canceled mid-fanout got err=%v, want context.Canceled", err)
	}
}

func TestClientInspectDetail404DegradationAndEmptyStateNormalization(t *testing.T) {
	const apiKey = "inspect-degrade-key"
	var needStatus atomic.Int32
	needStatus.Store(http.StatusNotFound)

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/system/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemStatus{MyID: "SELF-ID"})
	})
	mux.HandleFunc("/rest/system/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemVersion{Version: "v2.0.0"})
	})
	mux.HandleFunc("/rest/system/connections", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ConnectionsResponse{})
	})
	mux.HandleFunc("/rest/config/folders", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]FolderConfigSummary{
			{ID: "alpha-race", Path: "/srv/a", Type: "sendreceive"},
			{ID: "beta-err", Path: "/srv/b", Type: "sendreceive"},
			{ID: "gamma-stopped", Path: "/srv/c", Type: "sendreceive"},
		})
	})
	mux.HandleFunc("/rest/db/status", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("folder") {
		case "alpha-race":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "syncing", NeedTotalItems: 3, NeedBytes: 512})
		case "beta-err":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: "idle", Errors: 1})
		case "gamma-stopped":
			_ = json.NewEncoder(w).Encode(FolderDBStatus{State: ""})
		default:
			http.Error(w, "unknown", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/rest/db/need", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "folder is paused", int(needStatus.Load()))
	})
	mux.HandleFunc("/rest/folder/errors", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folder": "beta-err",
			"errors": []FolderFileError{{Path: "locked.dat", Error: "permission denied"}},
		})
	})

	socketPath := startMockSyncthingUnixAPI(t, apiKey, mux)
	c, err := New(socketPath, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	// Empty /rest/db/status state normalizes to "unknown" in Status.
	status, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if status.Folders[2].ID != "gamma-stopped" || status.Folders[2].State != "unknown" {
		t.Fatalf("expected gamma-stopped state normalized to unknown, got %+v", status.Folders[2])
	}

	// Single-folder HTTP 404 on /rest/db/need degrades that folder entry without discarding beta-err.
	report, err := c.Inspect(context.Background(), "", 20)
	if err != nil {
		t.Fatalf("Inspect with single-folder 404 failed: %v", err)
	}
	if len(report.Folders) != 3 {
		t.Fatalf("expected 3 folders, got %+v", report.Folders)
	}
	if report.Folders[0].ID != "alpha-race" || !strings.Contains(report.Folders[0].Error, "HTTP 404") {
		t.Fatalf("expected alpha-race to record 404 error, got %+v", report.Folders[0])
	}
	if report.Folders[1].ID != "beta-err" || len(report.Folders[1].FileErrors) != 1 {
		t.Fatalf("expected beta-err file errors preserved, got %+v", report.Folders[1])
	}
	if report.Folders[2].ID != "gamma-stopped" || report.Folders[2].State != "unknown" {
		t.Fatalf("expected gamma-stopped state normalized to unknown in inspect, got %+v", report.Folders[2])
	}

	// Non-404 detail failure (HTTP 500) aborts Inspect loudly.
	needStatus.Store(http.StatusInternalServerError)
	if _, err := c.Inspect(context.Background(), "", 20); err == nil || !isHTTPStatus(err, http.StatusInternalServerError) {
		t.Fatalf("Inspect with HTTP 500 got err=%v, want HTTP 500 error", err)
	}
}
