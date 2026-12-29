//go:build !linux

package http

import (
	"net"
	"time"
)

// setUserTimeout does nothing: chino-api is served from Linux, and elsewhere
// the system's own time stays.
func setUserTimeout(*net.TCPConn, time.Duration) {}
