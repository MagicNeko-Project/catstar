package heal

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
	"github.com/MagicNeko-Project/netheal/internal/notify"
	"github.com/MagicNeko-Project/netheal/internal/probe"
)

// Checker executes a connectivity probe cycle.
type Checker interface {
	Check(ctx context.Context) probe.CycleResult
}

// ActionRunner executes a single recovery action step.
type ActionRunner interface {
	Execute(ctx context.Context, step config.ActionConfig) error
}

// NotificationSender delivers deferred notifications to configured endpoints.
type NotificationSender interface {
	HasTargets() bool
	TargetNames() []string
	Send(ctx context.Context, ev notify.Event) (newlyDelivered []string, failures map[string]error)
}

// DaemonOptions configures the healing daemon runtime.
type DaemonOptions struct {
	Config           config.Config
	StatePath        string
	DryRun           bool
	Checker          Checker
	ActionRunner     ActionRunner
	Notifier         NotificationSender
	Host             HostInfo
	SDNotifier       SDNotifier
	WatchdogInterval time.Duration
	Logger           *slog.Logger
	Sleep            func(ctx context.Context, d time.Duration) error
}

// Daemon runs the continuous connectivity monitor and escalation loop.
type Daemon struct {
	opts DaemonOptions
}

// NewDaemon constructs a Daemon with sensible defaults for optional runtime hooks.
func NewDaemon(opts DaemonOptions) *Daemon {
	if opts.Host == nil {
		opts.Host = RealHost{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SDNotifier == nil {
		opts.SDNotifier = NewSystemdNotifier(os.Getenv("NOTIFY_SOCKET"))
	}
	if opts.Sleep == nil {
		opts.Sleep = sleepContext
	}
	return &Daemon{opts: opts}
}

// Run executes the monitoring loop until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	var lock *FileLock
	if !d.opts.DryRun {
		var err error
		lock, err = AcquireLock(d.opts.StatePath)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Release() }()
	}

	st, existed, err := LoadState(d.opts.StatePath)
	if err != nil {
		d.opts.Logger.Warn("ignoring unreadable state file and starting clean",
			"path", d.opts.StatePath,
			"error", err,
		)
		st = NewState()
	}

	bootID, err := d.opts.Host.BootID()
	if err != nil {
		d.opts.Logger.Warn("failed to read kernel boot_id; cross-reboot detection degraded", "error", err)
	}

	machine := NewMachine(d.opts.Config, st, bootID, d.opts.Host.Hostname())
	if !d.opts.DryRun && (machine.ConsumeDirty() || !existed) {
		if err := SaveStateAtomic(d.opts.StatePath, machine.State()); err != nil {
			return fmt.Errorf("initialize state file: %w", err)
		}
	}

	d.opts.Logger.Info("netheal started",
		"state_file", d.opts.StatePath,
		"dry_run", d.opts.DryRun,
		"probes", len(d.opts.Config.Probes),
		"quorum", d.opts.Config.Monitor.Quorum.String(),
		"actions", len(d.opts.Config.Actions),
		"boot_id", bootID,
	)

	d.sdNotify("READY=1\nSTATUS=Starting initial probe cycle")

	watchdog := StartWatchdog(ctx, d.opts.SDNotifier, d.opts.WatchdogInterval)
	defer func() {
		watchdog.Stop()
		d.sdNotify("STOPPING=1\nSTATUS=Shutting down")
	}()

	maxProbeBudget := d.maxProbeTimeout()
	lastPhase := machine.State().Phase

	for {
		if ctx.Err() != nil {
			return nil
		}

		watchdog.Extend(maxProbeBudget)
		cycle := d.opts.Checker.Check(ctx)
		if ctx.Err() != nil {
			return nil
		}

		now := d.opts.Host.Now()
		uptime, err := d.opts.Host.Uptime()
		if err != nil {
			d.opts.Logger.Warn("failed to read kernel uptime; assuming boot grace elapsed", "error", err)
			uptime = d.opts.Config.Monitor.BootGrace.Std()
		}

		decision := machine.Evaluate(cycle, now, uptime)
		currentState := machine.State()
		if currentState.Phase != lastPhase || !cycle.Online {
			d.logCycle(cycle, currentState, decision)
			lastPhase = currentState.Phase
		}

		if decision.IsReboot && !d.opts.DryRun {
			// Persist reboot record to disk before invoking systemctl reboot.
			// If persistence fails, abort the reboot and open the circuit to prevent an unbounded reboot loop.
			if err := SaveStateAtomic(d.opts.StatePath, machine.State()); err != nil {
				d.opts.Logger.Error("aborting reboot: failed to persist state prior to reboot", "error", err)
				decision = machine.AbortReboot(*decision.Action, d.opts.Host.Now(), err.Error())
				lastPhase = machine.State().Phase
			} else {
				_ = machine.ConsumeDirty()
			}
		}

		if decision.Action != nil {
			d.sdNotify("STATUS=" + decision.StatusText)
			watchdog.Extend(decision.Action.TimeoutDuration())
			execErr := d.opts.ActionRunner.Execute(ctx, *decision.Action)
			if execErr != nil {
				if decision.IsReboot && ctx.Err() != nil {
					d.opts.Logger.Info("reboot action interrupted by daemon shutdown",
						"action", decision.Action.Name,
					)
					return nil
				}
				d.opts.Logger.Error("recovery action failed",
					"action", decision.Action.Name,
					"type", decision.Action.Type,
					"error", execErr,
				)
			}
			machine.RecordActionResult(*decision.Action, d.opts.Host.Now(), execErr)
		}

		if decision.FlushNotifications {
			d.flushNotifications(ctx, machine, watchdog)
		}

		if !d.opts.DryRun && machine.ConsumeDirty() {
			if err := SaveStateAtomic(d.opts.StatePath, machine.State()); err != nil {
				d.opts.Logger.Error("failed to persist state", "error", err)
				machine.MarkDirty()
			}
		}

		d.sdNotify("STATUS=" + decision.StatusText)

		if decision.Wait > 0 {
			watchdog.Extend(decision.Wait)
			if err := d.opts.Sleep(ctx, decision.Wait); err != nil {
				return nil
			}
		}
	}
}

