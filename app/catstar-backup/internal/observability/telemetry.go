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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
)

const (
	maxUploadResponseBytes   = 4096
	maxHTTPRedirects         = 10
	defaultMaxLogBufferBytes = 1024 * 1024 // 1 MiB
	redactedPlaceholder      = "[REDACTED]"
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

func addPercentEncodedVariants(dst *[]string, secret string) {
	if secret == "" {
		return
	}
	addWithHexCases := func(v string) {
		if v == "" {
			return
		}
		*dst = append(*dst, v)
		if lower := normalizePercentHex(v, false); lower != v {
			*dst = append(*dst, lower)
		}
		if upper := normalizePercentHex(v, true); upper != v {
			*dst = append(*dst, upper)
		}
	}

	addWithHexCases(secret)
	if userInfo := url.UserPassword("u", secret).String(); strings.HasPrefix(userInfo, "u:") {
		addWithHexCases(userInfo[2:])
	}
	queryEscaped := url.QueryEscape(secret)
	addWithHexCases(queryEscaped)
	if rfc3986 := strings.ReplaceAll(queryEscaped, "+", "%20"); rfc3986 != queryEscaped {
		addWithHexCases(rfc3986)
	}
}

func normalizePercentHex(s string, upper bool) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexByte(s[i+1]) && isHexByte(s[i+2]) {
			out.WriteByte('%')
			out.WriteByte(caseHex(s[i+1], upper))
			out.WriteByte(caseHex(s[i+2], upper))
			i += 2
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func caseHex(b byte, upper bool) byte {
	if upper && b >= 'a' && b <= 'f' {
		return b - ('a' - 'A')
	}
	if !upper && b >= 'A' && b <= 'F' {
		return b + ('a' - 'A')
	}
	return b
}

func extractRepoSecrets(repo string) []string {
	var out []string
	candidate := repo
	if schemeIdx := strings.Index(repo, "://"); schemeIdx > 0 {
		// Strip restic backend prefixes like "rest:" or "s3:" before parsing.
		prefix := repo[:schemeIdx]
		if colonIdx := strings.LastIndexByte(prefix, ':'); colonIdx >= 0 {
			candidate = repo[colonIdx+1:]
		}
	}

	if parsed, err := url.Parse(candidate); err == nil && parsed.User != nil {
		if pw, ok := parsed.User.Password(); ok && pw != "" {
			addPercentEncodedVariants(&out, pw)
		}
	}
	if schemeIdx := strings.Index(candidate, "://"); schemeIdx >= 0 {
		authority := candidate[schemeIdx+3:]
		if slashIdx := strings.IndexAny(authority, "/?#"); slashIdx >= 0 {
			authority = authority[:slashIdx]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			userinfo := authority[:atIdx]
			if colonIdx := strings.IndexByte(userinfo, ':'); colonIdx >= 0 {
				if rawPw := userinfo[colonIdx+1:]; rawPw != "" {
					addPercentEncodedVariants(&out, rawPw)
					if decoded, err := url.PathUnescape(rawPw); err == nil && decoded != "" && decoded != rawPw {
						addPercentEncodedVariants(&out, decoded)
					}
				}
			}
		}
	}
	return out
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
			secrets = append(secrets, job.Restic.Password)
			secrets = append(secrets, extractRepoSecrets(job.Restic.Repository)...)
		}
		if job.BtrfsRestic != nil {
			secrets = append(secrets, job.BtrfsRestic.Password)
			secrets = append(secrets, extractRepoSecrets(job.BtrfsRestic.Repository)...)
		}
		if job.ResticForget != nil {
			secrets = append(secrets, job.ResticForget.Password)
			secrets = append(secrets, extractRepoSecrets(job.ResticForget.Repository)...)
		}
		if job.ResticPrune != nil {
			secrets = append(secrets, job.ResticPrune.Password)
			secrets = append(secrets, extractRepoSecrets(job.ResticPrune.Repository)...)
		}
		if job.TarSSH != nil {
			secrets = append(secrets, job.TarSSH.OpenSSLPassword, job.TarSSH.AgePassphrase)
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

// LogBuffer is a thread-safe, memory-bounded buffer that retains both the
// beginning (head) and most recent (tail) log output when capacity is exceeded,
// inserting an explicit truncation marker in String().
type LogBuffer struct {
	mutex     sync.Mutex
	headCap   int
	tailCap   int
	head      []byte
	tail      []byte
	tailStart int
	tailLen   int
	dropped   int64
}

func NewLogBuffer() *LogBuffer {
	return NewBoundedLogBuffer(defaultMaxLogBufferBytes)
}

func NewBoundedLogBuffer(maxBytes int) *LogBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultMaxLogBufferBytes
	}
	headCap := maxBytes / 4
	return &LogBuffer{
		headCap: headCap,
		tailCap: maxBytes - headCap,
	}
}

func (logBuffer *LogBuffer) Write(payload []byte) (int, error) {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()

	rem := payload
	if len(logBuffer.head) < logBuffer.headCap {
		space := logBuffer.headCap - len(logBuffer.head)
		take := min(space, len(rem))
		logBuffer.head = append(logBuffer.head, rem[:take]...)
		rem = rem[take:]
	}

	if len(rem) == 0 || logBuffer.tailCap == 0 {
		logBuffer.dropped += int64(len(rem))
		return len(payload), nil
	}

	if logBuffer.tail == nil {
		logBuffer.tail = make([]byte, logBuffer.tailCap)
	}

	if len(rem) >= logBuffer.tailCap {
		overflow := len(rem) - logBuffer.tailCap
		logBuffer.dropped += int64(logBuffer.tailLen) + int64(overflow)
		copy(logBuffer.tail, rem[overflow:])
		logBuffer.tailStart = 0
		logBuffer.tailLen = logBuffer.tailCap
		return len(payload), nil
	}

	for len(rem) > 0 {
		writePos := (logBuffer.tailStart + logBuffer.tailLen) % logBuffer.tailCap
		contiguous := logBuffer.tailCap - writePos
		chunk := min(contiguous, len(rem))
		copy(logBuffer.tail[writePos:writePos+chunk], rem[:chunk])

		free := logBuffer.tailCap - logBuffer.tailLen
		if chunk > free {
			overwritten := chunk - free
			logBuffer.tailStart = (logBuffer.tailStart + overwritten) % logBuffer.tailCap
			logBuffer.tailLen = logBuffer.tailCap
			logBuffer.dropped += int64(overwritten)
		} else {
			logBuffer.tailLen += chunk
		}
		rem = rem[chunk:]
	}

	return len(payload), nil
}

func (logBuffer *LogBuffer) String() string {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()

	var out strings.Builder
	extra := 0
	if logBuffer.dropped > 0 {
		extra = 64
	}
	out.Grow(len(logBuffer.head) + logBuffer.tailLen + extra)
	out.Write(logBuffer.head)
	if logBuffer.dropped > 0 {
		fmt.Fprintf(&out, "\n... [log truncated: %d bytes omitted] ...\n", logBuffer.dropped)
	}
	if logBuffer.tailLen > 0 {
		firstLen := min(logBuffer.tailLen, logBuffer.tailCap-logBuffer.tailStart)
		out.Write(logBuffer.tail[logBuffer.tailStart : logBuffer.tailStart+firstLen])
		if rest := logBuffer.tailLen - firstLen; rest > 0 {
			out.Write(logBuffer.tail[:rest])
		}
	}
	return out.String()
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
		joinedURL, err := url.JoinPath(endpointURL, strconv.Itoa(statusCode))
		if err != nil {
			return fmt.Errorf("failed to construct end ping URL: %w", SanitizeRequestError(err))
		}
		endpointURL = joinedURL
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

	uploadURL, err := validateUploadResponseURL(string(bodyBytes))
	if err != nil {
		return redactedLog, err
	}

	return fmt.Sprintf("日志：%s", uploadURL), nil
}

func validateUploadResponseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("log upload returned empty response body")
	}
	for _, r := range trimmed {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", errors.New("log upload returned non-URL response body")
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", errors.New("log upload returned invalid HTTP(S) URL")
	}
	return trimmed, nil
}
