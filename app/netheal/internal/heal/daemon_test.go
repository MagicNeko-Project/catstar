package heal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
	"github.com/MagicNeko-Project/netheal/internal/notify"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

func TestStateAtomicSaveLoadAndFlockExclusion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "state.json")

	// Missing file returns clean state with existed=false.
	st, existed, err := LoadState(path)
	if err != nil || existed || st.Phase != PhaseHealthy {
		t.Fatalf("LoadState missing = (%+v, %v, %v)", st, existed, err)
	}

	st.BootID = "boot-abc"
	st.Phase = PhaseDegraded
	st.ConsecutiveFailures = 2
	st.RebootHistory = []RebootEntry{{At: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), BootID: "boot-abc", UptimeSec: 42}}

	if err := SaveStateAtomic(path, st); err != nil {
		t.Fatalf("SaveStateAtomic failed: %v", err)
	}
	loaded, existed, err := LoadState(path)
	if err != nil || !existed {
		t.Fatalf("LoadState existing = (%+v, %v, %v)", loaded, existed, err)
	}
	if loaded.BootID != "boot-abc" || loaded.Phase != PhaseDegraded || loaded.ConsecutiveFailures != 2 || len(loaded.RebootHistory) != 1 {
		t.Errorf("round-trip mismatch: %+v", loaded)
	}

	// Corrupt JSON returns an error so callers can recover cleanly.
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, existed, err := LoadState(path); err == nil || !existed {
		t.Fatalf("expected parse error for corrupt state file, got existed=%v err=%v", existed, err)
	}

	// Exclusive flock rejects second holder and succeeds again after release.
	lock1, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first AcquireLock failed: %v", err)
	}
	if _, err := AcquireLock(path); err == nil {
		t.Fatal("second AcquireLock succeeded while first was held")
	}
	if err := lock1.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	lock2, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("AcquireLock after Release failed: %v", err)
	}
	_ = lock2.Release()
}

func TestSDNotifyAndWatchdogOverUnixgramSocket(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "notify.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listen unixgram: %v", err)
	}
	defer conn.Close()

	var (
		mu       sync.Mutex
		messages []string
	)
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		buf := make([]byte, 1024)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			mu.Lock()
			messages = append(messages, string(buf[:n]))
			mu.Unlock()
		}
	}()

	notifier := NewSystemdNotifier(sockPath)
	if err := notifier.Notify("READY=1\nSTATUS=Healthy"); err != nil {
		t.Fatalf("Notify READY failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	wd := StartWatchdog(ctx, notifier, 100*time.Millisecond)
	time.Sleep(180 * time.Millisecond)
	wd.Stop()
	cancel()

	if err := notifier.Notify("STOPPING=1"); err != nil {
		t.Fatalf("Notify STOPPING failed: %v", err)
	}

	time.Sleep(20 * time.Millisecond)
	_ = conn.Close()
	<-doneRead

	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(messages, "READY=1\nSTATUS=Healthy") {
		t.Errorf("missing READY message in %v", messages)
	}
	if !slices.Contains(messages, "WATCHDOG=1") {
		t.Errorf("missing WATCHDOG=1 ping in %v", messages)
	}
	if !slices.Contains(messages, "STOPPING=1") {
		t.Errorf("missing STOPPING=1 message in %v", messages)
	}
}

func TestWatchdogStopsPingingAfterMonotonicDeadlineExpires(t *testing.T) {
	sd := &recordingSDNotifier{}
	ctx := t.Context()

	wd := StartWatchdog(ctx, sd, 100*time.Millisecond)
	defer wd.Stop()

	// Wait past initial deadline (interval 100ms + safetyMargin 50ms = 150ms) without calling Extend.
	time.Sleep(240 * time.Millisecond)

	sd.mu.Lock()
	countAfterExpiry := len(sd.payloads)
	sd.mu.Unlock()
	if countAfterExpiry == 0 {
		t.Fatal("expected at least one WATCHDOG=1 ping before deadline expiry")
	}

	// Over another 180ms with no Extend, no further WATCHDOG=1 pings may be emitted.
	time.Sleep(180 * time.Millisecond)
	sd.mu.Lock()
	countLater := len(sd.payloads)
	sd.mu.Unlock()
	if countLater != countAfterExpiry {
		t.Errorf("watchdog kept pinging after deadline expiry: before=%d after=%d", countAfterExpiry, countLater)
	}
}

func TestParseProcUptime(t *testing.T) {
	d, err := parseProcUptime("1234.50 5678.90\n")
	if err != nil {
		t.Fatalf("parseProcUptime failed: %v", err)
	}
	if d != 1234500*time.Millisecond {
		t.Errorf("uptime = %v, want 1234.5s", d)
	}
	if _, err := parseProcUptime(""); err == nil {
		t.Error("expected error for empty uptime")
	}
	if _, err := parseProcUptime("-5.0 0.0"); err == nil {
		t.Error("expected error for negative uptime")
	}
}

type fakeHost struct {
	mu       sync.Mutex
	now      time.Time
	uptime   time.Duration
	bootID   string
	hostname string
}

func (f *fakeHost) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeHost) Uptime() (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uptime, nil
}

