package auth

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// A sign-in is fresh by the bearer's auth_time alone (P.C13): at most the
// age before now, to the second; one up to a minute after now, an issuer's
// clock that runs ahead, counts as now, and one further ahead is not fresh;
// never without the claim.
func TestPC13ASignInIsFreshByItsAuthTime(t *testing.T) {
	now := time.Date(2026, 11, 3, 18, 42, 0, 0, time.UTC)
	const age = 5 * time.Minute
	at := func(ago time.Duration) context.Context {
		return context.WithValue(context.Background(), signInKey, float64(now.Add(-ago).Unix()))
	}
	for name, c := range map[string]struct {
		ctx   context.Context
		fresh bool
	}{
		"signed in now":                {at(0), true},
		"a second ago":                 {at(time.Second), true},
		"4 minutes 59 ago":             {at(age - time.Second), true},
		"5 minutes ago":                {at(age), true},
		"5 minutes and a second ago":   {at(age + time.Second), false},
		"an hour ago":                  {at(time.Hour), false},
		"a second from now":            {at(-time.Second), true},
		"a minute from now":            {at(-time.Minute), true},
		"a minute and a second ahead":  {at(-time.Minute - time.Second), false},
		"an hour from now":             {at(-time.Hour), false},
		"no auth_time":                 {context.Background(), false},
		"a subject and roles, no time": {context.WithValue(context.Background(), subjectKey, "parent-1"), false},
		"a time of another type":       {context.WithValue(context.Background(), signInKey, now.Unix()), false},
	} {
		if got := SignedInWithin(c.ctx, now, age); got != c.fresh {
			t.Errorf("%s: fresh %v, want %v", name, got, c.fresh)
		}
	}
	// A clock between two seconds: a sign-in in the second that has begun is
	// not after now.
	if !SignedInWithin(at(0), now.Add(400*time.Millisecond), age) {
		t.Error("a sign-in 0.4 s ago is not fresh")
	}
	if SignedInWithin(at(age), now.Add(400*time.Millisecond), age) {
		t.Error("a sign-in 5 minutes and 0.4 s ago is fresh")
	}
	if SignedInWithin(at(-time.Minute), now.Add(-400*time.Millisecond), age) {
		t.Error("a sign-in a minute and 0.4 s ahead is fresh")
	}
	if signInAhead != time.Minute {
		t.Errorf("an auth_time up to %v ahead counts as now, want a minute", signInAhead)
	}
}

// The auth_time claim is read as a JSON number of seconds, and as nothing
// else: a string, null, a boolean and a list are no time.
func TestPC13AuthTimeIsANumberOfSeconds(t *testing.T) {
	for raw, want := range map[string]float64{"1793731320": 1793731320, "1793731320.5": 1793731320.5, "0": 0, "-5": -5} {
		if got, ok := authTime(json.RawMessage(raw)); !ok || got != want {
			t.Errorf("%s: %v, %v; want %v", raw, got, ok, want)
		}
	}
	for _, raw := range []string{``, `null`, `"1793731320"`, `true`, `[1793731320]`, `{"t":1793731320}`, `1e999`, `abc`} {
		if got, ok := authTime(json.RawMessage(raw)); ok {
			t.Errorf("%s is read as the time %v", raw, got)
		}
	}
}
