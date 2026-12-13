//go:build !linux

package probe

import (
	"fmt"
	"syscall"
)

func bindToDeviceControl(iface string) func(network, address string, rawConn syscall.RawConn) error {
	if iface == "" {
		return nil
	}
	return func(network, address string, rawConn syscall.RawConn) error {
		return fmt.Errorf("interface binding (%q) requires Linux SO_BINDTODEVICE", iface)
	}
}
