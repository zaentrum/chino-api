package http

import (
	"log/slog"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// setUserTimeout sets c's TCP_USER_TIMEOUT (tcp(7)).
func setUserTimeout(c *net.TCPConn, after time.Duration) {
	raw, err := c.SyscallConn()
	if err != nil {
		return // closed already
	}
	var set error
	if raw.Control(func(fd uintptr) {
		set = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(after.Milliseconds()))
	}) == nil && set != nil {
		slog.Warn("a connection keeps the system's own time for an end that is gone", "err", set.Error())
	}
}
