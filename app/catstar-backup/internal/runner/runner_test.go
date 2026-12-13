package runner

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/backup"
	"github.com/MagicNeko-Project/catstar-backup/internal/backup/strategies"
	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

func TestApp_Run_Success(t *testing.T) {
	var startPingReceived, endPingReceived bool
	var telemetryMutex sync.Mutex

	mockServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		telemetryMutex.Lock()
		defer telemetryMutex.Unlock()
		switch request.URL.Path {
		case "/ping/start":
			startPingReceived = true
			responseWriter.WriteHeader(http.StatusOK)
		case "/ping/end/0":
			endPingReceived = true
			responseWriter.WriteHeader(http.StatusOK)
		case "/upload":
			responseWriter.WriteHeader(http.StatusOK)
			_, _ = responseWriter.Write([]byte("https://paste.example.com/success"))
		default:
			responseWriter.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		App: config.AppConfig{
			MachineName: "TestRunnerHost",
			LogLevel:    "info",
		},
		Telemetry: config.TelemetryConfig{
			PingStartURL:     mockServer.URL + "/ping/start",
			PingEndURL:       mockServer.URL + "/ping/end",
			PingAppendStatus: true,
			JournalUploadURL: mockServer.URL + "/upload",
		},
		Notifications: config.NotificationsConfig{
			SendSummary: true,
			Debug: &config.DebugConfig{
				Enabled: true,
			},
		},
		Jobs: []config.JobConfig{
			{
				Name: "test_job",
				Type: "test",
			},
		},
	}

	startTime := time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(startTime)

	var logBuffer bytes.Buffer
	appInstance, err := NewApp(testConfig, &logBuffer, mockClock)
	if err != nil {
		t.Fatalf("failed to initialize App: %v", err)
	}

	ctx := context.Background()
	exitCode := appInstance.Run(ctx)

	if exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. Logs:\n%s", exitCode, logBuffer.String())
	}

	telemetryMutex.Lock()
	defer telemetryMutex.Unlock()

	if !startPingReceived {
		t.Error("expected start ping to be triggered")
	}
	if !endPingReceived {
		t.Error("expected end ping to be triggered")
	}

	logOutput := logBuffer.String()
	if !strings.Contains(logOutput, "Backup completed successfully") {
		t.Errorf("expected log output to contain success confirmation, got:\n%s", logOutput)
	}
}

func TestApp_Run_Failure(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		App: config.AppConfig{
			MachineName: "TestRunnerHost",
			LogLevel:    "info",
		},
		Telemetry: config.TelemetryConfig{
			PingStartURL:     mockServer.URL + "/ping/start",
			PingEndURL:       mockServer.URL + "/ping/end",
			PingAppendStatus: true,
			JournalUploadURL: mockServer.URL + "/upload",
		},
		Notifications: config.NotificationsConfig{
			Debug: &config.DebugConfig{
				Enabled: true,
			},
		},
		Jobs: []config.JobConfig{
			{
				Name: "tar_job",
				Type: "tar_ssh",
			},
		},
	}

	mockClock := clock.NewMockClock(time.Now())
	_, err := NewApp(testConfig, &bytes.Buffer{}, mockClock)
	if err == nil {
		t.Fatal("expected NewApp to return error when tar_ssh job lacks config block")
	}
	if !strings.Contains(err.Error(), "missing tar_ssh configuration block") {
		t.Errorf("expected config error, got %v", err)
	}
}

func TestApp_Run_ReportsFailureAfterContextCancellation(t *testing.T) {
	var endPingReceived, uploadReceived, discordReceived bool
	var mu sync.Mutex

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/ping/end/1":
			endPingReceived = true
			w.WriteHeader(http.StatusOK)
		case "/upload":
			uploadReceived = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("https://paste.example.com/cancelled"))
		case "/discord":
			discordReceived = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		App: config.AppConfig{
			MachineName: "TestRunnerHost",
			LogLevel:    "info",
		},
		Telemetry: config.TelemetryConfig{
			PingEndURL:       mockServer.URL + "/ping/end",
			PingAppendStatus: true,
			JournalUploadURL: mockServer.URL + "/upload",
		},
		Notifications: config.NotificationsConfig{
			Discord: &config.DiscordConfig{
				WebhookURL: mockServer.URL + "/discord",
				Username:   "backup-bot",
			},
		},
		Jobs: []config.JobConfig{
			{
				Name: "restic_job",
				Type: "restic",
				Restic: &config.ResticConfig{
					Root:       t.TempDir(),
					Repository: "local:/nonexistent",
					Password:   "pw",
				},
			},
		},
	}

	appInstance, err := NewApp(testConfig, &bytes.Buffer{}, clock.NewMockClock(time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}

	// Pass an already-expired context to simulate backup timeout / SIGTERM.
	expiredCtx, cancel := context.WithCancel(context.Background())
	cancel()

	exitCode := appInstance.Run(expiredCtx)
	if exitCode == 0 {
		t.Fatal("expected non-zero exit code on cancelled backup")
	}

	mu.Lock()
	defer mu.Unlock()
	if !endPingReceived {
		t.Error("expected PingEnd to succeed using detached reporting context")
	}
	if !uploadReceived {
		t.Error("expected UploadLogs to succeed using detached reporting context")
	}
	if !discordReceived {
		t.Error("expected failure notification to succeed using detached reporting context")
	}
}

