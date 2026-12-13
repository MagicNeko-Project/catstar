package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

const (
	notifyUserAgent = "netheal"
	maxDrainBytes   = 4096
)

// EventKind classifies post-mortem and circuit-breaker lifecycle notifications.
type EventKind string

const (
	EventRecovered   EventKind = "recovered"
	EventCircuitOpen EventKind = "circuit_open"
)

// ActionRecord records a recovery action attempted during an outage incident.
type ActionRecord struct {
	Name   string            `json:"name"`
	Type   config.ActionType `json:"type"`
	At     time.Time         `json:"at"`
	BootID string            `json:"boot_id,omitempty"`
	Error  string            `json:"error,omitempty"`
}

// Event is a durable notification queued in state.json and delivered once connectivity permits.
type Event struct {
	ID               string         `json:"id"`
	Kind             EventKind      `json:"kind"`
	Host             string         `json:"host"`
	Timestamp        time.Time      `json:"timestamp"`
	StartedAt        time.Time      `json:"started_at"`
	DurationSeconds  int64          `json:"duration_seconds"`
	TotalFailures    int            `json:"total_failures"`
	Actions          []ActionRecord `json:"actions,omitempty"`
	Reboots          int            `json:"reboots"`
	Reason           string         `json:"reason,omitempty"`
	DeliveredTargets []string       `json:"delivered_targets,omitempty"`
	Attempts         int            `json:"attempts"`
}

// FormatSummary renders a concise title and plain-text incident summary.
func FormatSummary(ev Event) (title, body string) {
	host := ev.Host
	if host == "" {
		host = "host"
	}

	switch ev.Kind {
	case EventRecovered:
		title = fmt.Sprintf("[%s] Connectivity restored", host)
	case EventCircuitOpen:
		title = fmt.Sprintf("[%s] Recovery circuit open", host)
	default:
		title = fmt.Sprintf("[%s] Network event (%s)", host, ev.Kind)
	}

	var b strings.Builder
	duration := time.Duration(ev.DurationSeconds) * time.Second
	if ev.Kind == EventRecovered {
		fmt.Fprintf(&b, "Connectivity restored on %s after %s (%d failed probe cycles", host, duration, ev.TotalFailures)
		if ev.Reboots > 0 {
			fmt.Fprintf(&b, ", %d reboot(s)", ev.Reboots)
		}
		b.WriteString(").")
	} else {
		fmt.Fprintf(&b, "Recovery halted on %s after %s (%d failed probe cycles", host, duration, ev.TotalFailures)
		if ev.Reboots > 0 {
			fmt.Fprintf(&b, ", %d reboot(s)", ev.Reboots)
		}
		b.WriteString(").")
	}

	if ev.Reason != "" {
		fmt.Fprintf(&b, "\nReason: %s", ev.Reason)
	}
	if len(ev.Actions) > 0 {
		b.WriteString("\nActions:")
		for _, act := range ev.Actions {
			status := "ok"
			if act.Error != "" {
				status = "error: " + act.Error
			}
			fmt.Fprintf(&b, "\n- %s %s (%s)", act.At.UTC().Format(time.RFC3339), act.Name, status)
		}
	}
	return title, b.String()
}

// Dispatcher sends deferred notifications to configured ntfy and webhook endpoints.
type Dispatcher struct {
	targets []config.NotificationConfig
	client  *http.Client
}

// NewDispatcher creates a Dispatcher for the validated notification targets.
func NewDispatcher(targets []config.NotificationConfig) *Dispatcher {
	copied := make([]config.NotificationConfig, len(targets))
	copy(copied, targets)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true

	return &Dispatcher{
		targets: copied,
		client:  &http.Client{Transport: transport},
	}
}

// TargetNames returns the configured notification target names in order.
func (d *Dispatcher) TargetNames() []string {
	names := make([]string, len(d.targets))
	for i, t := range d.targets {
		names[i] = t.Name
	}
	return names
}

// HasTargets reports whether at least one notification target is configured.
func (d *Dispatcher) HasTargets() bool {
	return len(d.targets) > 0
}

// Send delivers an event to all configured targets not yet listed in event.DeliveredTargets.
// It returns newly delivered target names and a map of errors for targets that failed.
func (d *Dispatcher) Send(ctx context.Context, ev Event) (newlyDelivered []string, failures map[string]error) {
	if len(d.targets) == 0 {
		return nil, nil
	}

	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, target := range d.targets {
		if slices.Contains(ev.DeliveredTargets, target.Name) {
			continue
		}
		wg.Go(func() {
			reqCtx, cancel := context.WithTimeout(ctx, target.TimeoutDuration())
			defer cancel()

			err := d.sendOne(reqCtx, target, ev)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if failures == nil {
					failures = make(map[string]error)
				}
				failures[target.Name] = err
			} else {
				newlyDelivered = append(newlyDelivered, target.Name)
			}
		})
	}
	wg.Wait()
	return newlyDelivered, failures
}

func (d *Dispatcher) sendOne(ctx context.Context, target config.NotificationConfig, ev Event) error {
	switch target.Type {
	case config.NotifyNtfy:
		return d.sendNtfy(ctx, target, ev)
	case config.NotifyWebhook:
		return d.sendWebhook(ctx, target, ev)
	default:
		return fmt.Errorf("unsupported notification type %q", target.Type)
	}
}

func (d *Dispatcher) sendNtfy(ctx context.Context, target config.NotificationConfig, ev Event) error {
	title, body := FormatSummary(ev)
	title = strings.NewReplacer("\r", " ", "\n", " ").Replace(title)
	endpoint, err := url.JoinPath(target.URL, url.PathEscape(target.Topic))
	if err != nil {
		return fmt.Errorf("build ntfy endpoint: %w", sanitizeRequestError(err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("build ntfy request: %w", sanitizeRequestError(err))
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", notifyUserAgent)
	req.Header.Set("Title", title)

	if ev.Kind == EventCircuitOpen {
		req.Header.Set("Priority", "5")
		req.Header.Set("Tags", "rotating_light,network")
	} else {
		req.Header.Set("Priority", "3")
		req.Header.Set("Tags", "white_check_mark,network")
	}
	for k, v := range target.Headers {
		req.Header.Set(k, v)
	}
	if target.ResolvedToken != "" {
		req.Header.Set("Authorization", "Bearer "+target.ResolvedToken)
	}

	return d.doRequest(req, "ntfy")
}

type webhookPayload struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Event   Event  `json:"event"`
}

func (d *Dispatcher) sendWebhook(ctx context.Context, target config.NotificationConfig, ev Event) error {
	title, summary := FormatSummary(ev)
	payload, err := json.Marshal(webhookPayload{
		Title:   title,
		Summary: summary,
		Event:   ev,
	})
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", sanitizeRequestError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", notifyUserAgent)
	for k, v := range target.Headers {
		req.Header.Set(k, v)
	}
	if target.ResolvedToken != "" {
		req.Header.Set("Authorization", "Bearer "+target.ResolvedToken)
	}

	return d.doRequest(req, "webhook")
}

func (d *Dispatcher) doRequest(req *http.Request, label string) error {
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s request failed: %w", label, sanitizeRequestError(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%s returned HTTP %d", label, resp.StatusCode)
	}
	return nil
}

// sanitizeRequestError strips query parameters and credentials from url.Error messages.
func sanitizeRequestError(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		sanitizedURL := "<redacted-url>"
		if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil {
			parsed.User = nil
			parsed.RawQuery = ""
			parsed.Fragment = ""
			sanitizedURL = parsed.String()
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: sanitizedURL,
			Err: urlErr.Err,
		}
	}
	return err
}