func (f *fakeHost) BootID() (string, error) {
	return f.bootID, nil
}

func (f *fakeHost) Hostname() string {
	return f.hostname
}

func (f *fakeHost) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	f.uptime += d
}

type scriptChecker struct {
	mu      sync.Mutex
	results []probe.CycleResult
	idx     int
	onEnd   func()
}

func (s *scriptChecker) Check(ctx context.Context) probe.CycleResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idx >= len(s.results) {
		if s.onEnd != nil {
			s.onEnd()
		}
		return onlineCycle()
	}
	res := s.results[s.idx]
	s.idx++
	return res
}

type recordingActionRunner struct {
	mu      sync.Mutex
	actions []string
}

func (r *recordingActionRunner) Execute(ctx context.Context, step config.ActionConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions = append(r.actions, step.Name)
	return nil
}

type recordingNotifier struct {
	mu      sync.Mutex
	targets []string
	events  []notify.Event
}

func (r *recordingNotifier) HasTargets() bool      { return len(r.targets) > 0 }
func (r *recordingNotifier) TargetNames() []string { return r.targets }
func (r *recordingNotifier) Send(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return r.targets, nil
}

type recordingSDNotifier struct {
	mu       sync.Mutex
	payloads []string
}

func (r *recordingSDNotifier) Notify(state string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payloads = append(r.payloads, state)
	return nil
}

func TestDaemonEndToEndEscalationRecoveryAndPersistence(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 2

	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-live-1",
		hostname: "gateway-01",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	checker := &scriptChecker{
		results: []probe.CycleResult{
			offlineCycle(), // failure 1 -> Degraded
			offlineCycle(), // failure 2 -> Escalating, runs restart-wg
			onlineCycle(),  // recovered -> flushes post-mortem notification
		},
		onEnd: cancel,
	}
	actRunner := &recordingActionRunner{}
	notif := &recordingNotifier{targets: []string{"ops-ntfy"}}
	sd := &recordingSDNotifier{}

	daemon := NewDaemon(DaemonOptions{
		Config:       cfg,
		StatePath:    statePath,
		Checker:      checker,
		ActionRunner: actRunner,
		Notifier:     notif,
		Host:         host,
		SDNotifier:   sd,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sleep: func(ctx context.Context, d time.Duration) error {
			host.Advance(d)
			if checker.idx >= len(checker.results) {
				cancel()
				return context.Canceled
			}
			return nil
		},
	})

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run failed: %v", err)
	}

	if !slices.Equal(actRunner.actions, []string{"restart-wg"}) {
		t.Errorf("executed actions = %v, want [restart-wg]", actRunner.actions)
	}
	if len(notif.events) != 1 || notif.events[0].Kind != notify.EventRecovered || len(notif.events[0].Actions) != 1 {
		t.Errorf("unexpected notifications = %+v", notif.events)
	}

	persisted, existed, err := LoadState(statePath)
	if err != nil || !existed {
		t.Fatalf("expected persisted state.json, got existed=%v err=%v", existed, err)
	}
	if persisted.Phase != PhaseHealthy || persisted.ActiveIncident != nil || len(persisted.PendingNotifications) != 0 {
		t.Errorf("unexpected final persisted state: %+v", persisted)
	}

	if len(sd.payloads) == 0 || !strings.HasPrefix(sd.payloads[0], "READY=1") || !strings.HasPrefix(sd.payloads[len(sd.payloads)-1], "STOPPING=1") {
		t.Errorf("unexpected sd_notify sequence: %v", sd.payloads)
	}
}

