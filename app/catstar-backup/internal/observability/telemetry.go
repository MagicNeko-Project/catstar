package observability

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

const (
	maxUploadResponseBytes = 4096
	maxHTTPRedirects       = 10
	redactedPlaceholder    = "[REDACTED]"
)

// SanitizeRequestError strips the request URL from *url.Error so secret-bearing
// URLs (Healthchecks.io UUIDs, tokens, webhooks) never leak into error strings.
func SanitizeRequestError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s request failed: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// SecretRedactor replaces sensitive strings with a fixed placeholder.
type SecretRedactor struct {
	replacer *strings.Replacer
}

// NewSecretRedactor constructs a redactor from the provided secret values.
func NewSecretRedactor(secrets []string) *SecretRedactor {
	unique := make([]string, 0, len(secrets))
	seen := make(map[string]struct{}, len(secrets))
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if _, exists := seen[secret]; exists {
			continue
		}
		seen[secret] = struct{}{}
		unique = append(unique, secret)
	}
	if len(unique) == 0 {
		return &SecretRedactor{}
	}
	// Replace longer secrets first so substrings do not leave partial tokens behind.
	slices.SortFunc(unique, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})

	pairs := make([]string, 0, len(unique)*2)
	for _, secret := range unique {
		pairs = append(pairs, secret, redactedPlaceholder)
	}
	return &SecretRedactor{replacer: strings.NewReplacer(pairs...)}
}

func extractRepoPassword(repo string) string {
	candidate := strings.TrimPrefix(repo, "rest:")
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.User == nil {
		return ""
	}
	pw, _ := parsed.User.Password()
	return pw
}

// NewSecretRedactorFromConfig extracts all configured credentials and secret-bearing URLs.
func NewSecretRedactorFromConfig(cfg *config.Config) *SecretRedactor {
	if cfg == nil {
		return &SecretRedactor{}
	}
	var secrets []string
	if cfg.Notifications.Telegram != nil {
		secrets = append(secrets, cfg.Notifications.Telegram.BotToken)
	}
	if cfg.Notifications.Discord != nil {
		secrets = append(secrets, cfg.Notifications.Discord.WebhookURL)
	}
	secrets = append(secrets, cfg.Telemetry.PingStartURL, cfg.Telemetry.PingEndURL, cfg.Telemetry.JournalUploadURL)
	for _, job := range cfg.Jobs {
		if job.Restic != nil {
			secrets = append(secrets, job.Restic.Password, extractRepoPassword(job.Restic.Repository))
		}
		if job.BtrfsRestic != nil {
			secrets = append(secrets, job.BtrfsRestic.Password, extractRepoPassword(job.BtrfsRestic.Repository))
		}
		if job.TarSSH != nil {
			secrets = append(secrets, job.TarSSH.OpenSSLPassword)
		}
	}
	return NewSecretRedactor(secrets)
}

// Redact scrubs all registered secrets from input.
func (r *SecretRedactor) Redact(input string) string {
	if r == nil || r.replacer == nil || input == "" {
		return input
	}
	return r.replacer.Replace(input)
}

// ReplaceAttr is a slog.HandlerOptions.ReplaceAttr hook that redacts secrets
// before TextHandler escapes quotes, backslashes, or newlines.
func (r *SecretRedactor) ReplaceAttr(_ []string, attr slog.Attr) slog.Attr {
	if r == nil || r.replacer == nil {
		return attr
	}
	switch attr.Value.Kind() {
	case slog.KindString:
		return slog.String(attr.Key, r.Redact(attr.Value.String()))
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok && err != nil {
			return slog.String(attr.Key, r.Redact(err.Error()))
		}
	}
	return attr
}

type redactingWriter struct {
	dst      io.Writer
	redactor *SecretRedactor
}

// NewRedactingWriter wraps dst so all written bytes are scrubbed before reaching dst.
func NewRedactingWriter(dst io.Writer, redactor *SecretRedactor) io.Writer {
	if redactor == nil || redactor.replacer == nil {
		return dst
	}
	return &redactingWriter{dst: dst, redactor: redactor}
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	scrubbed := w.redactor.Redact(string(p))
	if _, err := io.WriteString(w.dst, scrubbed); err != nil {
		return 0, err
	}
	return len(p), nil
}

// NewHardenedHTTPClient returns an http.Client that refuses cross-host and
// scheme-downgrade redirects and strips sensitive headers on redirects.
func NewHardenedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
			}
			initial := via[0].URL
			if !strings.EqualFold(req.URL.Hostname(), initial.Hostname()) {
				return fmt.Errorf("refusing cross-host redirect from %q to %q", initial.Hostname(), req.URL.Hostname())
			}
			if strings.EqualFold(initial.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing scheme downgrade redirect from %q to %q", initial.Scheme, req.URL.Scheme)
			}
			req.Header.Del("Referer")
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		},
	}
}

