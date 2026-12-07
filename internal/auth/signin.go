package auth

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// A fresh sign-in. An access token says when its person signed in, with
// their password, in the claim auth_time: seconds since 1970. A sign-in that
// is at most a few minutes old stands in for the account's code where the
// person changes it (the account lock). The time is the sign-in's, not the
// token's: a token an app renewed carries the time of the sign-in it goes
// back to, so however new a token is, it is no fresher than that. When the
// token was issued (iat) and when it runs out (exp) play no part, and a
// token without the claim is of no fresh sign-in.

// AuthTimeClaim is the claim of an access token that says when its person
// signed in.
const AuthTimeClaim = "auth_time"

// authTimeOf reads the auth_time claim of a verified token, in seconds since
// 1970: false without the claim, and for one that is no JSON number (a
// string, null, anything else).
func authTimeOf(tok *oidc.IDToken) (float64, bool) {
	var claims map[string]json.RawMessage
	if err := tok.Claims(&claims); err != nil {
		return 0, false
	}
	return authTime(claims[AuthTimeClaim])
}

// authTime reads a JSON value as a time in seconds since 1970: a number.
func authTime(raw json.RawMessage) (float64, bool) {
	var at float64
	if len(raw) == 0 || raw[0] == '"' || string(raw) == "null" || json.Unmarshal(raw, &at) != nil {
		return 0, false
	}
	return at, true
}

// signInAhead is how far after now an auth_time may be and still count as
// now: an issuer whose clock runs a little ahead of this server's. One
// further ahead is of no fresh sign-in.
const signInAhead = time.Minute

// SignedInWithin reports whether the bearer the request was verified with
// says a sign-in that is at most age old at now: its auth_time is no more
// than age before now, and no more than signInAhead after it. Never for a
// bearer without the claim, for a stream token, or with OIDC off.
func SignedInWithin(ctx context.Context, now time.Time, age time.Duration) bool {
	at, ok := ctx.Value(signInKey).(float64)
	if !ok {
		return false
	}
	since := float64(now.UnixNano())/float64(time.Second) - at
	return since >= -signInAhead.Seconds() && since <= age.Seconds()
}
