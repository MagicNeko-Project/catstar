package observability

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"
	"time"
)

const (
	defaultJournalTimeout = 5 * time.Second
	maxJournalOutputBytes = 1 << 20 // 1 MiB
)

// JournalFetcher retrieves systemd journal entries for a given invocation ID.
type JournalFetcher func(ctx context.Context, invocationID string) string

// CollectSystemdJournal reads the systemd journal for the active unit invocation
// (matching `journalctl -o cat _SYSTEMD_INVOCATION_ID=<id>`). Returns an empty
// string if invocationID is empty or journalctl is unavailable.
func CollectSystemdJournal(ctx context.Context, invocationID string) string {
	invocationID = strings.TrimSpace(invocationID)
	if invocationID == "" {
		return ""
	}

	journalCtx, cancel := context.WithTimeout(ctx, defaultJournalTimeout)
	defer cancel()

	cmd := exec.CommandContext(journalCtx, "journalctl", "--no-pager", "-o", "cat", "_SYSTEMD_INVOCATION_ID="+invocationID)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	if err := cmd.Start(); err != nil {
		return ""
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, io.LimitReader(stdout, maxJournalOutputBytes))
	_ = cmd.Wait()

	return strings.TrimRight(buf.String(), "\n")
}
