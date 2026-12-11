package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/notify"
)

type MockEngine struct {
	name       string
	shouldFail bool
	executed   bool
}

func (mock *MockEngine) Name() string { return mock.name }

func (mock *MockEngine) Execute(ctx context.Context) error {
	mock.executed = true
	if mock.shouldFail {
		return fmt.Errorf("mock engine %s failure", mock.name)
	}
	return nil
}

func TestOrchestrator_Run(t *testing.T) {
	testConfig := &config.Config{
		App: config.AppConfig{
			MachineName: "TestHost",
		},
		Notifications: config.NotificationsConfig{
			SendVerbose: true,
		},
	}
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dummyHTTP := &http.Client{}
	compositeNotifier := notify.NewCompositeNotifier(testConfig, discardLogger, dummyHTTP)
	mockClock := clock.NewMockClock(time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC))

	t.Run("All Engines Succeed", func(subtest *testing.T) {
		engineA := &MockEngine{name: "EngineA"}
		engineB := &MockEngine{name: "EngineB"}

		orchestrator := NewOrchestrator(testConfig, discardLogger, compositeNotifier, []Engine{engineA, engineB}, mockClock)

		if err := orchestrator.Run(context.Background()); err != nil {
			subtest.Fatalf("expected success, got %v", err)
		}
		if !engineA.executed || !engineB.executed {
			subtest.Fatalf("not all engines executed")
		}
	})

	t.Run("Engine Fails", func(subtest *testing.T) {
		engineA := &MockEngine{name: "EngineA", shouldFail: true}
		engineB := &MockEngine{name: "EngineB"}

		orchestrator := NewOrchestrator(testConfig, discardLogger, compositeNotifier, []Engine{engineA, engineB}, mockClock)

		err := orchestrator.Run(context.Background())
		if err == nil {
			subtest.Fatalf("expected error due to engine failure, got nil")
		}

		if !engineA.executed || !engineB.executed {
			subtest.Fatalf("expected all engines to execute even if one fails")
		}
	})
}

type fakeExitError struct{ code int }

func (e fakeExitError) Error() string { return fmt.Sprintf("exit %d", e.code) }
func (e fakeExitError) ExitCode() int { return e.code }

type fakePartialError struct{ code int }

func (e fakePartialError) Error() string          { return fmt.Sprintf("partial %d", e.code) }
func (e fakePartialError) ExitCode() int          { return e.code }
func (e fakePartialError) IsPartialSuccess() bool { return true }

func TestClassifyError(t *testing.T) {
	if code, partial := ClassifyError(nil); code != 0 || partial {
		t.Fatalf("nil error: got (%d, %v), want (0, false)", code, partial)
	}

	if code, partial := ClassifyError(fmt.Errorf("wrapped: %w", fakeExitError{code: 10})); code != 10 || partial {
		t.Fatalf("restic exit 10: got (%d, %v), want (10, false)", code, partial)
	}

	if code, partial := ClassifyError(fmt.Errorf("wrapped: %w", fakePartialError{code: 3})); code != 3 || !partial {
		t.Fatalf("partial exit 3: got (%d, %v), want (3, true)", code, partial)
	}

	// Fatal error must take precedence over partial success.
	combined := errors.Join(fakePartialError{code: 3}, fmt.Errorf("ssh: %w", fakeExitError{code: 255}))
	if code, partial := ClassifyError(combined); code != 255 || partial {
		t.Fatalf("partial + fatal 255: got (%d, %v), want (255, false)", code, partial)
	}
}