func (d *Daemon) flushNotifications(ctx context.Context, machine *Machine, watchdog *Watchdog) {
	if d.opts.Notifier == nil || !d.opts.Notifier.HasTargets() {
		return
	}
	pending := machine.State().PendingNotifications
	if len(pending) == 0 {
		return
	}

	allTargets := d.opts.Notifier.TargetNames()
	maxTimeout := d.maxNotificationTimeout()

	for _, ev := range pending {
		if ctx.Err() != nil {
			return
		}
		if d.opts.DryRun {
			title, _ := notify.FormatSummary(ev)
			d.opts.Logger.Info("dry-run: skipping deferred notification",
				"event_id", ev.ID,
				"kind", ev.Kind,
				"title", title,
			)
			machine.RecordNotificationResult(ev.ID, allTargets, allTargets, d.opts.Host.Now())
			continue
		}

		watchdog.Extend(maxTimeout)
		delivered, failures := d.opts.Notifier.Send(ctx, ev)
		if ctx.Err() != nil && len(delivered) == 0 {
			return
		}
		outcome := machine.RecordNotificationResult(ev.ID, delivered, allTargets, d.opts.Host.Now())
		if len(delivered) > 0 {
			d.opts.Logger.Info("delivered deferred notification",
				"event_id", ev.ID,
				"kind", ev.Kind,
				"targets", delivered,
			)
		}
		for target, err := range failures {
			msg := "notification delivery failed; will retry"
			if outcome.Expired {
				msg = "notification delivery failed"
			}
			d.opts.Logger.Warn(msg,
				"event_id", ev.ID,
				"kind", ev.Kind,
				"target", target,
				"error", err,
			)
		}
		if outcome.Expired {
			d.opts.Logger.Error("dropping expired deferred notification",
				"event_id", ev.ID,
				"kind", ev.Kind,
				"attempts", outcome.Attempts,
			)
		}
	}
}

func (d *Daemon) logCycle(cycle probe.CycleResult, st State, decision Decision) {
	if cycle.Online {
		d.opts.Logger.Info("connectivity healthy",
			"phase", st.Phase,
			"passed", cycle.Passed,
			"total", cycle.Total,
			"duration", cycle.Duration.Round(time.Millisecond),
		)
		return
	}

	var failed []string
	for _, r := range cycle.Results {
		if !r.OK {
			failed = append(failed, fmt.Sprintf("%s(%s)", r.Name, r.Error))
		}
	}

	attrs := []any{
		"phase", st.Phase,
		"passed", cycle.Passed,
		"required", cycle.Required,
		"total", cycle.Total,
		"consecutive_failures", st.ConsecutiveFailures,
		"failed_probes", strings.Join(failed, "; "),
	}
	if decision.BootGraceActive {
		d.opts.Logger.Info("probe cycle failed during boot grace", attrs...)
		return
	}
	d.opts.Logger.Warn("probe cycle failed", attrs...)
}

func (d *Daemon) maxProbeTimeout() time.Duration {
	var maxT time.Duration
	for _, p := range d.opts.Config.Probes {
		if t := p.TimeoutDuration(); t > maxT {
			maxT = t
		}
	}
	return max(maxT, 5*time.Second)
}

func (d *Daemon) maxNotificationTimeout() time.Duration {
	var maxT time.Duration
	for _, n := range d.opts.Config.Notifications {
		if t := n.TimeoutDuration(); t > maxT {
			maxT = t
		}
	}
	return max(maxT, 5*time.Second)
}

func (d *Daemon) sdNotify(payload string) {
	if d.opts.SDNotifier == nil {
		return
	}
	if err := d.opts.SDNotifier.Notify(payload); err != nil {
		d.opts.Logger.Debug("sd_notify failed", "error", err)
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
