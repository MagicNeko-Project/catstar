package notify

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

type MockNotifier struct {
	name          string
	mutex         sync.Mutex
	sentMessages  []string
	sentSummaries []string
}

func (mock *MockNotifier) Name() string { return mock.name }

func (mock *MockNotifier) Send(ctx context.Context, message string) error {
	mock.mutex.Lock()
	defer mock.mutex.Unlock()
	mock.sentMessages = append(mock.sentMessages, message)
	return nil
}

func (mock *MockNotifier) SendSummary(ctx context.Context, message string) error {
	mock.mutex.Lock()
	defer mock.mutex.Unlock()
	mock.sentSummaries = append(mock.sentSummaries, message)
	return nil
}

func TestCompositeNotifier_FanOut(t *testing.T) {
	mockNotifierA := &MockNotifier{name: "MockA"}
	mockNotifierB := &MockNotifier{name: "MockB"}

	discardLogger := slog.New(slog.DiscardHandler)

	composite := &CompositeNotifier{
		notifiers: []Notifier{mockNotifierA, mockNotifierB},
		logger:    discardLogger,
	}

	ctx := context.Background()
	composite.Send(ctx, "hello world")

	if len(mockNotifierA.sentMessages) != 1 || mockNotifierA.sentMessages[0] != "hello world" {
		t.Fatalf("MockA did not receive expected message")
	}
	if len(mockNotifierB.sentMessages) != 1 || mockNotifierB.sentMessages[0] != "hello world" {
		t.Fatalf("MockB did not receive expected message")
	}

	composite.SendSummary(ctx, "summary string")

	if len(mockNotifierA.sentSummaries) != 1 || mockNotifierA.sentSummaries[0] != "summary string" {
		t.Fatalf("MockA did not receive expected summary")
	}
}

func TestTelegramNotifier_Integration(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/botTEST_TOKEN/sendMessage" {
			responseWriter.WriteHeader(http.StatusOK)
			return
		}
		responseWriter.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	telegram := &telegramNotifier{
		token:   "TEST_TOKEN",
		chatID:  "123",
		baseURL: mockServer.URL + "/botTEST_TOKEN/sendMessage",
		client:  mockServer.Client(),
	}

	ctx, cancelTimeout := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelTimeout()

	if err := telegram.Send(ctx, "test"); err != nil {
		t.Fatalf("expected successful send to mock server, got error: %v", err)
	}

	badTelegram := &telegramNotifier{
		token:   "BAD_TOKEN",
		chatID:  "123",
		baseURL: mockServer.URL + "/bad_path",
		client:  mockServer.Client(),
	}

	if err := badTelegram.Send(ctx, "test"); err == nil {
		t.Fatalf("expected error from 404 response, got nil")
	}
}

func TestDiscordNotifier_Integration(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/webhook" {
			responseWriter.WriteHeader(http.StatusOK)
			return
		}
		responseWriter.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	discord := &discordNotifier{
		webhookURL: mockServer.URL + "/webhook",
		username:   "backup-bot",
		client:     mockServer.Client(),
	}

	ctx := context.Background()
	if err := discord.Send(ctx, "test message"); err != nil {
		t.Fatalf("expected successful discord message dispatch, got error: %v", err)
	}

	if err := discord.SendSummary(ctx, "test summary"); err != nil {
		t.Fatalf("expected successful discord summary dispatch, got error: %v", err)
	}

	discordSkip := &discordNotifier{
		webhookURL:  mockServer.URL + "/webhook",
		username:    "backup-bot",
		skipSummary: true,
		client:      mockServer.Client(),
	}
	if err := discordSkip.SendSummary(ctx, "test summary"); err != nil {
		t.Fatalf("expected skipped summary to return nil error, got: %v", err)
	}
}

func TestDebugNotifier(t *testing.T) {
	discardLogger := slog.New(slog.DiscardHandler)
	debug := &debugNotifier{
		logger: discardLogger,
	}

	ctx := context.Background()
	if err := debug.Send(ctx, "debug test"); err != nil {
		t.Fatalf("expected debug notifier send to succeed, got: %v", err)
	}
	if err := debug.SendSummary(ctx, "debug summary"); err != nil {
		t.Fatalf("expected debug notifier summary to succeed, got: %v", err)
	}

	debugSkip := &debugNotifier{
		skipSummary: true,
		logger:      discardLogger,
	}
	if err := debugSkip.SendSummary(ctx, "debug summary"); err != nil {
		t.Fatalf("expected skipped debug summary to return nil, got: %v", err)
	}
}

func TestNewCompositeNotifier_Builder(t *testing.T) {
	testConfig := &config.Config{
		Notifications: config.NotificationsConfig{
			Telegram: &config.TelegramConfig{
				BotToken: "test",
			},
			Discord: &config.DiscordConfig{
				WebhookURL: "http://test",
			},
			Debug: &config.DebugConfig{
				Enabled: true,
			},
		},
	}

	discardLogger := slog.New(slog.DiscardHandler)
	dummyHTTP := &http.Client{}
	composite := NewCompositeNotifier(testConfig, discardLogger, dummyHTTP)

	if len(composite.notifiers) != 3 {
		t.Fatalf("expected 3 notifiers based on config, got %d", len(composite.notifiers))
	}
}

func TestNotifiers_DoNotLeakSecretsInErrors(t *testing.T) {
	// Closed server produces a connection-refused *url.Error embedding the full request URL.
	closedServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedServer.URL
	closedServer.Close()

	secretToken := "999999:SUPER_SECRET_BOT_TOKEN"
	telegram := &telegramNotifier{
		token:   secretToken,
		chatID:  "123",
		baseURL: closedURL + "/bot" + secretToken + "/sendMessage",
		client:  &http.Client{Timeout: time.Second},
	}
	err := telegram.Send(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected telegram send error against closed server")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Errorf("telegram error leaked bot token: %v", err)
	}

	discordSecret := "DISCORD_WEBHOOK_SECRET_XYZ"
	discord := &discordNotifier{
		webhookURL: closedURL + "/api/webhooks/12345/" + discordSecret,
		username:   "backup-bot",
		client:     &http.Client{Timeout: time.Second},
	}
	err = discord.Send(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected discord send error against closed server")
	}
	if strings.Contains(err.Error(), discordSecret) {
		t.Errorf("discord error leaked webhook secret: %v", err)
	}
}
