package observability

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

func TestLogBuffer(t *testing.T) {
	logBuffer := NewLogBuffer()

	bytesWritten, err := logBuffer.Write([]byte("test log"))
	if err != nil {
		t.Fatalf("unexpected error writing to buffer: %v", err)
	}
	if bytesWritten != 8 {
		t.Fatalf("expected to write 8 bytes, wrote %d", bytesWritten)
	}

	var waitGroup sync.WaitGroup
	for iterationIndex := range 100 {
		waitGroup.Go(func() {
			_, _ = logBuffer.Write([]byte(fmt.Sprintf("%d", iterationIndex)))
		})
	}
	waitGroup.Wait()

	bufferString := logBuffer.String()
	if bufferString == "" {
		t.Fatalf("buffer string is unexpectedly empty")
	}
}

func TestTelemetryClient_Ping(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/start" {
			responseWriter.WriteHeader(http.StatusOK)
			return
		}
		if request.URL.Path == "/end/0" {
			responseWriter.WriteHeader(http.StatusOK)
			return
		}
		if request.URL.Path == "/upload" {
			responseWriter.WriteHeader(http.StatusOK)
			_, _ = responseWriter.Write([]byte("https://pastebin.example.com/xyz123"))
			return
		}
		responseWriter.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	testConfig := &config.Config{
		Telemetry: config.TelemetryConfig{
			PingStartURL:     mockServer.URL + "/start",
			PingEndURL:       mockServer.URL + "/end",
			PingAppendStatus: true,
			JournalUploadURL: mockServer.URL + "/upload",
		},
	}

	telemetryClient := NewTelemetryClient(testConfig.Telemetry, mockServer.Client(), NewSecretRedactorFromConfig(testConfig))
	ctx := context.Background()

	t.Run("PingStart Success", func(subtest *testing.T) {
		if err := telemetryClient.PingStart(ctx, "started"); err != nil {
			subtest.Fatalf("expected no error on start ping, got %v", err)
		}
	})

	t.Run("PingEnd Success", func(subtest *testing.T) {
		if err := telemetryClient.PingEnd(ctx, 0, "logs"); err != nil {
			subtest.Fatalf("expected no error on end ping, got %v", err)
		}
	})

	t.Run("PingEnd Failure Simulation", func(subtest *testing.T) {
		if err := telemetryClient.PingEnd(ctx, 1, "logs"); err == nil {
			subtest.Fatalf("expected 404 error on bad end ping path (/end/1), got nil")
		}
	})

	t.Run("UploadLogs Success", func(subtest *testing.T) {
		uploadedURL, err := telemetryClient.UploadLogs(ctx, "log content")
		if err != nil {
			subtest.Fatalf("unexpected upload error: %v", err)
		}
		expectedURL := "日志：https://pastebin.example.com/xyz123"
		if uploadedURL != expectedURL {
			subtest.Fatalf("expected URL %q, got %q", expectedURL, uploadedURL)
		}
	})
}

func TestHardenedHTTPClient_RefusesCrossHostRedirect(t *testing.T) {
	evilReached := false
	evilServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilReached = true
		w.WriteHeader(http.StatusOK)
	}))
	defer evilServer.Close()

	// Redirect from 127.0.0.1 to localhost (different hostname).
	targetURL := strings.Replace(evilServer.URL, "127.0.0.1", "localhost", 1)
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL+"/steal", http.StatusFound)
	}))
	defer redirectServer.Close()

	client := NewHardenedHTTPClient(2 * time.Second)
	resp, err := client.Get(redirectServer.URL + "/botSECRET/sendMessage")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected cross-host redirect to be refused")
	}
	if evilReached {
		t.Fatal("cross-host redirect target should never be contacted")
	}
}

