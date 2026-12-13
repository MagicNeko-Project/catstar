//go:build linux

package heal

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	procUptimePath = "/proc/uptime"
	procBootIDPath = "/proc/sys/kernel/random/boot_id"
)

func (RealHost) Uptime() (time.Duration, error) {
	return parseProcUptimeFile(procUptimePath)
}

func (RealHost) BootID() (string, error) {
	data, err := os.ReadFile(procBootIDPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", procBootIDPath, err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("%s is empty", procBootIDPath)
	}
	return id, nil
}

func parseProcUptimeFile(path string) (time.Duration, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	return parseProcUptime(string(data))
}

func parseProcUptime(raw string) (time.Duration, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty uptime content")
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("invalid uptime value %q", fields[0])
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
