package heal

import (
	"fmt"
	"slices"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
	"github.com/MagicNeko-Project/netheal/internal/notify"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

const (
	maxIncidentActions      = 50
	maxPendingNotifications = 20
	minNotificationAttempts = 3
	maxNotificationAttempts = 50
	maxNotificationAge      = 24 * time.Hour
)

// RebootBudgetStatus describes current rolling reboot budget consumption.
type RebootBudgetStatus struct {
	Used          int             `json:"used"`
	Max           int             `json:"max"`
	Window        config.Duration `json:"window"`
	Allowed       bool            `json:"allowed"`
	Exhausted     bool            `json:"exhausted"`
	WaitForMinGap config.Duration `json:"wait_for_min_gap"`
}

// Decision is the pure output of one state-machine evaluation step.
type Decision struct {
	Wait               time.Duration
	Action             *config.ActionConfig
	IsReboot           bool
	FlushNotifications bool
	StatusText         string
	BootGraceActive    bool
}

// Machine implements the deterministic connectivity healing state machine.
type Machine struct {
	cfg      config.Config
	state    State
	hostname string
	eventSeq uint64
	dirty    bool
}

// NewMachine initializes the state machine and reconciles cross-reboot state transitions.
func NewMachine(cfg config.Config, st State, bootID, hostname string) *Machine {
	dirty := false
	if !isValidPhase(st.Phase) {
		st.Phase = PhaseHealthy
		dirty = true
	}
	if st.NextActionIndex < 0 {
		st.NextActionIndex = 0
		dirty = true
	}
	if st.ConsecutiveFailures < 0 {
		st.ConsecutiveFailures = 0
		dirty = true
	}

	if st.BootID == "" {
		st.BootID = bootID
		dirty = true
	} else if bootID != "" && st.BootID != bootID {
		// New kernel boot detected: preserve RebootHistory, ActiveIncident, and PendingNotifications,
		// while resetting per-boot failure counters, escalation cursor, and circuit breaker.
		st.BootID = bootID
		st.Phase = PhaseHealthy
		st.ConsecutiveFailures = 0
		st.NextActionIndex = 0
		st.CircuitReason = ""
		dirty = true
	}

	return &Machine{
		cfg:      cfg,
		state:    st,
		hostname: hostname,
		dirty:    dirty,
	}
}

// State returns a deep-enough snapshot of current state suitable for persistence or inspection.
func (m *Machine) State() State {
	cp := m.state
	if m.state.ActiveIncident != nil {
		inc := *m.state.ActiveIncident
		inc.Actions = slices.Clone(m.state.ActiveIncident.Actions)
		cp.ActiveIncident = &inc
	}
	cp.RebootHistory = slices.Clone(m.state.RebootHistory)
	if len(m.state.PendingNotifications) > 0 {
		cp.PendingNotifications = make([]notify.Event, len(m.state.PendingNotifications))
		for i, ev := range m.state.PendingNotifications {
			evCopy := ev
			evCopy.Actions = slices.Clone(ev.Actions)
			evCopy.DeliveredTargets = slices.Clone(ev.DeliveredTargets)
			cp.PendingNotifications[i] = evCopy
		}
	}
	return cp
}

// ConsumeDirty reports whether durable state changed since the last consumption and clears the flag.
func (m *Machine) ConsumeDirty() bool {
	wasDirty := m.dirty
	m.dirty = false
	return wasDirty
}

// MarkDirty marks durable state as requiring persistence.
func (m *Machine) MarkDirty() {
	m.dirty = true
}

// Evaluate processes one probe cycle and returns the next scheduling and recovery decision.
func (m *Machine) Evaluate(cycle probe.CycleResult, now time.Time, uptime time.Duration) Decision {
	now = now.UTC()
	if m.pruneRebootHistory(now, uptime) {
		m.dirty = true
	}

	if cycle.Online {
		return m.handleOnline(cycle, now)
	}
	return m.handleOffline(cycle, now, uptime)
}

func (m *Machine) handleOnline(cycle probe.CycleResult, now time.Time) Decision {
	hadIncident := m.state.ActiveIncident != nil
	wasNonHealthy := m.state.Phase != PhaseHealthy || m.state.ConsecutiveFailures != 0 || m.state.NextActionIndex != 0 || m.state.CircuitReason != ""

	if hadIncident {
		inc := m.state.ActiveIncident
		if len(m.cfg.Notifications) > 0 {
			durSec := max(int64(now.Sub(inc.StartedAt).Seconds()), int64(0))
			m.enqueueNotification(notify.Event{
				ID:              m.nextEventID(notify.EventRecovered, now),
				Kind:            notify.EventRecovered,
				Host:            m.hostname,
				Timestamp:       now,
				StartedAt:       inc.StartedAt,
				DurationSeconds: durSec,
				TotalFailures:   inc.TotalFailures,
				Actions:         slices.Clone(inc.Actions),
				Reboots:         inc.Reboots,
			})
		}
		m.state.ActiveIncident = nil
		m.dirty = true
	}

	if wasNonHealthy {
		m.state.Phase = PhaseHealthy
		m.state.ConsecutiveFailures = 0
		m.state.NextActionIndex = 0
		m.state.CircuitReason = ""
		m.dirty = true
	}

	// Persist the first healthy verification once; skip steady-state timestamp writes to avoid flash wear.
	if m.state.LastHealthyAt.IsZero() {
		m.dirty = true
	}
	m.state.LastCheckAt = now
	m.state.LastHealthyAt = now

	return Decision{
		Wait:               m.cfg.Monitor.Interval.Std(),
		FlushNotifications: len(m.state.PendingNotifications) > 0,
		StatusText:         fmt.Sprintf("Healthy (%d/%d probes ok)", cycle.Passed, cycle.Total),
	}
}

func (m *Machine) handleOffline(cycle probe.CycleResult, now time.Time, uptime time.Duration) Decision {
	m.state.LastCheckAt = now

	// Suppress failure counting and recovery actions during boot grace.
	bootGrace := m.cfg.Monitor.BootGrace.Std()
	if bootGrace > 0 && uptime < bootGrace {
		remaining := bootGrace - uptime
		wait := min(m.cfg.Monitor.RetryInterval.Std(), remaining)
		if wait <= 0 {
			wait = time.Second
		}
		return Decision{
			Wait:            wait,
			BootGraceActive: true,
			StatusText:      fmt.Sprintf("Boot grace (%s remaining; %d/%d probes ok)", remaining.Round(time.Second), cycle.Passed, cycle.Total),
		}
	}

	if m.state.Phase == PhaseCircuitOpen {
		if m.state.ActiveIncident != nil {
			m.state.ActiveIncident.TotalFailures++
			m.dirty = true
		}
		return Decision{
			Wait:       m.cfg.Monitor.CooldownInterval.Std(),
			StatusText: fmt.Sprintf("Circuit open (%s)", m.state.CircuitReason),
		}
	}

	m.state.ConsecutiveFailures++
	if m.state.ActiveIncident == nil {
		m.state.ActiveIncident = &Incident{
			StartedAt: now,
		}
	}
	m.state.ActiveIncident.TotalFailures++
	m.dirty = true

	if m.state.Phase != PhaseEscalating {
		if m.state.ConsecutiveFailures < m.cfg.Monitor.FailureThreshold {
			m.state.Phase = PhaseDegraded
			return Decision{
				Wait: m.cfg.Monitor.RetryInterval.Std(),
				StatusText: fmt.Sprintf("Degraded (%d/%d failures; %d/%d probes ok)",
					m.state.ConsecutiveFailures, m.cfg.Monitor.FailureThreshold, cycle.Passed, cycle.Total),
			}
		}
		m.state.Phase = PhaseEscalating
	}

	return m.evaluateEscalation(now, uptime)
}

func (m *Machine) evaluateEscalation(now time.Time, uptime time.Duration) Decision {
	if m.state.NextActionIndex >= len(m.cfg.Actions) {
		reason := "all recovery actions exhausted"
		if len(m.cfg.Actions) == 0 {
			reason = "no recovery actions configured"
		}
		return m.openCircuit(reason, now)
	}

	step := m.cfg.Actions[m.state.NextActionIndex]
	if step.Type == config.ActionReboot {
		budget := EvaluateRebootBudget(m.state.RebootHistory, m.cfg.RebootBudget, now, uptime, m.state.BootID)
		if budget.Exhausted {
			reason := fmt.Sprintf("reboot budget exhausted (%d/%d within %s)",
				budget.Used, budget.Max, budget.Window)
			return m.openCircuit(reason, now)
		}
		if budget.WaitForMinGap.Std() > 0 {
			wait := min(budget.WaitForMinGap.Std(), m.cfg.Monitor.CooldownInterval.Std())
			return Decision{
				Wait: wait,
				StatusText: fmt.Sprintf("Escalating (reboot deferred %s by min_gap)",
					budget.WaitForMinGap.Std().Round(time.Second)),
			}
		}

		// Record reboot intent before executing so atomic persistence survives immediate OS shutdown.
		m.state.RebootHistory = append(m.state.RebootHistory, RebootEntry{
			At:        now,
			BootID:    m.state.BootID,
			UptimeSec: uptime.Seconds(),
		})
		m.state.ActiveIncident.Reboots++
		m.appendIncidentAction(notify.ActionRecord{
			Name:   step.Name,
			Type:   step.Type,
			At:     now,
			BootID: m.state.BootID,
		})
		m.state.NextActionIndex++
		m.dirty = true

		stepCopy := step
		return Decision{
			Action:     &stepCopy,
			IsReboot:   true,
			Wait:       step.SoakDuration(),
			StatusText: fmt.Sprintf("Escalating (step %d/%d: %s)", m.state.NextActionIndex, len(m.cfg.Actions), step.Name),
		}
	}

	m.state.NextActionIndex++
	m.dirty = true

	stepCopy := step
	return Decision{
		Action:     &stepCopy,
		IsReboot:   false,
		Wait:       step.SoakDuration(),
		StatusText: fmt.Sprintf("Escalating (step %d/%d: %s)", m.state.NextActionIndex, len(m.cfg.Actions), step.Name),
	}
}

func (m *Machine) openCircuit(reason string, now time.Time) Decision {
	m.state.Phase = PhaseCircuitOpen
	m.state.CircuitReason = reason
	m.dirty = true

	if len(m.cfg.Notifications) > 0 && m.state.ActiveIncident != nil {
		inc := m.state.ActiveIncident
		durSec := max(int64(now.Sub(inc.StartedAt).Seconds()), int64(0))
		m.enqueueNotification(notify.Event{
			ID:              m.nextEventID(notify.EventCircuitOpen, now),
			Kind:            notify.EventCircuitOpen,
			Host:            m.hostname,
			Timestamp:       now,
			StartedAt:       inc.StartedAt,
			DurationSeconds: durSec,
			TotalFailures:   inc.TotalFailures,
			Actions:         slices.Clone(inc.Actions),
			Reboots:         inc.Reboots,
			Reason:          reason,
		})
	}

	return Decision{
		Wait:               m.cfg.Monitor.CooldownInterval.Std(),
		FlushNotifications: len(m.state.PendingNotifications) > 0,
		StatusText:         fmt.Sprintf("Circuit open (%s)", reason),
	}
}

// AbortReboot cancels a planned reboot that could not be safely persisted to disk
// and opens the circuit breaker to prevent an unbounded reboot loop.
func (m *Machine) AbortReboot(step config.ActionConfig, now time.Time, reason string) Decision {
	now = now.UTC()
	if n := len(m.state.RebootHistory); n > 0 && m.state.RebootHistory[n-1].BootID == m.state.BootID {
		m.state.RebootHistory = m.state.RebootHistory[:n-1]
	}
	if m.state.NextActionIndex > 0 {
		m.state.NextActionIndex--
	}
	if m.state.ActiveIncident != nil {
		if m.state.ActiveIncident.Reboots > 0 {
			m.state.ActiveIncident.Reboots--
		}
		if n := len(m.state.ActiveIncident.Actions); n > 0 {
			last := &m.state.ActiveIncident.Actions[n-1]
			if last.Type == config.ActionReboot && last.Name == step.Name {
				last.Error = "aborted: " + reason
			}
		}
	}
	return m.openCircuit("failed to persist state before reboot: "+reason, now)
}

// RecordActionResult records the execution result of a recovery action on the active incident.
func (m *Machine) RecordActionResult(step config.ActionConfig, now time.Time, execErr error) {
	if m.state.ActiveIncident == nil {
		return
	}
	errStr := ""
	if execErr != nil {
		errStr = execErr.Error()
	}

	if step.Type == config.ActionReboot {
		// Reboot action was pre-recorded prior to execution; attach any error if command failed.
		if errStr != "" && len(m.state.ActiveIncident.Actions) > 0 {
			last := &m.state.ActiveIncident.Actions[len(m.state.ActiveIncident.Actions)-1]
			if last.Type == config.ActionReboot && last.Name == step.Name {
				last.Error = errStr
				m.dirty = true
			}
		}
		return
	}

	m.appendIncidentAction(notify.ActionRecord{
		Name:   step.Name,
		Type:   step.Type,
		At:     now.UTC(),
		BootID: m.state.BootID,
		Error:  errStr,
	})
	m.dirty = true
}

// NotificationOutcome describes the queue disposition after a notification delivery attempt.
type NotificationOutcome struct {
	Delivered bool
	Expired   bool
	Attempts  int
}

// RecordNotificationResult updates delivery tracking and removes completed or expired events.
func (m *Machine) RecordNotificationResult(eventID string, newlyDelivered []string, allTargets []string, now time.Time) NotificationOutcome {
	now = now.UTC()
	for i := range m.state.PendingNotifications {
		ev := &m.state.PendingNotifications[i]
		if ev.ID != eventID {
			continue
		}
		ev.Attempts++
		for _, target := range newlyDelivered {
			if !slices.Contains(ev.DeliveredTargets, target) {
				ev.DeliveredTargets = append(ev.DeliveredTargets, target)
			}
		}

		allDelivered := true
		for _, target := range allTargets {
			if !slices.Contains(ev.DeliveredTargets, target) {
				allDelivered = false
				break
			}
		}

		// Require a minimum attempt floor before age-based expiry so a forward NTP clock jump
		// on an RTC-less host cannot discard a queued event after a single transient failure.
		age := now.Sub(ev.Timestamp)
		expired := !allDelivered && (ev.Attempts >= maxNotificationAttempts ||
			(ev.Attempts >= minNotificationAttempts && age > maxNotificationAge))
		attempts := ev.Attempts
		if allDelivered || expired {
			m.state.PendingNotifications = slices.Delete(m.state.PendingNotifications, i, i+1)
		}
		m.dirty = true
		return NotificationOutcome{
			Delivered: allDelivered,
			Expired:   expired,
			Attempts:  attempts,
		}
	}
	return NotificationOutcome{}
}

// EvaluateRebootBudget computes reboot budget availability safely across reboots and NTP clock jumps.
func EvaluateRebootBudget(
	history []RebootEntry,
	budget config.RebootBudgetConfig,
	now time.Time,
	uptime time.Duration,
	currentBootID string,
) RebootBudgetStatus {
	window := budget.Window.Std()
	minGap := budget.MinGap.Std()

	status := RebootBudgetStatus{
		Max:    budget.MaxReboots,
		Window: config.Duration(window),
	}
	if budget.MaxReboots == 0 {
		status.Exhausted = true
		return status
	}

	var smallestElapsed time.Duration
	hasRecent := false

	for _, entry := range history {
		elapsed := rebootElapsed(entry, now, uptime, currentBootID, window)
		if elapsed < window {
			status.Used++
			if !hasRecent || elapsed < smallestElapsed {
				smallestElapsed = elapsed
				hasRecent = true
			}
		}
	}

	if status.Used >= budget.MaxReboots {
		status.Exhausted = true
		return status
	}

	if hasRecent && minGap > 0 && smallestElapsed < minGap {
		status.WaitForMinGap = config.Duration(minGap - smallestElapsed)
		return status
	}

	status.Allowed = true
	return status
}

// rebootElapsed returns a conservative lower bound on elapsed time since a recorded reboot.
// On backward wall-clock jumps or implausible forward jumps (wallElapsed exceeding uptime + window,
// such as an RTC-less host stepping from epoch to current time via NTP), it falls back to kernel
// uptime so reboot history is never prematurely erased. Trade-off: after a genuine power-off longer
// than window, prior reboot entries remain counted until kernel uptime exceeds window (fail-safe).
func rebootElapsed(entry RebootEntry, now time.Time, uptime time.Duration, currentBootID string, window time.Duration) time.Duration {
	if currentBootID != "" && entry.BootID == currentBootID {
		entryUptime := time.Duration(entry.UptimeSec * float64(time.Second))
		return max(uptime-entryUptime, 0)
	}

	safeUptime := max(uptime, 0)
	wallElapsed := now.Sub(entry.At)
	if wallElapsed < 0 {
		return safeUptime
	}
	if window > 0 && wallElapsed-safeUptime > window {
		return safeUptime
	}
	return max(wallElapsed, safeUptime)
}

func (m *Machine) pruneRebootHistory(now time.Time, uptime time.Duration) bool {
	if len(m.state.RebootHistory) == 0 {
		return false
	}
	window := m.cfg.RebootBudget.Window.Std()
	if window <= 0 {
		return false
	}
	kept := m.state.RebootHistory[:0]
	pruned := false
	for _, entry := range m.state.RebootHistory {
		if rebootElapsed(entry, now, uptime, m.state.BootID, window) < window {
			kept = append(kept, entry)
		} else {
			pruned = true
		}
	}
	if pruned {
		if len(kept) == 0 {
			m.state.RebootHistory = nil
		} else {
			m.state.RebootHistory = kept
		}
	}
	return pruned
}

func (m *Machine) appendIncidentAction(rec notify.ActionRecord) {
	if m.state.ActiveIncident == nil {
		return
	}
	actions := append(m.state.ActiveIncident.Actions, rec)
	if len(actions) > maxIncidentActions {
		actions = actions[len(actions)-maxIncidentActions:]
	}
	m.state.ActiveIncident.Actions = actions
}

func (m *Machine) enqueueNotification(ev notify.Event) {
	queue := append(m.state.PendingNotifications, ev)
	if len(queue) > maxPendingNotifications {
		queue = queue[len(queue)-maxPendingNotifications:]
	}
	m.state.PendingNotifications = queue
}

func (m *Machine) nextEventID(kind notify.EventKind, now time.Time) string {
	for {
		m.eventSeq++
		id := fmt.Sprintf("%s-%d-%d", kind, now.Unix(), m.eventSeq)
		collision := false
		for _, ev := range m.state.PendingNotifications {
			if ev.ID == id {
				collision = true
				break
			}
		}
		if !collision {
			return id
		}
	}
}