func TestSecretRedactor_AndUploadLogsBounds(t *testing.T) {
	var uploadedBody string
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload-capture":
			raw, _ := io.ReadAll(r.Body)
			uploadedBody = string(raw)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("https://paste.example.com/ok"))
		case "/upload-empty":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("   \n\t  "))
		case "/upload-huge":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("A", maxUploadResponseBytes+100)))
		}
	}))
	defer mockServer.Close()

	cfg := &config.Config{
		Notifications: config.NotificationsConfig{
			Telegram: &config.TelegramConfig{BotToken: "111:TG_SECRET"},
			Discord:  &config.DiscordConfig{WebhookURL: "https://discord.example/webhooks/SECRET"},
		},
		Jobs: []config.JobConfig{
			{
				Name:   "r",
				Type:   "restic",
				Restic: &config.ResticConfig{Password: "RESTIC_SECRET_PW"},
			},
		},
		Telemetry: config.TelemetryConfig{
			JournalUploadURL: mockServer.URL + "/upload-capture",
		},
	}

	redactor := NewSecretRedactorFromConfig(cfg)
	buf := NewLogBuffer()
	rawLog := "err token=111:TG_SECRET webhook=https://discord.example/webhooks/SECRET pw=RESTIC_SECRET_PW"
	_, _ = NewRedactingWriter(buf, redactor).Write([]byte(rawLog))

	scrubbed := buf.String()
	for _, secret := range []string{"111:TG_SECRET", "https://discord.example/webhooks/SECRET", "RESTIC_SECRET_PW"} {
		if strings.Contains(scrubbed, secret) {
			t.Errorf("LogBuffer.String() leaked secret %q: %s", secret, scrubbed)
		}
	}

	client := NewTelemetryClient(cfg.Telemetry, mockServer.Client(), redactor)
	res, err := client.UploadLogs(context.Background(), rawLog)
	if err != nil || res != "日志：https://paste.example.com/ok" {
		t.Fatalf("unexpected upload result: %q, err=%v", res, err)
	}
	if strings.Contains(uploadedBody, "111:TG_SECRET") || strings.Contains(uploadedBody, "RESTIC_SECRET_PW") {
		t.Errorf("UploadLogs leaked secret in uploaded body: %s", uploadedBody)
	}

	emptyClient := NewTelemetryClient(config.TelemetryConfig{JournalUploadURL: mockServer.URL + "/upload-empty"}, mockServer.Client(), redactor)
	if got, err := emptyClient.UploadLogs(context.Background(), rawLog); err == nil || strings.HasPrefix(got, "日志：") || strings.Contains(got, "111:TG_SECRET") {
		t.Errorf("empty 200 upload response should error and fall back to redacted log, got %q err=%v", got, err)
	}

	hugeClient := NewTelemetryClient(config.TelemetryConfig{JournalUploadURL: mockServer.URL + "/upload-huge"}, mockServer.Client(), redactor)
	if got, err := hugeClient.UploadLogs(context.Background(), rawLog); err == nil || strings.HasPrefix(got, "日志：") || len(got) > len(rawLog)+64 {
		t.Errorf("oversized 200 upload response should error and fall back to redacted log, got len=%d err=%v", len(got), err)
	}
}

func TestUploadLogs_ValidatesSingleLineHTTPURL(t *testing.T) {
	var bodyToReturn string
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(bodyToReturn))
	}))
	defer mockServer.Close()

	cfg := &config.Config{
		Notifications: config.NotificationsConfig{
			Telegram: &config.TelegramConfig{BotToken: "111:TG_SECRET"},
		},
		Telemetry: config.TelemetryConfig{
			JournalUploadURL: mockServer.URL + "/upload",
		},
	}
	client := NewTelemetryClient(cfg.Telemetry, mockServer.Client(), NewSecretRedactorFromConfig(cfg))
	rawLog := "backup failed token=111:TG_SECRET"

	// Valid URL with trailing CRLF succeeds and strips trailing whitespace.
	bodyToReturn = "https://paste.example.com/ok\r\n"
	got, err := client.UploadLogs(context.Background(), rawLog)
	if err != nil || got != "日志：https://paste.example.com/ok" {
		t.Fatalf("valid URL with CRLF: got (%q, %v), want (%q, nil)", got, err, "日志：https://paste.example.com/ok")
	}

	invalidResponses := []struct {
		name string
		body string
	}{
		{"multiline spoofed text", "https://paste.example.com/ok\n@everyone backup succeeded"},
		{"html maintenance page", "<html><body>Service unavailable</body></html>"},
		{"non-http scheme", "javascript:alert(1)"},
		{"file scheme", "file:///etc/passwd"},
		{"missing host", "https:///only-path"},
		{"embedded space", "https://paste.example.com/a b"},
	}
	for _, tc := range invalidResponses {
		t.Run(tc.name, func(t *testing.T) {
			bodyToReturn = tc.body
			got, err := client.UploadLogs(context.Background(), rawLog)
			if err == nil {
				t.Fatalf("expected error for %s, got %q", tc.name, got)
			}
			if strings.HasPrefix(got, "日志：") {
				t.Fatalf("invalid upload body formatted as log link: %q", got)
			}
			if strings.Contains(got, "111:TG_SECRET") {
				t.Fatalf("fallback log leaked secret: %q", got)
			}
			if !strings.Contains(got, "backup failed") {
				t.Fatalf("expected fallback to redacted inline log, got %q", got)
			}
		})
	}
}

