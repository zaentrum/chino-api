package http

import (
	"context"
	"net"
	"net/http"
	"time"
)

// NewServer is the server of chino-api at addr, which answers with h.
func NewServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout=0 → no per-response deadline. The 30s default
		// was killing /play streams mid-transcode: chino-api stopped
		// writing to the client after 30s of wall time, which cancels
		// the upstream proxy's context, which SIGKILLs ffmpeg. Player
		// saw a truncated empty_moov duration, fired `ended`, and
		// reconnected ~every 20s. Long-lived video responses need no
		// write deadline; the upstream's own context cancel (client
		// disconnect, server shutdown) still terminates the request.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, peerKey{}, c)
		},
	}
}

// peerKey is the key of a request's connection in its context.
type peerKey struct{}

// giveUpPeer has the connection of r end once its other end has acknowledged
// nothing of what was sent for the time after. Without it the system sends
// again for a quarter of an hour. The other end is the proxy where there is
// one, which acknowledges for an app that is gone.
//
// It is for a request that is its connection's last: a player that is paused
// takes nothing for hours, and Linux counts that as well.
func giveUpPeer(r *http.Request, after time.Duration) {
	if c, is := r.Context().Value(peerKey{}).(*net.TCPConn); is {
		setUserTimeout(c, after)
	}
}
