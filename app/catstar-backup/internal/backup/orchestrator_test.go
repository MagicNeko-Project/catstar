package backup

import (
	"context"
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
	err        error
	executed   bool
}

func (mock *MockEngine) Name() string { return mock.name }

func (mock *MockEngine) Execute(ctx context.Context) error {
	mock.executed = true
	if mock.err != nil {
		return mock.err
	}
	if mock.shouldFail {
		return fmt.Errorf("mock engine %s failure", mock.name)
	}
	return nil
}

type fakeExitError struct{ code int }

func (e fakeExitError) Error() string { return fmt.Sprintf("exit %d", e.code) }
func (e fakeExitError) ExitCode() int { return e.code }

type fakePartialError struct{ code int }

func (e fakePartialError) Error() string          { return fmt.Sprintf("partial %d", e.code) }
func (e fakePartialError) ExitCode() int          { return e.code }
func (e fakePartialError) IsPartialSuccess() bool { return true }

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

		res := orchestrator.Run(context.Background())
		if res.Err != nil || res.ExitCode != 0 || res.PartialOnly {
			subtest.Fatalf("expected clean success, got %+v", res)
		}
		if !engineA.executed || !engineB.executed {
			subtest.Fatalf("not all engines executed")
		}
	})

	t.Run("Engine Fails", func(subtest *testing.T) {
		engineA := &MockEngine{name: "EngineA", shouldFail: true}
		engineB := &MockEngine{name: "EngineB"}

		orchestrator := NewOrchestrator(testConfig, discardLogger, compositeNotifier, []Engine{engineA, engineB}, mockClock)

		res := orchestrator.Run(context.Background())
		if res.Err == nil || res.ExitCode != 1 || res.PartialOnly {
			subtest.Fatalf("expected fatal failure with exit 1, got %+v", res)
		}

		if !engineA.executed || !engineB.executed {
			subtest.Fatalf("expected all engines to execute even if one fails")
		}
	})

	t.Run("Partial Success Only", func(subtest *testing.T) {
		engineA := &MockEngine{name: "Restic", err: fakePartialError{code: 3}}
		orchestrator := NewOrchestrator(testConfig, discardLogger, compositeNotifier, []Engine{engineA}, mockClock)

		res := orchestrator.Run(context.Background())
		if res.Err == nil || res.ExitCode != 3 || !res.PartialOnly {
			subtest.Fatalf("expected partial success with exit 3, got %+v", res)
		}
	})

	t.Run("Fatal Overrides Partial And Preserves Real Exit Code", func(subtest *testing.T) {
		engineA := &MockEngine{name: "Restic", err: fakePartialError{code: 3}}
		engineB := &MockEngine{name: "SSH", err: fmt.Errorf("ssh failed: %w", fakeExitError{code: 255})}
		orchestrator := NewOrchestrator(testConfig, discardLogger, compositeNotifier, []Engine{engineA, engineB}, mockClock)

		res := orchestrator.Run(context.Background())
		if res.Err == nil || res.ExitCode != 255 || res.PartialOnly {
			subtest.Fatalf("expected fatal exit 255 overriding partial, got %+v", res)
		}
	})
}