func TestDaemonDryRunDoesNotMutateStateOrSendNotifications(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1

	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-dry",
		hostname: "gateway-01",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	checker := &scriptChecker{
		results: []probe.CycleResult{offlineCycle(), onlineCycle()},
		onEnd:   cancel,
	}
	actRunner := &recordingActionRunner{}
	notif := &recordingNotifier{targets: []string{"ops-ntfy"}}

	daemon := NewDaemon(DaemonOptions{
		Config:       cfg,
		StatePath:    statePath,
		DryRun:       true,
		Checker:      checker,
		ActionRunner: actRunner,
		Notifier:     notif,
		Host:         host,
		SDNotifier:   &recordingSDNotifier{},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sleep: func(ctx context.Context, d time.Duration) error {
			host.Advance(d)
			if checker.idx >= len(checker.results) {
				cancel()
				return context.Canceled
			}
			return nil
		},
	})

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run dry-run failed: %v", err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("dry-run should not create state file, stat err=%v", err)
	}
	if len(notif.events) != 0 {
		t.Errorf("dry-run should not send real notifications, got %d", len(notif.events))
	}
}

type callbackActionRunner struct {
	fn func(ctx context.Context, step config.ActionConfig) error
}

func (c callbackActionRunner) Execute(ctx context.Context, step config.ActionConfig) error {
	return c.fn(ctx, step)
}

func TestDaemonPersistsStateBeforeExecutingReboot(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Actions = []config.ActionConfig{
		{Name: "reboot", Type: config.ActionReboot, Soak: durPtr(time.Second)},
	}

	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-pre-reboot",
		hostname: "gateway-01",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var observedRebootRecorded bool
	daemon := NewDaemon(DaemonOptions{
		Config:    cfg,
		StatePath: statePath,
		Checker:   &scriptChecker{results: []probe.CycleResult{offlineCycle()}},
		ActionRunner: callbackActionRunner{
			fn: func(ctx context.Context, step config.ActionConfig) error {
				// Simulate sudden kernel poweroff right when systemctl reboot is invoked:
				// state.json must already contain this reboot entry on disk!
				onDisk, existed, err := LoadState(statePath)
				if err != nil || !existed {
					t.Errorf("state.json missing before reboot execution: existed=%v err=%v", existed, err)
				} else if len(onDisk.RebootHistory) == 1 && onDisk.ActiveIncident != nil && onDisk.ActiveIncident.Reboots == 1 {
					observedRebootRecorded = true
				} else {
					t.Errorf("state.json did not record reboot before execution: %+v", onDisk)
				}
				cancel()
				return nil
			},
		},
		Notifier:   &recordingNotifier{targets: []string{"ops-ntfy"}},
		Host:       host,
		SDNotifier: &recordingSDNotifier{},
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run failed: %v", err)
	}
	if !observedRebootRecorded {
		t.Fatal("reboot action was not executed with pre-persisted reboot state")
	}
}

func TestDaemonAbortsRebootWhenStatePersistenceFails(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Actions = []config.ActionConfig{
		{Name: "reboot", Type: config.ActionReboot, Soak: durPtr(time.Second)},
	}

	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-ro",
		hostname: "gateway-01",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pre-create state.json so daemon startup succeeds cleanly, then replace statePath with a
	// directory inside Checker.Check to simulate a read-only/broken state path right before reboot.
	if err := SaveStateAtomic(statePath, NewState()); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	actRunner := &recordingActionRunner{}
	sd := &recordingSDNotifier{}
	var brokeOnce sync.Once
	checker := &callbackChecker{
		fn: func(ctx context.Context) probe.CycleResult {
			brokeOnce.Do(func() {
				_ = os.Remove(statePath)
				_ = os.Mkdir(statePath, 0o700)
			})
			return offlineCycle()
		},
	}

	daemon := NewDaemon(DaemonOptions{
		Config:       cfg,
		StatePath:    statePath,
		Checker:      checker,
		ActionRunner: actRunner,
		Notifier:     &recordingNotifier{targets: []string{"ops-ntfy"}},
		Host:         host,
		SDNotifier:   sd,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sleep: func(ctx context.Context, d time.Duration) error {
			cancel()
			return context.Canceled
		},
	})

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run failed: %v", err)
	}
	if len(actRunner.actions) != 0 {
		t.Fatalf("reboot must NOT execute when pre-reboot state persistence fails, got actions=%v", actRunner.actions)
	}
	hasCircuitOpenStatus := false
	for _, p := range sd.payloads {
		if strings.Contains(p, "Circuit open") && strings.Contains(p, "failed to persist state before reboot") {
			hasCircuitOpenStatus = true
			break
		}
	}
	if !hasCircuitOpenStatus {
		t.Errorf("expected Circuit open sd_notify status on aborted reboot, got %v", sd.payloads)
	}
}

