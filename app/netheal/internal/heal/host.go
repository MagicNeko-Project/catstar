package heal

import (
	"os"
	"time"
)

// HostInfo supplies wall time, kernel uptime, boot identity, and hostname.
type HostInfo interface {
	Now() time.Time
	Uptime() (time.Duration, error)
	BootID() (string, error)
	Hostname() string
}

// RealHost queries the live Linux host kernel and OS environment.
type RealHost struct{}

func (RealHost) Now() time.Time {
	return time.Now().UTC()
}

func (RealHost) Hostname() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "localhost"
	}
	return name
}
