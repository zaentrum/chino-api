package http

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The system gives a device's connection up that its app no longer
// acknowledges, within the 60 seconds with a comment every 20; and no other
// request's, which may be a paused player's.
func Test14C12AnAppThatVanishedIsGivenUp(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	given := func() (after []int) {
		in.mu.Lock()
		defer in.mu.Unlock()
		if len(in.conns) == 0 {
			t.Fatal("the server knows no connection of its own")
		}
		for _, c := range in.conns {
			raw, err := c.SyscallConn()
			if err != nil {
				continue // closed
			}
			_ = raw.Control(func(fd uintptr) {
				ms, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
				if err != nil {
					t.Error(err)
				}
				if ms != 0 {
					after = append(after, ms)
				}
			})
		}
		return after
	}
	if got := given(); len(got) != 0 {
		t.Errorf("connections of other requests are given up after %v ms", got)
	}
	in.connects(t, bearerWith(t, dw.is, "kid-1", nil), playTV, "Living Room TV", nil)
	got := given()
	if len(got) != 1 || got[0] < 20_000 || got[0]+int(deviceComment.Milliseconds()) > 60_000 {
		t.Errorf("the device's connection is given up after %v ms, want one, within 60 s with a comment every %v", got, deviceComment)
	}
}