type stubPartialEngine struct{}

func (stubPartialEngine) Name() string { return "partial_restic" }
func (stubPartialEngine) Execute(context.Context) error {
	return &strategies.PartialSuccessError{Code: 3, Message: "some files unreadable; snapshot saved"}
}

func TestApp_Run_PropagatesRealExitCode(t *testing.T) {
	var endPingPath, uploadedLog, discordContent string
	var mu sync.Mutex

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/ping/end/"):
			endPingPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload":
			raw, _ := io.ReadAll(r.Body)
			uploadedLog = string(raw)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("https://paste.example.com/fail42"))
		case r.URL.Path == "/discord":
			_ = r.ParseMultipartForm(1 << 20)
			discordContent = r.FormValue("content")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		App: config.AppConfig{MachineName: "Node42", LogLevel: "info"},
		Telemetry: config.TelemetryConfig{
			PingEndURL:       mockServer.URL + "/ping/end",
			PingAppendStatus: true,
			JournalUploadURL: mockServer.URL + "/upload",
		},
		Notifications: config.NotificationsConfig{
			Discord: &config.DiscordConfig{
				WebhookURL: mockServer.URL + "/discord",
				Username:   "backup-bot",
			},
		},
		Jobs: []config.JobConfig{
			{
				Name: "test_fail",
				Type: "test",
				Test: &config.TestConfig{ExitCode: 42},
			},
		},
	}

	appInstance, err := NewApp(testConfig, &bytes.Buffer{}, clock.NewMockClock(time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}

	exitCode := appInstance.Run(context.Background())
	if exitCode != 42 {
		t.Fatalf("expected exit code 42, got %d", exitCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if endPingPath != "/ping/end/42" {
		t.Errorf("expected PingEnd path /ping/end/42, got %q", endPingPath)
	}
	if !strings.Contains(discordContent, "错误码：42") {
		t.Errorf("expected notification to report exit code 42, got %q", discordContent)
	}
	if !strings.Contains(uploadedLog, "test_fail") {
		t.Errorf("expected structured app logs in uploaded log, got:\n%s", uploadedLog)
	}
}

func TestApp_Run_PartialSuccessNotification(t *testing.T) {
	var endPingPath, discordContent string
	var mu sync.Mutex

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/ping/end/"):
			endPingPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/discord":
			_ = r.ParseMultipartForm(1 << 20)
			discordContent = r.FormValue("content")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		App: config.AppConfig{MachineName: "NodePartial", LogLevel: "info"},
		Telemetry: config.TelemetryConfig{
			PingEndURL:       mockServer.URL + "/ping/end",
			PingAppendStatus: true,
		},
		Notifications: config.NotificationsConfig{
			Discord: &config.DiscordConfig{
				WebhookURL: mockServer.URL + "/discord",
				Username:   "backup-bot",
			},
		},
	}

	appInstance, err := NewApp(testConfig, &bytes.Buffer{}, clock.NewMockClock(time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	appInstance.engines = []backup.Engine{stubPartialEngine{}}

	exitCode := appInstance.Run(context.Background())
	if exitCode != 3 {
		t.Fatalf("expected exit code 3 for partial success, got %d", exitCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if endPingPath != "/ping/end/3" {
		t.Errorf("expected PingEnd path /ping/end/3, got %q", endPingPath)
	}
	if !strings.Contains(discordContent, "备份部分完成⚠️") || !strings.Contains(discordContent, "状态码：3") {
		t.Errorf("expected partial success notification with status 3, got %q", discordContent)
	}
}

func TestNewApp_WiresResticMaintenanceJobs(t *testing.T) {
	keep := 7
	cfg := &config.Config{
		App: config.AppConfig{MachineName: "NodeMaint", LogLevel: "info"},
		Jobs: []config.JobConfig{
			{
				Name: "forget-daily",
				Type: config.StrategyTypeResticForget,
				ResticForget: &config.ResticForgetConfig{
					Repository: "/tmp/repo",
					Password:   "pw",
					KeepDaily:  &keep,
				},
			},
			{
				Name: "prune-weekly",
				Type: config.StrategyTypeResticPrune,
				ResticPrune: &config.ResticPruneConfig{
					Repository: "/tmp/repo",
					Password:   "pw",
				},
			},
		},
	}

	appInstance, err := NewApp(cfg, &bytes.Buffer{}, clock.NewMockClock(time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	if len(appInstance.engines) != 2 || appInstance.engines[0].Name() != "forget-daily" || appInstance.engines[1].Name() != "prune-weekly" {
		t.Fatalf("unexpected wired engines: %+v", appInstance.engines)
	}

	for _, badJob := range []config.JobConfig{
		{Name: "missing-forget", Type: config.StrategyTypeResticForget},
		{Name: "missing-prune", Type: config.StrategyTypeResticPrune},
	} {
		badCfg := &config.Config{
			App:  config.AppConfig{MachineName: "NodeBad", LogLevel: "info"},
			Jobs: []config.JobConfig{badJob},
		}
		if _, err := NewApp(badCfg, &bytes.Buffer{}, clock.NewMockClock(time.Now())); err == nil {
			t.Errorf("expected NewApp error for %s with nil block", badJob.Name)
		}
	}
}
