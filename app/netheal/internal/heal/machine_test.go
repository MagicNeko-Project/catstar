package heal

import (
	"errors"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
	"github.com/MagicNeko-Project/netheal/internal/notify"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

func durPtr(d time.Duration) *config.Duration {
	v := config.Duration(d)
	return &v
}

func testConfig() config.Config {
	cfg := config.DefaultConfig()
	cfg.Monitor.Interval = config.Duration(30 * time.Second)
	cfg.Monitor.RetryInterval = config.Duration(5 * time.Second)
	cfg.Monitor.CooldownInterval = config.Duration(5 * time.Minute)
	cfg.Monitor.FailureThreshold = 2
	cfg.Monitor.BootGrace = config.Duration(2 * time.Minute)
	cfg.Probes = []config.ProbeConfig{
		{Name: "p1", Type: config.ProbeTCP, Target: "1.1.1.1:443"},
	}
	cfg.Actions = []config.ActionConfig{
		{Name: "restart-wg", Type: config.ActionRestartUnit, Unit: "wg-quick@wg0.service", Soak: durPtr(20 * time.Second)},
		{Name: "reboot", Type: config.ActionReboot, Soak: durPtr(60 * time.Second)},
	}
	cfg.RebootBudget = config.RebootBudgetConfig{
		MaxReboots: 2,
		Window:     config.Duration(time.Hour),
		MinGap:     config.Duration(15 * time.Minute),
	}
	cfg.Notifications = []config.NotificationConfig{
		{Name: "ops-ntfy", Type: config.NotifyNtfy, URL: "https://ntfy.sh", Topic: "ops"},
	}
	return cfg
}

func onlineCycle() probe.CycleResult {
	return probe.CycleResult{Online: true, Passed: 1, Required: 1, Total: 1}
}

func offlineCycle() probe.CycleResult {
	return probe.CycleResult{Online: false, Passed: 0, Required: 1, Total: 1}
}

func TestMachineDegradedToHealthyAndSteadyStateNoDirtyWrites(t *testing.T) {
	cfg := testConfig()
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	m := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	if !m.ConsumeDirty() {
		t.Fatal("initial state should be marked dirty")
	}

	// First healthy check records LastHealthyAt once; subsequent steady-state healthy ticks do not dirty disk state.
	dec := m.Evaluate(onlineCycle(), base, 10*time.Minute)
	if dec.Wait != 30*time.Second || dec.Action != nil || dec.FlushNotifications {
		t.Fatalf("unexpected healthy decision: %+v", dec)
	}
	if !m.ConsumeDirty() {
		t.Fatal("first healthy verification should dirty state once to record LastHealthyAt")
	}
	if m.State().LastHealthyAt.IsZero() {
		t.Fatal("LastHealthyAt should be recorded after first healthy check")
	}

	// Steady-state healthy ticks should not mark state dirty (protects flash storage).
	dec = m.Evaluate(onlineCycle(), base.Add(15*time.Second), 10*time.Minute+15*time.Second)
	if dec.Wait != 30*time.Second || dec.Action != nil || dec.FlushNotifications {
		t.Fatalf("unexpected steady-state healthy decision: %+v", dec)
	}
	if m.ConsumeDirty() {
		t.Fatal("steady-state healthy evaluation should not dirty disk state")
	}

	// Single failure -> Degraded, retry_interval.
	dec = m.Evaluate(offlineCycle(), base.Add(30*time.Second), 10*time.Minute+30*time.Second)
	if m.State().Phase != PhaseDegraded || m.State().ConsecutiveFailures != 1 {
		t.Fatalf("expected Degraded(1), got %+v", m.State())
	}
	if dec.Wait != 5*time.Second || dec.Action != nil {
		t.Fatalf("unexpected degraded decision: %+v", dec)
	}
	if !m.ConsumeDirty() {
		t.Fatal("transition to Degraded should dirty state")
	}

	// Recovery before threshold -> Healthy + deferred recovery event queued.
	dec = m.Evaluate(onlineCycle(), base.Add(35*time.Second), 10*time.Minute+35*time.Second)
	if m.State().Phase != PhaseHealthy || m.State().ActiveIncident != nil {
		t.Fatalf("expected Healthy with cleared incident, got %+v", m.State())
	}
	if !dec.FlushNotifications || len(m.State().PendingNotifications) != 1 {
		t.Fatalf("expected 1 queued recovered event, got %+v", m.State().PendingNotifications)
	}
	if m.State().PendingNotifications[0].Kind != notify.EventRecovered {
		t.Errorf("unexpected event kind: %+v", m.State().PendingNotifications[0])
	}
}

func TestMachineBootGraceSuppressesFailuresButDeliversCrossRebootRecovery(t *testing.T) {
	cfg := testConfig()
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Simulate state saved right before reboot in boot-1.
	prev := NewState()
	prev.BootID = "boot-1"
	prev.Phase = PhaseEscalating
	prev.ConsecutiveFailures = 3
	prev.NextActionIndex = 2
	prev.ActiveIncident = &Incident{
		StartedAt:     base.Add(-3 * time.Minute),
		TotalFailures: 3,
		Reboots:       1,
		Actions: []notify.ActionRecord{
			{Name: "restart-wg", Type: config.ActionRestartUnit, At: base.Add(-2 * time.Minute), BootID: "boot-1"},
			{Name: "reboot", Type: config.ActionReboot, At: base.Add(-1 * time.Minute), BootID: "boot-1"},
		},
	}
	prev.RebootHistory = []RebootEntry{{At: base.Add(-1 * time.Minute), BootID: "boot-1", UptimeSec: 600}}

	m := NewMachine(cfg, prev, "boot-2", "edge-1")
	if m.State().Phase != PhaseHealthy || m.State().ConsecutiveFailures != 0 || m.State().NextActionIndex != 0 {
		t.Fatalf("new boot did not reset per-boot fields: %+v", m.State())
	}
	if m.State().ActiveIncident == nil || m.State().ActiveIncident.Reboots != 1 {
		t.Fatalf("new boot lost active incident: %+v", m.State())
	}

	// Offline during boot grace (uptime 30s < 2m) must not increment failures or trigger actions.
	dec := m.Evaluate(offlineCycle(), base, 30*time.Second)
	if !dec.BootGraceActive || dec.Action != nil || m.State().ConsecutiveFailures != 0 {
		t.Fatalf("boot grace failed to suppress failure: dec=%+v state=%+v", dec, m.State())
	}

	// Online during boot grace immediately closes the cross-reboot incident and emits post-mortem!
	dec = m.Evaluate(onlineCycle(), base.Add(15*time.Second), 45*time.Second)
	if !dec.FlushNotifications || len(m.State().PendingNotifications) != 1 {
		t.Fatalf("expected cross-reboot recovery event during boot grace, got %+v", m.State())
	}
	ev := m.State().PendingNotifications[0]
	if ev.Reboots != 1 || len(ev.Actions) != 2 || ev.TotalFailures != 3 {
		t.Errorf("post-mortem lost pre-reboot history: %+v", ev)
	}
}

func TestMachineEscalationLadderMinGapDeferralAndCircuitOpen(t *testing.T) {
	cfg := testConfig()
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Boot 1: 2 failures -> step 0 (restart-wg), soak, still offline -> step 1 (reboot #1).
	m := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	m.Evaluate(offlineCycle(), base, 10*time.Minute)
	dec := m.Evaluate(offlineCycle(), base.Add(5*time.Second), 10*time.Minute+5*time.Second)
	if dec.Action == nil || dec.Action.Name != "restart-wg" || dec.IsReboot || dec.Wait != 20*time.Second {
		t.Fatalf("expected restart-wg step, got %+v", dec)
	}
	m.RecordActionResult(*dec.Action, base.Add(6*time.Second), nil)

	dec = m.Evaluate(offlineCycle(), base.Add(26*time.Second), 10*time.Minute+26*time.Second)
	if dec.Action == nil || !dec.IsReboot || dec.Action.Type != config.ActionReboot {
		t.Fatalf("expected reboot #1, got %+v", dec)
	}
	stAfterBoot1 := m.State()
	if len(stAfterBoot1.RebootHistory) != 1 || stAfterBoot1.ActiveIncident.Reboots != 1 {
		t.Fatalf("reboot #1 not recorded: %+v", stAfterBoot1)
	}

	// Boot 2: 5 minutes later (within min_gap 15m), boot grace passed (uptime 3m).
	tBoot2 := base.Add(5 * time.Minute)
	m2 := NewMachine(cfg, stAfterBoot1, "boot-2", "edge-1")
	m2.Evaluate(offlineCycle(), tBoot2, 3*time.Minute)
	dec = m2.Evaluate(offlineCycle(), tBoot2.Add(5*time.Second), 3*time.Minute+5*time.Second)
	if dec.Action == nil || dec.Action.Name != "restart-wg" {
		t.Fatalf("expected restart-wg on boot-2, got %+v", dec)
	}
	m2.RecordActionResult(*dec.Action, tBoot2.Add(6*time.Second), errors.New("unit not found"))

	// Now reaches reboot step, but elapsed since reboot #1 (~5m) < min_gap (15m) -> deferred, NOT CircuitOpen!
	dec = m2.Evaluate(offlineCycle(), tBoot2.Add(26*time.Second), 3*time.Minute+26*time.Second)
	if dec.Action != nil || m2.State().Phase != PhaseEscalating {
		t.Fatalf("expected min_gap deferral in PhaseEscalating, got dec=%+v phase=%s", dec, m2.State().Phase)
	}
	if dec.Wait != 5*time.Minute {
		t.Errorf("expected Wait clamped to cooldown_interval (5m), got %v", dec.Wait)
	}

	// At +16m from reboot #1, min_gap has elapsed -> reboot #2 proceeds!
	tAllowReboot2 := base.Add(16 * time.Minute)
	dec = m2.Evaluate(offlineCycle(), tAllowReboot2, 14*time.Minute)
	if dec.Action == nil || !dec.IsReboot {
		t.Fatalf("expected reboot #2 once min_gap elapsed, got %+v", dec)
	}
	stAfterBoot2 := m2.State()
	if len(stAfterBoot2.RebootHistory) != 2 || stAfterBoot2.ActiveIncident.Reboots != 2 {
		t.Fatalf("reboot #2 not recorded: %+v", stAfterBoot2)
	}

	// Boot 3: 35m after base (still within 1h window), reboot budget 2/2 exhausted -> CircuitOpen!
	tBoot3 := base.Add(35 * time.Minute)
	m3 := NewMachine(cfg, stAfterBoot2, "boot-3", "edge-1")
	m3.Evaluate(offlineCycle(), tBoot3, 3*time.Minute)
	dec = m3.Evaluate(offlineCycle(), tBoot3.Add(5*time.Second), 3*time.Minute+5*time.Second)
	m3.RecordActionResult(*dec.Action, tBoot3.Add(6*time.Second), nil)

	dec = m3.Evaluate(offlineCycle(), tBoot3.Add(26*time.Second), 3*time.Minute+26*time.Second)
	if dec.Action != nil || m3.State().Phase != PhaseCircuitOpen {
		t.Fatalf("expected CircuitOpen on exhausted budget, got dec=%+v state=%+v", dec, m3.State())
	}
	if !dec.FlushNotifications || len(m3.State().PendingNotifications) != 1 || m3.State().PendingNotifications[0].Kind != notify.EventCircuitOpen {
		t.Fatalf("expected circuit_open notification queued, got %+v", m3.State().PendingNotifications)
	}

	// Subsequent offline probe in CircuitOpen polls at cooldown_interval with no action.
	dec = m3.Evaluate(offlineCycle(), tBoot3.Add(5*time.Minute), 8*time.Minute)
	if dec.Action != nil || dec.Wait != 5*time.Minute || m3.State().Phase != PhaseCircuitOpen {
		t.Fatalf("unexpected CircuitOpen polling decision: %+v", dec)
	}

	// Connectivity finally returns -> auto-recovers to Healthy and queues recovered post-mortem!
	dec = m3.Evaluate(onlineCycle(), tBoot3.Add(10*time.Minute), 13*time.Minute)
	if m3.State().Phase != PhaseHealthy || m3.State().ActiveIncident != nil {
		t.Fatalf("expected recovery from CircuitOpen, got %+v", m3.State())
	}
	if len(m3.State().PendingNotifications) != 2 {
		t.Fatalf("expected circuit_open + recovered notifications queued, got %d", len(m3.State().PendingNotifications))
	}
}

func TestRebootBudgetSurvivesNTPBackwardClockJump(t *testing.T) {
	budget := config.RebootBudgetConfig{
		MaxReboots: 2,
		Window:     config.Duration(time.Hour),
		MinGap:     config.Duration(15 * time.Minute),
	}

	// Host had synced NTP in 2026 during boot-1, rebooted, and woke up without RTC in 1970!
	boot1Time := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	boot2NoRTC := time.Date(1970, 1, 1, 0, 5, 0, 0, time.UTC)
	history := []RebootEntry{
		{At: boot1Time, BootID: "boot-1", UptimeSec: 3600},
	}

	// At uptime 5m in boot-2: backward jump must NOT erase boot-1 history, AND min_gap waits 10m (not 56 years!).
	st := EvaluateRebootBudget(history, budget, boot2NoRTC, 5*time.Minute, "boot-2")
	if st.Used != 1 || st.Allowed || st.Exhausted {
		t.Fatalf("expected Used=1 deferred by min_gap, got %+v", st)
	}
	if st.WaitForMinGap.Std() != 10*time.Minute {
		t.Errorf("WaitForMinGap = %v, want 10m (uptime-based)", st.WaitForMinGap.Std())
	}

	// At uptime 16m in boot-2: min_gap satisfied, boot-1 still counted in window.
	st = EvaluateRebootBudget(history, budget, boot2NoRTC.Add(11*time.Minute), 16*time.Minute, "boot-2")
	if !st.Allowed || st.Used != 1 {
		t.Fatalf("expected Allowed=true Used=1 after 16m uptime, got %+v", st)
	}

	// At uptime 65m in boot-2: boot-1 provably older than 1h window despite backward wall clock!
	st = EvaluateRebootBudget(history, budget, boot2NoRTC.Add(60*time.Minute), 65*time.Minute, "boot-2")
	if !st.Allowed || st.Used != 0 {
		t.Fatalf("expected boot-1 expired after 65m uptime, got %+v", st)
	}

	// Same-boot monotonic check: reboot recorded at uptime 100s, now uptime 110s with backward NTP jump.
	sameBootHist := []RebootEntry{
		{At: boot1Time, BootID: "boot-2", UptimeSec: 100},
	}
	st = EvaluateRebootBudget(sameBootHist, budget, boot1Time.Add(-2*time.Hour), 110*time.Second, "boot-2")
	if st.Used != 1 || st.Allowed || st.WaitForMinGap.Std() != 15*time.Minute-10*time.Second {
		t.Fatalf("same-boot monotonic budget mismatch: %+v", st)
	}
}

func TestRebootBudgetSurvivesNTPForwardClockJump(t *testing.T) {
	budget := config.RebootBudgetConfig{
		MaxReboots: 1,
		Window:     config.Duration(time.Hour),
		MinGap:     config.Duration(15 * time.Minute),
	}

	// RTC-less host recorded a reboot near Unix epoch during boot-1.
	// On boot-2, brief connectivity steps the wall clock forward to 2026, then network fails again.
	boot1Epoch := time.Date(1970, 1, 1, 0, 10, 0, 0, time.UTC)
	boot2Synced := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	history := []RebootEntry{
		{At: boot1Epoch, BootID: "boot-1", UptimeSec: 600},
	}

	// At uptime 5m in boot-2: forward jump must NOT erase boot-1 history or bypass budget/min_gap.
	st := EvaluateRebootBudget(history, budget, boot2Synced, 5*time.Minute, "boot-2")
	if st.Used != 1 || !st.Exhausted || st.Allowed {
		t.Fatalf("expected budget exhausted after forward NTP jump, got %+v", st)
	}

	// With MaxReboots=2, min_gap must also be enforced via uptime fallback.
	budgetTwo := budget
	budgetTwo.MaxReboots = 2
	st = EvaluateRebootBudget(history, budgetTwo, boot2Synced, 5*time.Minute, "boot-2")
	if st.Used != 1 || st.Allowed || st.WaitForMinGap.Std() != 10*time.Minute {
		t.Fatalf("expected min_gap 10m via uptime fallback after forward NTP jump, got %+v", st)
	}

	// Machine.Evaluate must not prune the prior-boot entry on forward jump either.
	cfg := testConfig()
	cfg.RebootBudget = budget
	m := NewMachine(cfg, State{
		BootID:        "boot-1",
		RebootHistory: history,
	}, "boot-2", "edge-1")
	m.Evaluate(onlineCycle(), boot2Synced, 5*time.Minute)
	if len(m.State().RebootHistory) != 1 {
		t.Fatalf("expected reboot history preserved after forward NTP jump, got %+v", m.State().RebootHistory)
	}

	// Once real uptime exceeds the 1h window, the entry expires cleanly.
	st = EvaluateRebootBudget(history, budget, boot2Synced.Add(60*time.Minute), 65*time.Minute, "boot-2")
	if st.Used != 0 || st.Exhausted || !st.Allowed {
		t.Fatalf("expected reboot entry expired after 65m uptime, got %+v", st)
	}
}

func TestNewMachineClampsInvalidStateWithoutPanic(t *testing.T) {
	cfg := testConfig()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	m := NewMachine(cfg, State{
		BootID:              "boot-1",
		Phase:               PhaseEscalating,
		ConsecutiveFailures: -3,
		NextActionIndex:     -1,
	}, "boot-1", "edge-1")

	if !m.ConsumeDirty() {
		t.Fatal("expected NewMachine to mark state dirty when clamping invalid fields")
	}
	if m.State().NextActionIndex != 0 || m.State().ConsecutiveFailures != 0 {
		t.Fatalf("expected negative counters clamped to 0, got %+v", m.State())
	}

	// Offline cycle in PhaseEscalating must not panic and must execute Actions[0].
	dec := m.Evaluate(offlineCycle(), base, 10*time.Minute)
	if dec.Action == nil || dec.Action.Name != cfg.Actions[0].Name {
		t.Fatalf("expected first action %q, got %+v", cfg.Actions[0].Name, dec)
	}
}

func TestMachineNoActionsConfiguredOpensCircuitImmediately(t *testing.T) {
	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Actions = nil

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	m := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	dec := m.Evaluate(offlineCycle(), base, time.Minute)
	if m.State().Phase != PhaseCircuitOpen || dec.Action != nil {
		t.Fatalf("expected immediate CircuitOpen with empty actions, got dec=%+v state=%+v", dec, m.State())
	}
}

func TestNotificationQueuePartialDeliveryAndExpiry(t *testing.T) {
	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Notifications = []config.NotificationConfig{
		{Name: "t1", Type: config.NotifyWebhook, URL: "https://example.com/1"},
		{Name: "t2", Type: config.NotifyWebhook, URL: "https://example.com/2"},
	}

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	m := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	m.Evaluate(offlineCycle(), base, time.Minute)
	m.Evaluate(onlineCycle(), base.Add(10*time.Second), time.Minute+10*time.Second)

	pending := m.State().PendingNotifications
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending notification, got %d", len(pending))
	}
	evID := pending[0].ID

	// Partial delivery (only t1 succeeds) -> remains queued with t1 marked delivered.
	m.RecordNotificationResult(evID, []string{"t1"}, []string{"t1", "t2"}, base.Add(11*time.Second))
	pending = m.State().PendingNotifications
	if len(pending) != 1 || len(pending[0].DeliveredTargets) != 1 || pending[0].DeliveredTargets[0] != "t1" {
		t.Fatalf("expected partial delivery retained, got %+v", pending)
	}

	// Remaining target t2 succeeds -> removed from queue.
	m.RecordNotificationResult(evID, []string{"t2"}, []string{"t1", "t2"}, base.Add(12*time.Second))
	if len(m.State().PendingNotifications) != 0 {
		t.Fatalf("expected queue empty after full delivery, got %+v", m.State().PendingNotifications)
	}

	// Verify age expiry drops undeliverable events after 24h once the minimum attempt floor is met.
	m.Evaluate(offlineCycle(), base.Add(time.Minute), 2*time.Minute)
	m.Evaluate(onlineCycle(), base.Add(2*time.Minute), 3*time.Minute)
	evID2 := m.State().PendingNotifications[0].ID
	for attempt := 1; attempt < minNotificationAttempts; attempt++ {
		m.RecordNotificationResult(evID2, nil, []string{"t1", "t2"}, base.Add(26*time.Hour))
		if len(m.State().PendingNotifications) != 1 {
			t.Fatalf("attempt %d/%d should not expire event prematurely, got %+v",
				attempt, minNotificationAttempts, m.State().PendingNotifications)
		}
	}
	m.RecordNotificationResult(evID2, nil, []string{"t1", "t2"}, base.Add(26*time.Hour))
	if len(m.State().PendingNotifications) != 0 {
		t.Fatalf("expected expired notification dropped at attempt floor, got %+v", m.State().PendingNotifications)
	}

	// Verify fresh events survive past minNotificationAttempts and expire at maxNotificationAttempts.
	m.Evaluate(offlineCycle(), base.Add(3*time.Minute), 4*time.Minute)
	m.Evaluate(onlineCycle(), base.Add(4*time.Minute), 5*time.Minute)
	evID3 := m.State().PendingNotifications[0].ID
	for attempt := 1; attempt < maxNotificationAttempts; attempt++ {
		m.RecordNotificationResult(evID3, nil, []string{"t1", "t2"}, base.Add(5*time.Minute))
		if len(m.State().PendingNotifications) != 1 {
			t.Fatalf("fresh event expired early at attempt %d/%d", attempt, maxNotificationAttempts)
		}
	}
	m.RecordNotificationResult(evID3, nil, []string{"t1", "t2"}, base.Add(5*time.Minute))
	if len(m.State().PendingNotifications) != 0 {
		t.Fatalf("expected event dropped at maxNotificationAttempts, got %+v", m.State().PendingNotifications)
	}
}

func TestNotificationQueueSurvivesForwardNTPJumpBeforeAttemptFloor(t *testing.T) {
	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1
	cfg.Notifications = []config.NotificationConfig{
		{Name: "t1", Type: config.NotifyWebhook, URL: "https://example.com/1"},
		{Name: "t2", Type: config.NotifyWebhook, URL: "https://example.com/2"},
	}

	// Host without an RTC queues a recovery event while wall clock is still at epoch 1970.
	preNTP := time.Date(1970, 1, 1, 0, 5, 0, 0, time.UTC)
	postNTP := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	m := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	m.Evaluate(offlineCycle(), preNTP, time.Minute)
	m.Evaluate(onlineCycle(), preNTP.Add(10*time.Second), time.Minute+10*time.Second)

	pending := m.State().PendingNotifications
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending notification, got %d", len(pending))
	}
	evID := pending[0].ID

	// NTP steps the wall clock forward by decades before delivery; a transient failure on attempt 1
	// and partial failure on attempt 2 must retain the event instead of expiring it immediately.
	m.RecordNotificationResult(evID, nil, []string{"t1", "t2"}, postNTP)
	pending = m.State().PendingNotifications
	if len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("attempt 1 after forward NTP jump should retain event, got %+v", pending)
	}

	m.RecordNotificationResult(evID, []string{"t1"}, []string{"t1", "t2"}, postNTP.Add(30*time.Second))
	pending = m.State().PendingNotifications
	if len(pending) != 1 || pending[0].Attempts != 2 || len(pending[0].DeliveredTargets) != 1 || pending[0].DeliveredTargets[0] != "t1" {
		t.Fatalf("attempt 2 after forward NTP jump should retain partial delivery, got %+v", pending)
	}

	// Delivery completes on attempt 3 and clears the queue.
	m.RecordNotificationResult(evID, []string{"t2"}, []string{"t1", "t2"}, postNTP.Add(time.Minute))
	if len(m.State().PendingNotifications) != 0 {
		t.Fatalf("expected queue empty after remaining target succeeded, got %+v", m.State().PendingNotifications)
	}

	// An event that still cannot be delivered by the attempt floor is expired cleanly.
	m.Evaluate(offlineCycle(), preNTP.Add(2*time.Minute), 2*time.Minute)
	m.Evaluate(onlineCycle(), preNTP.Add(3*time.Minute), 3*time.Minute)
	evID2 := m.State().PendingNotifications[0].ID

	m.RecordNotificationResult(evID2, nil, []string{"t1", "t2"}, postNTP.Add(2*time.Minute))
	m.RecordNotificationResult(evID2, nil, []string{"t1", "t2"}, postNTP.Add(3*time.Minute))
	if len(m.State().PendingNotifications) != 1 {
		t.Fatalf("expected event retained before reaching attempt floor, got %+v", m.State().PendingNotifications)
	}
	m.RecordNotificationResult(evID2, nil, []string{"t1", "t2"}, postNTP.Add(4*time.Minute))
	if len(m.State().PendingNotifications) != 0 {
		t.Fatalf("expected undeliverable event expired at attempt floor, got %+v", m.State().PendingNotifications)
	}
}

