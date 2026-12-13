package heal

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// SDNotifier sends systemd sd_notify status messages.
type SDNotifier interface {
	Notify(state string) error
}

// SystemdNotifier sends sd_notify datagrams over a Unix domain socket.
type SystemdNotifier struct {
	socketPath string
}

// NewSystemdNotifier creates a notifier bound to socketPath (typically os.Getenv("NOTIFY_SOCKET")).
func NewSystemdNotifier(socketPath string) *SystemdNotifier {
	return &SystemdNotifier{socketPath: strings.TrimSpace(socketPath)}
}

// Notify sends a newline-delimited sd_notify payload. It is a no-op when no socket is configured.
func (s *SystemdNotifier) Notify(state string) error {
	if s == nil || s.socketPath == "" {
		return nil
	}
	addrPath := s.socketPath
	if strings.HasPrefix(addrPath, "@") {
		// Linux abstract namespace sockets replace leading '@' with a NUL byte.
		addrPath = "\x00" + addrPath[1:]
	}

	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{
		Name: addrPath,
		Net:  "unixgram",
	})
	if err != nil {
		return fmt.Errorf("dial NOTIFY_SOCKET: %w", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte(state)); err != nil {
		return fmt.Errorf("write NOTIFY_SOCKET: %w", err)
	}
	return nil
}

// WatchdogIntervalFromEnv returns the systemd watchdog period if WATCHDOG_USEC is set for this PID.
func WatchdogIntervalFromEnv() time.Duration {
	usecRaw := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if usecRaw == "" {
		return 0
	}
	if pidRaw := strings.TrimSpace(os.Getenv("WATCHDOG_PID")); pidRaw != "" {
		pid, err := strconv.Atoi(pidRaw)
		if err != nil || pid != os.Getpid() {
			return 0
		}
	}
	usec, err := strconv.ParseInt(usecRaw, 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	return time.Duration(usec) * time.Microsecond
}

// Watchdog pings systemd with WATCHDOG=1 while the main loop continues advancing its liveness deadline.
type Watchdog struct {
	notifier           SDNotifier
	interval           time.Duration
	safetyMargin       time.Duration
	startedAt          time.Time
	deadlineOffsetNano atomic.Int64
	cancel             context.CancelFunc
	done               chan struct{}
}

// StartWatchdog starts a background watchdog pinger if interval > 0 and notifier != nil.
func StartWatchdog(parentCtx context.Context, notifier SDNotifier, interval time.Duration) *Watchdog {
	if notifier == nil || interval <= 0 {
		return nil
	}
	pingEvery := max(interval/2, 50*time.Millisecond)
	safetyMargin := min(15*time.Second, pingEvery)

	ctx, cancel := context.WithCancel(parentCtx)
	w := &Watchdog{
		notifier:     notifier,
		interval:     pingEvery,
		safetyMargin: safetyMargin,
		startedAt:    time.Now(),
		cancel:       cancel,
		done:         make(chan struct{}),
	}
	w.Extend(interval)

	go func() {
		defer close(w.done)
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// time.Since uses Go's monotonic clock, making liveness immune to NTP wall-clock jumps.
				if time.Since(w.startedAt).Nanoseconds() <= w.deadlineOffsetNano.Load() {
					_ = w.notifier.Notify("WATCHDOG=1")
				}
			}
		}
	}()
	return w
}

// Extend advances the monotonic liveness deadline so legitimate bounded waits/probes/actions keep pinging.
func (w *Watchdog) Extend(budget time.Duration) {
	if w == nil {
		return
	}
	deadline := time.Since(w.startedAt) + max(budget, 0) + w.safetyMargin
	w.deadlineOffsetNano.Store(deadline.Nanoseconds())
}

// Stop terminates the watchdog goroutine and waits for exit.
func (w *Watchdog) Stop() {
	if w == nil {
		return
	}
	w.cancel()
	<-w.done
}