type callbackChecker struct {
	fn func(ctx context.Context) probe.CycleResult
}

func (c *callbackChecker) Check(ctx context.Context) probe.CycleResult {
	return c.fn(ctx)
}

type callbackNotifier struct {
	targets []string
	fn      func(ctx context.Context, ev notify.Event) ([]string, map[string]error)
}

func (c *callbackNotifier) HasTargets() bool      { return len(c.targets) > 0 }
func (c *callbackNotifier) TargetNames() []string { return c.targets }
func (c *callbackNotifier) Send(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
	return c.fn(ctx, ev)
}

func TestDaemonRebootContextCancellationPreservesCleanRebootRecord(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Actions = []config.ActionConfig{
		{Name: "reboot", Type: config.ActionReboot, Soak: durPtr(time.Second)},
	}

	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-sigterm",
		hostname: "gateway-01",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	daemon := NewDaemon(DaemonOptions{
		Config:    cfg,
		StatePath: statePath,
		Checker:   &scriptChecker{results: []probe.CycleResult{offlineCycle()}},
		ActionRunner: callbackActionRunner{
			fn: func(ctx context.Context, step config.ActionConfig) error {
				// Simulate systemd sending SIGTERM to netheal while systemctl reboot is still exiting.
				cancel()
				return errors.New("action \"reboot\" failed: signal: killed")
			},
		},
		Notifier:   &recordingNotifier{targets: []string{"ops-ntfy"}},
		Host:       host,
		SDNotifier: &recordingSDNotifier{},
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run failed: %v", err)
	}

	persisted, existed, err := LoadState(statePath)
	if err != nil || !existed {
		t.Fatalf("LoadState failed: existed=%v err=%v", existed, err)
	}
	if persisted.ActiveIncident == nil || len(persisted.ActiveIncident.Actions) != 1 {
		t.Fatalf("expected 1 persisted reboot action, got %+v", persisted.ActiveIncident)
	}
	if persisted.ActiveIncident.Actions[0].Error != "" {
		t.Errorf("shutdown-induced SIGTERM corrupted reboot action error: %q", persisted.ActiveIncident.Actions[0].Error)
	}
}

func TestDaemonNotificationSurvivesForwardNTPJumpAcrossRestartsAndLogsExpiry(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Notifications = []config.NotificationConfig{
		{Name: "t1", Type: config.NotifyWebhook, URL: "https://example.com/1"},
		{Name: "t2", Type: config.NotifyWebhook, URL: "https://example.com/2"},
	}

	preNTP := time.Date(1970, 1, 1, 0, 5, 0, 0, time.UTC)
	postNTP := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	runOnce := func(host *fakeHost, results []probe.CycleResult, notifier NotificationSender, logBuf *bytes.Buffer) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		checker := &scriptChecker{results: results, onEnd: cancel}
		daemon := NewDaemon(DaemonOptions{
			Config:       cfg,
			StatePath:    statePath,
			Checker:      checker,
			ActionRunner: &recordingActionRunner{},
			Notifier:     notifier,
			Host:         host,
			SDNotifier:   &recordingSDNotifier{},
			Logger:       slog.New(slog.NewTextHandler(logBuf, nil)),
			Sleep: func(ctx context.Context, d time.Duration) error {
				host.Advance(d)
				if checker.idx >= len(checker.results) {
					cancel()
					return context.Canceled
				}
				return nil
			},
		})
		if err := daemon.Run(ctx); err != nil {
			t.Fatalf("Daemon.Run failed: %v", err)
		}
	}

	// Run 1: Queue recovered event at epoch 1970, then NTP jumps to 2026 during attempt 1 failure.
	host1 := &fakeHost{now: preNTP, uptime: 5 * time.Minute, bootID: "boot-1", hostname: "edge-1"}
	var log1 bytes.Buffer
	runOnce(host1, []probe.CycleResult{offlineCycle(), onlineCycle()}, &callbackNotifier{
		targets: []string{"t1", "t2"},
		fn: func(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
			host1.mu.Lock()
			host1.now = postNTP
			host1.mu.Unlock()
			return nil, map[string]error{"t1": errors.New("dns tempfail"), "t2": errors.New("dns tempfail")}
		},
	}, &log1)

	st1, existed, err := LoadState(statePath)
	if err != nil || !existed || len(st1.PendingNotifications) != 1 || st1.PendingNotifications[0].Attempts != 1 {
		t.Fatalf("expected persisted notification with attempts=1 after run 1, got existed=%v err=%v pending=%+v", existed, err, st1.PendingNotifications)
	}

	// Run 2 (after restart): Attempt 2 delivers t1 only, t2 fails; event remains persisted with attempts=2.
	host2 := &fakeHost{now: postNTP.Add(time.Minute), uptime: 6 * time.Minute, bootID: "boot-1", hostname: "edge-1"}
	var log2 bytes.Buffer
	runOnce(host2, []probe.CycleResult{onlineCycle()}, &callbackNotifier{
		targets: []string{"t1", "t2"},
		fn: func(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
			return []string{"t1"}, map[string]error{"t2": errors.New("502 bad gateway")}
		},
	}, &log2)

	st2, _, err := LoadState(statePath)
	if err != nil || len(st2.PendingNotifications) != 1 || st2.PendingNotifications[0].Attempts != 2 || !slices.Equal(st2.PendingNotifications[0].DeliveredTargets, []string{"t1"}) {
		t.Fatalf("expected persisted partial delivery with attempts=2 after run 2, got err=%v pending=%+v", err, st2.PendingNotifications)
	}

	// Run 3a (after restart): verify attempt 3 completing delivery clears the queue without expiry logs.
	stateSuccessPath := filepath.Join(dir, "state-success.json")
	if err := SaveStateAtomic(stateSuccessPath, st2); err != nil {
		t.Fatalf("SaveStateAtomic copy failed: %v", err)
	}
	hostSuccess := &fakeHost{now: postNTP.Add(2 * time.Minute), uptime: 7 * time.Minute, bootID: "boot-1", hostname: "edge-1"}
	var logSuccess bytes.Buffer
	ctxSuccess, cancelSuccess := context.WithCancel(context.Background())
	defer cancelSuccess()
	checkerSuccess := &scriptChecker{results: []probe.CycleResult{onlineCycle()}, onEnd: cancelSuccess}
	daemonSuccess := NewDaemon(DaemonOptions{
		Config:       cfg,
		StatePath:    stateSuccessPath,
		Checker:      checkerSuccess,
		ActionRunner: &recordingActionRunner{},
		Notifier: &callbackNotifier{
			targets: []string{"t1", "t2"},
			fn: func(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
				return []string{"t2"}, nil
			},
		},
		Host:       hostSuccess,
		SDNotifier: &recordingSDNotifier{},
		Logger:     slog.New(slog.NewTextHandler(&logSuccess, nil)),
		Sleep: func(ctx context.Context, d time.Duration) error {
			hostSuccess.Advance(d)
			cancelSuccess()
			return context.Canceled
		},
	})
	if err := daemonSuccess.Run(ctxSuccess); err != nil {
		t.Fatalf("Daemon.Run (success path) failed: %v", err)
	}
	stSuccess, _, err := LoadState(stateSuccessPath)
	if err != nil || len(stSuccess.PendingNotifications) != 0 {
		t.Fatalf("expected queue cleared after attempt 3 delivery, got err=%v pending=%+v", err, stSuccess.PendingNotifications)
	}
	if strings.Contains(logSuccess.String(), "dropping expired deferred notification") {
		t.Errorf("successful attempt 3 must not log expiry: %s", logSuccess.String())
	}

	// Run 3b (after restart): attempt 3 fails on t2 and reaches attempt floor -> dropped and logged as expired, NOT "will retry".
	host3 := &fakeHost{now: postNTP.Add(2 * time.Minute), uptime: 7 * time.Minute, bootID: "boot-1", hostname: "edge-1"}
	var log3 bytes.Buffer
	runOnce(host3, []probe.CycleResult{onlineCycle()}, &callbackNotifier{
		targets: []string{"t1", "t2"},
		fn: func(ctx context.Context, ev notify.Event) ([]string, map[string]error) {
			return nil, map[string]error{"t2": errors.New("503 unavailable")}
		},
	}, &log3)

	st3, _, err := LoadState(statePath)
	if err != nil || len(st3.PendingNotifications) != 0 {
		t.Fatalf("expected notification dropped at attempt floor in run 3, got err=%v pending=%+v", err, st3.PendingNotifications)
	}
	if strings.Contains(log3.String(), "will retry") {
		t.Errorf("final expired delivery attempt should not log 'will retry': %s", log3.String())
	}
	if !strings.Contains(log3.String(), "dropping expired deferred notification") {
		t.Errorf("expected expiry drop log message on final attempt, got: %s", log3.String())
	}
}

