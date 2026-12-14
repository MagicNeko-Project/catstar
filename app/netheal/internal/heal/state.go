package heal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/notify"
)

const stateSchemaVersion = 1

// Phase represents the current state of the healing state machine.
type Phase string

const (
	PhaseHealthy     Phase = "healthy"
	PhaseDegraded    Phase = "degraded"
	PhaseEscalating  Phase = "escalating"
	PhaseCircuitOpen Phase = "circuit_open"
)

func isValidPhase(p Phase) bool {
	switch p {
	case PhaseHealthy, PhaseDegraded, PhaseEscalating, PhaseCircuitOpen:
		return true
	default:
		return false
	}
}

// RebootEntry records a reboot initiated by netheal for rolling budget enforcement.
type RebootEntry struct {
	At        time.Time `json:"at"`
	BootID    string    `json:"boot_id"`
	UptimeSec float64   `json:"uptime_sec"`
}

// Incident tracks an ongoing outage across probe cycles, escalations, and reboots.
type Incident struct {
	StartedAt     time.Time             `json:"started_at"`
	TotalFailures int                   `json:"total_failures"`
	Reboots       int                   `json:"reboots"`
	Actions       []notify.ActionRecord `json:"actions,omitempty"`
}

// State is the durable JSON snapshot persisted across restarts and reboots.
type State struct {
	Version              int            `json:"version"`
	BootID               string         `json:"boot_id,omitempty"`
	Phase                Phase          `json:"phase"`
	ConsecutiveFailures  int            `json:"consecutive_failures"`
	NextActionIndex      int            `json:"next_action_index"`
	CircuitReason        string         `json:"circuit_reason,omitempty"`
	LastCheckAt          time.Time      `json:"last_check_at,omitzero"`
	LastHealthyAt        time.Time      `json:"last_healthy_at,omitzero"`
	ActiveIncident       *Incident      `json:"active_incident,omitempty"`
	RebootHistory        []RebootEntry  `json:"reboot_history,omitempty"`
	PendingNotifications []notify.Event `json:"pending_notifications,omitempty"`
}

// NewState returns a fresh Healthy state.
func NewState() State {
	return State{
		Version: stateSchemaVersion,
		Phase:   PhaseHealthy,
	}
}

// LoadState reads state from path. If the file does not exist, it returns NewState(), false, nil.
func LoadState(path string) (State, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewState(), false, nil
		}
		return NewState(), false, fmt.Errorf("read state file %q: %w", path, err)
	}

	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return NewState(), true, fmt.Errorf("parse state file %q: %w", path, err)
	}
	if st.Version != 0 && st.Version != stateSchemaVersion {
		return NewState(), true, fmt.Errorf("parse state file %q: unsupported state version %d", path, st.Version)
	}
	if st.Phase == "" {
		st.Phase = PhaseHealthy
	} else if !isValidPhase(st.Phase) {
		return NewState(), true, fmt.Errorf("parse state file %q: invalid phase %q", path, st.Phase)
	}
	if st.NextActionIndex < 0 {
		return NewState(), true, fmt.Errorf("parse state file %q: negative next_action_index %d", path, st.NextActionIndex)
	}
	if st.ConsecutiveFailures < 0 {
		return NewState(), true, fmt.Errorf("parse state file %q: negative consecutive_failures %d", path, st.ConsecutiveFailures)
	}
	st.Version = stateSchemaVersion
	return st, true, nil
}

// SaveStateAtomic writes state atomically using temp file + fsync + rename + parent directory fsync.
func SaveStateAtomic(path string, st State) error {
	st.Version = stateSchemaVersion
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".netheal-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename state file into place: %w", err)
	}
	cleanup = false

	// Fsync parent directory so the atomic rename survives an imminent reboot.
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}
