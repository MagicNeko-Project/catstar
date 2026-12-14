package client

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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