func TestLoadStateRejectsMalformedValues(t *testing.T) {
	dir := t.TempDir()

	t.Run("EmptyObjectDefaultsCleanly", func(t *testing.T) {
		p := filepath.Join(dir, "empty.json")
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		st, existed, err := LoadState(p)
		if err != nil || !existed {
			t.Fatalf("LoadState({}) = (%+v, %v, %v), want nil error", st, existed, err)
		}
		if st.Version != stateSchemaVersion || st.Phase != PhaseHealthy {
			t.Fatalf("unexpected defaulted state: %+v", st)
		}
	})

	invalidCases := []struct {
		name string
		raw  string
	}{
		{name: "FutureVersion", raw: `{"version": 2, "phase": "healthy"}`},
		{name: "NegativeVersion", raw: `{"version": -1, "phase": "healthy"}`},
		{name: "UnknownPhase", raw: `{"version": 1, "phase": "bogus"}`},
		{name: "NegativeNextActionIndex", raw: `{"version": 1, "phase": "escalating", "next_action_index": -1}`},
		{name: "NegativeConsecutiveFailures", raw: `{"version": 1, "phase": "degraded", "consecutive_failures": -2}`},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write file: %v", err)
			}
			_, existed, err := LoadState(p)
			if err == nil || !existed {
				t.Fatalf("LoadState(%s) expected error and existed=true, got existed=%v err=%v", tc.name, existed, err)
			}
		})
	}
}

