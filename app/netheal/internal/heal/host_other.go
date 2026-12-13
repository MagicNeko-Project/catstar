//go:build !linux

package heal

import "time"

var processStartTime = time.Now()

func (RealHost) Uptime() (time.Duration, error) {
	return time.Since(processStartTime), nil
}

func (RealHost) BootID() (string, error) {
	return "non-linux", nil
}
