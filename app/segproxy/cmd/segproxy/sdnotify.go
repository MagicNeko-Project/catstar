package main

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"time"
)

const sdNotifyWriteTimeout = time.Second

// sdNotifier delivers systemd sd_notify(3) datagrams over NOTIFY_SOCKET.
type sdNotifier struct {
	socketPath string
}

// newSDNotifierFromEnv captures NOTIFY_SOCKET and clears it from the environment
// so child processes cannot inherit the supervisor socket.
func newSDNotifierFromEnv() sdNotifier {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock != "" {
		_ = os.Unsetenv("NOTIFY_SOCKET")
	}
	return sdNotifier{socketPath: sock}
}

// notify sends a state datagram to the supervisor socket.
// It is a no-op when no socket was configured.
func (n sdNotifier) notify(state string) error {
	if n.socketPath == "" {
		return nil
	}
	if len(n.socketPath) < 2 || (n.socketPath[0] != '/' && n.socketPath[0] != '@') {
		return fmt.Errorf("invalid NOTIFY_SOCKET %q: must start with '/' or '@'", n.socketPath)
	}
	if n.socketPath[0] == '@' && runtime.GOOS != "linux" {
		return fmt.Errorf("invalid NOTIFY_SOCKET %q: abstract sockets are only supported on Linux", n.socketPath)
	}

	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{
		Name: n.socketPath,
		Net:  "unixgram",
	})
	if err != nil {
		return fmt.Errorf("dial NOTIFY_SOCKET: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetWriteDeadline(time.Now().Add(sdNotifyWriteTimeout)); err != nil {
		return fmt.Errorf("set NOTIFY_SOCKET write deadline: %w", err)
	}
	if _, err := conn.Write([]byte(state)); err != nil {
		return fmt.Errorf("write NOTIFY_SOCKET: %w", err)
	}
	return nil
}