func TestDaemonRecoversFromMalformedPersistedStateAndExecutesFirstAction(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	malformed := `{"version":1,"boot_id":"boot-1","phase":"escalating","next_action_index":-1}`
	if err := os.WriteFile(statePath, []byte(malformed), 0o600); err != nil {
		t.Fatalf("write malformed state: %v", err)
	}

	cfg := testConfig()
	cfg.Monitor.FailureThreshold = 1
	host := &fakeHost{
		now:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		uptime:   10 * time.Minute,
		bootID:   "boot-1",
		hostname: "edge-1",
	}
	actions := &recordingActionRunner{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDaemon(DaemonOptions{
		Config:       cfg,
		StatePath:    statePath,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Host:         host,
		Checker:      &scriptChecker{results: []probe.CycleResult{offlineCycle()}},
		ActionRunner: actions,
		Sleep: func(ctx context.Context, d time.Duration) error {
			cancel()
			return context.Canceled
		},
	})

	if err := d.Run(ctx); err != nil {
		t.Fatalf("Daemon.Run failed: %v", err)
	}
	if len(actions.actions) != 1 || actions.actions[0] != cfg.Actions[0].Name {
		t.Fatalf("expected first action %q executed, got %v", cfg.Actions[0].Name, actions.actions)
	}

	reloaded, existed, err := LoadState(statePath)
	if err != nil || !existed {
		t.Fatalf("expected valid overwritten state after recovery, got existed=%v err=%v", existed, err)
	}
	if reloaded.NextActionIndex != 1 {
		t.Fatalf("expected NextActionIndex=1 after first action, got %+v", reloaded)
	}
}