// LogBuffer is a thread-safe in-memory buffer that captures log output.
type LogBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func NewLogBuffer() *LogBuffer {
	return &LogBuffer{}
}

func (logBuffer *LogBuffer) Write(payload []byte) (int, error) {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()
	return logBuffer.buffer.Write(payload)
}

func (logBuffer *LogBuffer) String() string {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()
	return logBuffer.buffer.String()
}

// HTTPDoer abstracts HTTP client transport for testing.
type HTTPDoer interface {
	Do(request *http.Request) (*http.Response, error)
}

// TelemetryClient handles start/stop HTTP pings and log uploads.
type TelemetryClient struct {
	config     *config.Config
	httpClient HTTPDoer
	redactor   *SecretRedactor
}

func NewTelemetryClient(configuration *config.Config, httpClient HTTPDoer) *TelemetryClient {
	return &TelemetryClient{
		config:     configuration,
		httpClient: httpClient,
		redactor:   NewSecretRedactorFromConfig(configuration),
	}
}

// PingStart sends the initialization telemetry payload.
func (telemetry *TelemetryClient) PingStart(ctx context.Context, message string) error {
	if telemetry.config.Telemetry.PingStartURL == "" {
		return nil
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, telemetry.config.Telemetry.PingStartURL, strings.NewReader(telemetry.redactor.Redact(message)))
	if err != nil {
		return fmt.Errorf("failed to create start ping request: %w", SanitizeRequestError(err))
	}
	request.Header.Set("Content-Type", "text/plain")

	response, err := telemetry.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("failed to execute start ping: %w", SanitizeRequestError(err))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)

	if response.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("ping start failed with status code: %d", response.StatusCode)
	}
	return nil
}

// PingEnd sends the completion telemetry payload.
func (telemetry *TelemetryClient) PingEnd(ctx context.Context, statusCode int, logText string) error {
	if telemetry.config.Telemetry.PingEndURL == "" {
		return nil
	}

	endpointURL := telemetry.config.Telemetry.PingEndURL
	if telemetry.config.Telemetry.PingAppendStatus {
		endpointURL = fmt.Sprintf("%s/%d", endpointURL, statusCode)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, strings.NewReader(telemetry.redactor.Redact(logText)))
	if err != nil {
		return fmt.Errorf("failed to create end ping request: %w", SanitizeRequestError(err))
	}
	request.Header.Set("Content-Type", "text/plain")

	response, err := telemetry.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("failed to execute end ping: %w", SanitizeRequestError(err))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)

	if response.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("ping end failed with status code: %d", response.StatusCode)
	}
	return nil
}

// UploadLogs uploads captured logs to a remote journal or paste endpoint.
// On failure, it returns the redacted inline log along with a sanitized error.
func (telemetry *TelemetryClient) UploadLogs(ctx context.Context, logText string) (string, error) {
	redactedLog := telemetry.redactor.Redact(logText)
	if telemetry.config.Telemetry.JournalUploadURL == "" {
		return redactedLog, nil
	}

	var payloadBuffer bytes.Buffer
	multipartWriter := multipart.NewWriter(&payloadBuffer)

	formFileWriter, err := multipartWriter.CreateFormFile("logs", "backup.log")
	if err != nil {
		return redactedLog, fmt.Errorf("failed to create log upload form: %w", err)
	}
	if _, err := io.Copy(formFileWriter, strings.NewReader(redactedLog)); err != nil {
		return redactedLog, fmt.Errorf("failed to write log upload payload: %w", err)
	}
	if err := multipartWriter.Close(); err != nil {
		return redactedLog, fmt.Errorf("failed to finalize log upload payload: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, telemetry.config.Telemetry.JournalUploadURL, &payloadBuffer)
	if err != nil {
		return redactedLog, fmt.Errorf("failed to create log upload request: %w", SanitizeRequestError(err))
	}
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())

	response, err := telemetry.httpClient.Do(request)
	if err != nil {
		return redactedLog, fmt.Errorf("failed to execute log upload: %w", SanitizeRequestError(err))
	}
	defer response.Body.Close()

	if response.StatusCode >= http.StatusBadRequest {
		_, _ = io.Copy(io.Discard, response.Body)
		return redactedLog, fmt.Errorf("log upload failed with status code: %d", response.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, maxUploadResponseBytes+1))
	if err != nil {
		return redactedLog, fmt.Errorf("failed to read log upload response: %w", err)
	}
	if len(bodyBytes) > maxUploadResponseBytes {
		return redactedLog, fmt.Errorf("log upload response exceeded %d bytes", maxUploadResponseBytes)
	}

	trimmed := strings.TrimSpace(string(bodyBytes))
	if trimmed == "" {
		return redactedLog, fmt.Errorf("log upload returned empty response body")
	}

	return fmt.Sprintf("日志：%s", trimmed), nil
}
