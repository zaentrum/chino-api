package auth

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A request's rights are read once, from the credential it is let in with. A
// request that stays open, the event stream, is held to them no longer than
// that credential holds: a change of a person's rights applies when their
// access token is next renewed (people.md, When a change takes effect).

// bearerUntilKey holds when the bearer a request was verified with runs out.
type bearerUntilKey struct{}

// withBearerUntil is ctx for a request verified with a bearer that runs out at
// until.
func withBearerUntil(ctx context.Context, until time.Time) context.Context {
	return context.WithValue(ctx, bearerUntilKey{}, until)
}

// RunsOut is when the credential r was let in with runs out: its bearer's
// expiry, else its stream pass's. false for a request with neither, which is
// every request with OIDC off.
func (v *Verifier) RunsOut(r *http.Request) (time.Time, bool) {
	if until, ok := r.Context().Value(bearerUntilKey{}).(time.Time); ok {
		return until, true
	}
	if pass := r.URL.Query().Get("stream"); pass != "" && v.enabled && v.signer != nil {
		return v.signer.runsOut(pass)
	}
	return time.Time{}, false
}

// runsOut is when the pass token, one that holds now, stops holding.
func (s *Signer) runsOut(token string) (time.Time, bool) {
	if _, err := s.verify(token); err != nil {
		return time.Time{}, false
	}
	payload, _, _ := strings.Cut(token, ".")
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return time.Time{}, false
	}
	_, expiry, _ := strings.Cut(string(body), "|")
	last, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	// A pass holds through the second it names (verify).
	return time.Unix(last+1, 0), true
}