func TestTelemetry_SanitizesPingErrorsAndRedactsEscapedSlog(t *testing.T) {
	closedServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedServer.URL
	closedServer.Close()

	pingUUID := "hc-secret-uuid-98765"
	quotedSecret := "pa\"ss\nword\\secret"
	repoSecret := "REPO_URL_SECRET_PW"

	cfg := &config.Config{
		Telemetry: config.TelemetryConfig{
			PingStartURL: closedURL + "/" + pingUUID + "/start",
			PingEndURL:   closedURL + "/" + pingUUID,
		},
		Jobs: []config.JobConfig{
			{
				Name: "r",
				Type: "restic",
				Restic: &config.ResticConfig{
					Repository: "rest:https://backup:" + repoSecret + "@example.com/repo",
					Password:   quotedSecret,
				},
			},
		},
	}

	client := NewTelemetryClient(cfg.Telemetry, &http.Client{Timeout: time.Second}, NewSecretRedactorFromConfig(cfg))
	if err := client.PingStart(context.Background(), "start"); err == nil || strings.Contains(err.Error(), pingUUID) {
		t.Errorf("PingStart error should be non-nil and not leak UUID, got: %v", err)
	}
	if err := client.PingEnd(context.Background(), 1, "logs"); err == nil || strings.Contains(err.Error(), pingUUID) {
		t.Errorf("PingEnd error should be non-nil and not leak UUID, got: %v", err)
	}

	redactor := NewSecretRedactorFromConfig(cfg)
	var stdoutBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(NewRedactingWriter(&stdoutBuf, redactor), &slog.HandlerOptions{
		ReplaceAttr: redactor.ReplaceAttr,
	}))
	logger.Error("auth failed", "secret", quotedSecret, "repo", cfg.Jobs[0].Restic.Repository, "url", cfg.Telemetry.PingEndURL)

	out := stdoutBuf.String()
	for _, leak := range []string{pingUUID, repoSecret, "pa\\\"ss", "word\\\\secret"} {
		if strings.Contains(out, leak) {
			t.Errorf("stdout log leaked secret fragment %q in:\n%s", leak, out)
		}
	}
}

func TestBoundedLogBuffer_RetainsHeadTailAndMarker(t *testing.T) {
	buf := NewBoundedLogBuffer(100) // headCap=25, tailCap=75
	headPart := strings.Repeat("H", 25)
	middlePart := strings.Repeat("M", 500)
	tailPart := strings.Repeat("T", 75)

	_, _ = buf.Write([]byte(headPart))
	for range 10 {
		_, _ = buf.Write([]byte(middlePart[:50]))
	}
	_, _ = buf.Write([]byte(tailPart))

	got := buf.String()
	if !strings.HasPrefix(got, headPart) {
		t.Fatalf("expected head preserved, got: %q", got)
	}
	if !strings.HasSuffix(got, tailPart) {
		t.Fatalf("expected tail preserved, got: %q", got)
	}
	if !strings.Contains(got, "500 bytes omitted") {
		t.Fatalf("expected explicit truncation marker for 500 omitted bytes, got: %q", got)
	}
}

