package notify

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"sync"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/observability"
)

const defaultNotificationTimeout = 10 * time.Second

// HTTPDoer abstracts HTTP client transport for testing.
type HTTPDoer interface {
	Do(request *http.Request) (*http.Response, error)
}

// Notifier defines the interface for sending notifications.
type Notifier interface {
	Send(ctx context.Context, message string) error
	SendSummary(ctx context.Context, message string) error
	Name() string
}

// CompositeNotifier dispatches messages to multiple notifiers concurrently.
type CompositeNotifier struct {
	notifiers []Notifier
	logger    *slog.Logger
}

// NewCompositeNotifier builds a composite notifier based on configuration.
func NewCompositeNotifier(configuration *config.Config, logger *slog.Logger, httpClient HTTPDoer) *CompositeNotifier {
	var notifiers []Notifier

	if configuration.Notifications.Telegram != nil {
		notifiers = append(notifiers, &telegramNotifier{
			token:       configuration.Notifications.Telegram.BotToken,
			chatID:      configuration.Notifications.Telegram.ChatID,
			skipSummary: configuration.Notifications.Telegram.SkipSummary,
			client:      httpClient,
		})
	}

	if configuration.Notifications.Discord != nil {
		notifiers = append(notifiers, &discordNotifier{
			webhookURL:  configuration.Notifications.Discord.WebhookURL,
			username:    configuration.Notifications.Discord.Username,
			skipSummary: configuration.Notifications.Discord.SkipSummary,
			client:      httpClient,
		})
	}

	if configuration.Notifications.Debug != nil && configuration.Notifications.Debug.Enabled {
		notifiers = append(notifiers, &debugNotifier{
			skipSummary: configuration.Notifications.Debug.SkipSummary,
			logger:      logger,
		})
	}

	return &CompositeNotifier{
		notifiers: notifiers,
		logger:    logger,
	}
}

func (composite *CompositeNotifier) dispatch(ctx context.Context, label string, send func(context.Context, Notifier) error) {
	if len(composite.notifiers) == 0 {
		return
	}

	var waitGroup sync.WaitGroup
	for _, notifier := range composite.notifiers {
		waitGroup.Go(func() {
			timeoutContext, cancelTimeout := context.WithTimeout(ctx, defaultNotificationTimeout)
			defer cancelTimeout()

			if err := send(timeoutContext, notifier); err != nil {
				composite.logger.Error(label,
					"notifier", notifier.Name(),
					"error", err,
				)
			}
		})
	}
	waitGroup.Wait()
}

// Send dispatches a message concurrently to all registered notifiers.
func (composite *CompositeNotifier) Send(ctx context.Context, message string) {
	composite.dispatch(ctx, "Failed to dispatch notification", func(ctx context.Context, n Notifier) error {
		return n.Send(ctx, message)
	})
}

// SendSummary dispatches a summary message, respecting individual skip flags.
func (composite *CompositeNotifier) SendSummary(ctx context.Context, message string) {
	composite.dispatch(ctx, "Failed to dispatch summary notification", func(ctx context.Context, n Notifier) error {
		return n.SendSummary(ctx, message)
	})
}

// --- Telegram Notifier ---

type telegramNotifier struct {
	token       string
	chatID      string
	skipSummary bool
	baseURL     string
	client      HTTPDoer
}

func (telegram *telegramNotifier) Name() string { return "telegram" }

func (telegram *telegramNotifier) Send(ctx context.Context, message string) error {
	endpointURL := telegram.baseURL
	if endpointURL == "" {
		endpointURL = fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", telegram.token)
	}

	var payloadBuffer bytes.Buffer
	multipartWriter := multipart.NewWriter(&payloadBuffer)
	_ = multipartWriter.WriteField("chat_id", telegram.chatID)
	_ = multipartWriter.WriteField("text", message)
	_ = multipartWriter.Close()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, &payloadBuffer)
	if err != nil {
		return fmt.Errorf("failed to create telegram request: %w", observability.SanitizeRequestError(err))
	}
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())

	response, err := telegram.client.Do(request)
	if err != nil {
		return fmt.Errorf("failed to dispatch telegram notification: %w", observability.SanitizeRequestError(err))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)

	if response.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("telegram API returned status code: %d", response.StatusCode)
	}
	return nil
}

func (telegram *telegramNotifier) SendSummary(ctx context.Context, message string) error {
	if telegram.skipSummary {
		return nil
	}
	return telegram.Send(ctx, message)
}

// --- Discord Notifier ---

type discordNotifier struct {
	webhookURL  string
	username    string
	skipSummary bool
	client      HTTPDoer
}

func (discord *discordNotifier) Name() string { return "discord" }

func (discord *discordNotifier) Send(ctx context.Context, message string) error {
	var payloadBuffer bytes.Buffer
	multipartWriter := multipart.NewWriter(&payloadBuffer)
	_ = multipartWriter.WriteField("username", discord.username)
	_ = multipartWriter.WriteField("content", message)
	_ = multipartWriter.Close()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, discord.webhookURL, &payloadBuffer)
	if err != nil {
		return fmt.Errorf("failed to create discord request: %w", observability.SanitizeRequestError(err))
	}
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())

	response, err := discord.client.Do(request)
	if err != nil {
		return fmt.Errorf("failed to dispatch discord notification: %w", observability.SanitizeRequestError(err))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)

	if response.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("discord API returned status code: %d", response.StatusCode)
	}
	return nil
}

func (discord *discordNotifier) SendSummary(ctx context.Context, message string) error {
	if discord.skipSummary {
		return nil
	}
	return discord.Send(ctx, message)
}

// --- Debug Notifier ---

type debugNotifier struct {
	skipSummary bool
	logger      *slog.Logger
}

func (debug *debugNotifier) Name() string { return "debug" }

func (debug *debugNotifier) Send(ctx context.Context, message string) error {
	debug.logger.Debug("Debug Notification", "message", message)
	return nil
}

func (debug *debugNotifier) SendSummary(ctx context.Context, message string) error {
	if debug.skipSummary {
		return nil
	}
	return debug.Send(ctx, message)
}
