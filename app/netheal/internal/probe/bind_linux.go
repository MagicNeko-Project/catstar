//go:build linux

package probe

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

func bindToDeviceControl(iface string) func(network, address string, rawConn syscall.RawConn) error {
	if iface == "" {
		return nil
	}
	return func(network, address string, rawConn syscall.RawConn) error {
		var sockErr error
		err := rawConn.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface)
		})
		if err != nil {
			return fmt.Errorf("raw socket control for interface %q: %w", iface, err)
		}
		if sockErr != nil {
			return fmt.Errorf("SO_BINDTODEVICE(%q): %w", iface, sockErr)
		}
		return nil
	}
}