func TestNotificationEventIDsAvoidCollisionAfterRestartAtSameTimestamp(t *testing.T) {
	cfg := testConfig()
	cfg.Monitor.BootGrace = 0
	cfg.Monitor.FailureThreshold = 1

	ts := time.Date(1970, 1, 1, 0, 5, 0, 0, time.UTC)
	m1 := NewMachine(cfg, NewState(), "boot-1", "edge-1")
	m1.Evaluate(offlineCycle(), ts, time.Minute)
	m1.Evaluate(onlineCycle(), ts, time.Minute+10*time.Second)

	persisted := m1.State()
	if len(persisted.PendingNotifications) != 1 {
		t.Fatalf("expected 1 queued notification, got %d", len(persisted.PendingNotifications))
	}

	// Simulate a restart/reboot on an RTC-less host where the wall clock repeats the same second.
	m2 := NewMachine(cfg, persisted, "boot-2", "edge-1")
	m2.Evaluate(offlineCycle(), ts, time.Minute)
	m2.Evaluate(onlineCycle(), ts, time.Minute+10*time.Second)

	pending := m2.State().PendingNotifications
	if len(pending) != 2 {
		t.Fatalf("expected 2 queued notifications, got %d", len(pending))
	}
	if pending[0].ID == pending[1].ID {
		t.Fatalf("duplicate notification event ID generated after restart: %q", pending[0].ID)
	}
}