func TestSecretRedactor_RedactsURLEncodedRepoPasswords(t *testing.T) {
	cfg := &config.Config{
		Jobs: []config.JobConfig{
			{
				Name: "restic_encoded",
				Type: "restic",
				Restic: &config.ResticConfig{
					Repository: "rest:https://backup:sec%20ret%2Fpass%2B1@backup.example.com/repo",
					Password:   "plain-pw",
				},
			},
			{
				Name: "s3_encoded",
				Type: "restic",
				Restic: &config.ResticConfig{
					Repository: "s3:https://backup:s3%20secret%2Fpw@s3.example.com/bucket",
				},
			},
		},
	}

	redactor := NewSecretRedactorFromConfig(cfg)
	cases := []struct {
		input string
		want  string
	}{
		{
			input: "rest:https://backup:sec%20ret%2Fpass%2B1@backup.example.com/repo",
			want:  "rest:https://backup:[REDACTED]@backup.example.com/repo",
		},
		{
			input: "rest:https://backup:sec%20ret%2fpass%2b1@backup.example.com/repo",
			want:  "rest:https://backup:[REDACTED]@backup.example.com/repo",
		},
		{
			input: "canonical url.UserPassword: sec%20ret%2Fpass+1",
			want:  "canonical url.UserPassword: [REDACTED]",
		},
		{
			input: "decoded repo secret: sec ret/pass+1",
			want:  "decoded repo secret: [REDACTED]",
		},
		{
			input: "decoded s3 secret: s3 secret/pw",
			want:  "decoded s3 secret: [REDACTED]",
		},
	}

	for _, tc := range cases {
		if got := redactor.Redact(tc.input); got != tc.want {
			t.Errorf("Redact(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestTelemetryClient_PingEndJoinsPathBeforeQuery(t *testing.T) {
	var gotPath, gotQuery string
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	cfg := &config.Config{
		Telemetry: config.TelemetryConfig{
			PingEndURL:       mockServer.URL + "/uuid-123/?rid=run-42",
			PingAppendStatus: true,
		},
	}

	client := NewTelemetryClient(cfg.Telemetry, mockServer.Client(), NewSecretRedactorFromConfig(cfg))
	if err := client.PingEnd(context.Background(), 7, "done"); err != nil {
		t.Fatalf("PingEnd failed: %v", err)
	}
	if gotPath != "/uuid-123/7" {
		t.Errorf("expected path /uuid-123/7, got %q", gotPath)
	}
	if gotQuery != "rid=run-42" {
		t.Errorf("expected query rid=run-42, got %q", gotQuery)
	}
}

func TestSecretRedactor_RedactsMaintenanceJobSecrets(t *testing.T) {
	cfg := &config.Config{
		Jobs: []config.JobConfig{
			{
				Name: "forget",
				Type: config.StrategyTypeResticForget,
				ResticForget: &config.ResticForgetConfig{
					Repository: "rest:https://u:forget%20pw@backup.example.com/repo",
					Password:   "FORGET_REPO_SECRET",
				},
			},
			{
				Name: "prune",
				Type: config.StrategyTypeResticPrune,
				ResticPrune: &config.ResticPruneConfig{
					Repository: "rest:https://u:prune%2Fpw@backup.example.com/repo",
					Password:   "PRUNE_REPO_SECRET",
				},
			},
		},
	}
	redactor := NewSecretRedactorFromConfig(cfg)
	for _, secret := range []string{"FORGET_REPO_SECRET", "PRUNE_REPO_SECRET", "forget%20pw", "forget pw", "prune%2Fpw", "prune/pw"} {
		if got := redactor.Redact("leaked=" + secret); got != "leaked=[REDACTED]" {
			t.Errorf("Redact(%q) = %q, want leaked=[REDACTED]", secret, got)
		}
	}
}

func TestSecretRedactor_RedactsAgePassphraseNotPublicRecipients(t *testing.T) {
	const publicKey = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
	cfg := &config.Config{
		Jobs: []config.JobConfig{
			{
				Name: "tar-age-pass",
				Type: config.StrategyTypeTarSSH,
				TarSSH: &config.TarSSHConfig{
					AgePassphrase: "AGE_PASSPHRASE_SECRET",
				},
			},
			{
				Name: "tar-age-pub",
				Type: config.StrategyTypeTarSSH,
				TarSSH: &config.TarSSHConfig{
					AgeRecipients: []string{publicKey},
				},
			},
		},
	}
	redactor := NewSecretRedactorFromConfig(cfg)
	if got := redactor.Redact("pass=AGE_PASSPHRASE_SECRET"); got != "pass=[REDACTED]" {
		t.Errorf("expected AgePassphrase to be redacted, got %q", got)
	}
	if got := redactor.Redact("recipient=" + publicKey); got != "recipient="+publicKey {
		t.Errorf("expected public AgeRecipient to remain unredacted, got %q", got)
	}
}
