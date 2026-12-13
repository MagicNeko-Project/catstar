package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

func durPtr(d time.Duration) *config.Duration {
	v := config.Duration(d)
	return &v
}

func TestDispatcherNtfyAndWebhookDeliveryAndDeduplication(t *testing.T) {
	var (
		mu             sync.Mutex
		ntfyCalls      int
		webhookCalls   int
		gotNtfyAuth    string
		gotNtfyTitle   string
		gotNtfyBody    string
		gotNtfyCustom  string
		gotWebhookAuth string
		gotWebhookHdr  string
		gotWebhookBody webhookPayload
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/alerts-topic":
			ntfyCalls++
			gotNtfyAuth = r.Header.Get("Authorization")
			gotNtfyTitle = r.Header.Get("Title")
			gotNtfyCustom = r.Header.Get("X-Ntfy-Custom")
			gotNtfyBody = string(body)
			w.WriteHeader(http.StatusOK)
		case "/hook":
			webhookCalls++
			gotWebhookAuth = r.Header.Get("Authorization")
			gotWebhookHdr = r.Header.Get("X-Custom")
			_ = json.Unmarshal(body, &gotWebhookBody)
			w.WriteHeader(http.StatusAccepted)
		case "/flaky":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dispatcher := NewDispatcher([]config.NotificationConfig{
		{
			Name:          "ops-ntfy",
			Type:          config.NotifyNtfy,
			URL:           srv.URL,
			Topic:         "alerts-topic",
			ResolvedToken: "ntfy-secret",
			Headers:       map[string]string{"X-Ntfy-Custom": "applied"},
			Timeout:       durPtr(2 * time.Second),
		},
		{
			Name:          "ops-webhook",
			Type:          config.NotifyWebhook,
			URL:           srv.URL + "/hook",
			ResolvedToken: "hook-secret",
			Headers:       map[string]string{"X-Custom": "yes"},
			Timeout:       durPtr(2 * time.Second),
		},
		{
			Name:    "flaky-webhook",
			Type:    config.NotifyWebhook,
			URL:     srv.URL + "/flaky",
			Timeout: durPtr(2 * time.Second),
		},
	})

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ev := Event{
		ID:              "evt-1",
		Kind:            EventRecovered,
		Host:            "edge-01",
		Timestamp:       now,
		StartedAt:       now.Add(-5 * time.Minute),
		DurationSeconds: 300,
		TotalFailures:   6,
		Reboots:         1,
		Actions: []ActionRecord{
			{Name: "restart-wg", Type: config.ActionRestartUnit, At: now.Add(-4 * time.Minute)},
			{Name: "reboot", Type: config.ActionReboot, At: now.Add(-3 * time.Minute)},
		},
	}

	delivered, failures := dispatcher.Send(context.Background(), ev)
	if len(delivered) != 2 {
		t.Fatalf("delivered = %v, want 2 targets", delivered)
	}
	if len(failures) != 1 || failures["flaky-webhook"] == nil {
		t.Fatalf("failures = %v, want flaky-webhook error", failures)
	}

	mu.Lock()
	if gotNtfyAuth != "Bearer ntfy-secret" || gotNtfyTitle != "[edge-01] Connectivity restored" || gotNtfyCustom != "applied" {
		t.Errorf("ntfy headers mismatch: auth=%q title=%q custom=%q", gotNtfyAuth, gotNtfyTitle, gotNtfyCustom)
	}
	if !strings.Contains(gotNtfyBody, "1 reboot(s)") || !strings.Contains(gotNtfyBody, "restart-wg") {
		t.Errorf("ntfy body missing details: %q", gotNtfyBody)
	}
	if gotWebhookAuth != "Bearer hook-secret" || gotWebhookHdr != "yes" {
		t.Errorf("webhook headers mismatch: auth=%q custom=%q", gotWebhookAuth, gotWebhookHdr)
	}
	if gotWebhookBody.Event.ID != "evt-1" || gotWebhookBody.Event.Reboots != 1 {
		t.Errorf("webhook payload mismatch: %+v", gotWebhookBody)
	}
	mu.Unlock()

	// Retrying with DeliveredTargets populated must not re-send to already-delivered targets.
	ev.DeliveredTargets = append(ev.DeliveredTargets, delivered...)
	delivered2, failures2 := dispatcher.Send(context.Background(), ev)
	if len(delivered2) != 0 || len(failures2) != 1 {
		t.Fatalf("retry returned delivered=%v failures=%v", delivered2, failures2)
	}

	mu.Lock()
	if ntfyCalls != 1 || webhookCalls != 1 {
		t.Errorf("duplicate delivery detected: ntfy=%d webhook=%d", ntfyCalls, webhookCalls)
	}
	mu.Unlock()
}

func TestSanitizeRequestErrorStripsQuerySecrets(t *testing.T) {
	dispatcher := NewDispatcher([]config.NotificationConfig{
		{
			Name:    "secret-hook",
			Type:    config.NotifyWebhook,
			URL:     "http://user:pass@127.0.0.1:1/hook?token=supersecret",
			Timeout: durPtr(500 * time.Millisecond),
		},
	})

	_, failures := dispatcher.Send(context.Background(), Event{
		ID:   "evt-2",
		Kind: EventCircuitOpen,
		Host: "edge-02",
	})
	err := failures["secret-hook"]
	if err == nil {
		t.Fatal("expected error for unreachable port")
	}
	msg := err.Error()
	if strings.Contains(msg, "supersecret") || strings.Contains(msg, "pass") {
		t.Errorf("sanitized error leaked secret: %q", msg)
	}

	// Unparseable URL containing credentials/query must also be redacted.
	rawErr := sanitizeRequestError(&url.Error{
		Op:  "Post",
		URL: "http://user:pass@host\x7f/?token=leaked",
		Err: io.EOF,
	})
	if strings.Contains(rawErr.Error(), "leaked") || strings.Contains(rawErr.Error(), "pass") {
		t.Errorf("unparseable URL leaked secret: %q", rawErr.Error())
	}
}

func TestSendNtfyJoinsTopicIntoPathPreservingQuery(t *testing.T) {
	var (
		mu       sync.Mutex
		gotPath  string
		gotQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dispatcher := NewDispatcher([]config.NotificationConfig{
		{
			Name:    "ops-ntfy",
			Type:    config.NotifyNtfy,
			URL:     srv.URL + "/ntfy/?cache=no",
			Topic:   "ops-alerts",
			Timeout: durPtr(2 * time.Second),
		},
	})

	delivered, failures := dispatcher.Send(context.Background(), Event{
		ID:   "evt-ntfy-query",
		Kind: EventRecovered,
		Host: "edge-01",
	})
	if len(delivered) != 1 || len(failures) != 0 {
		t.Fatalf("Send returned delivered=%v failures=%v", delivered, failures)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/ntfy/ops-alerts" || gotQuery != "cache=no" {
		t.Errorf("ntfy request path=%q query=%q, want path=/ntfy/ops-alerts query=cache=no", gotPath, gotQuery)
	}
}
