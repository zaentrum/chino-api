package auth

import (
	"context"
	"net/url"
	"testing"
)

// A person's limits go to katalog-api as parameters of its own, in place of
// any the query held; the key an answer is kept under tells limits apart that
// allow other titles, and is one for the same libraries in any order.
func TestLimits(t *testing.T) {
	age := func(n int) *int { return &n }
	for _, tc := range []struct {
		limits     Limits
		query, key string
		limited    bool
	}{
		{Limits{}, "q=a", "-/*", false},
		{Limits{MaxRating: age(12)}, "max_rating=12&q=a", "12/*", true},
		{Limits{MaxRating: age(0)}, "max_rating=0&q=a", "0/*", true},
		{Limits{Libraries: []string{"shows", "kids"}}, "libraries=kids%2Cshows&q=a", "-/kids,shows", true},
		{Limits{Libraries: []string{"kids", "shows", "kids"}}, "libraries=kids%2Cshows&q=a", "-/kids,shows", true},
		{Limits{Libraries: []string{}}, "libraries=&q=a", "-/", true},
		{Limits{MaxRating: age(6), Libraries: []string{"kids"}}, "libraries=kids&max_rating=6&q=a", "6/kids", true},
	} {
		q := url.Values{"q": {"a"}, "libraries": {"every", "one"}, "max_rating": {"99"}}
		tc.limits.SetQuery(q)
		if got := q.Encode(); got != tc.query {
			t.Errorf("%+v: %s, want %s", tc.limits, got, tc.query)
		}
		if got := tc.limits.Key(); got != tc.key {
			t.Errorf("%+v: key %q, want %q", tc.limits, got, tc.key)
		}
		if got := tc.limits.Limited(); got != tc.limited {
			t.Errorf("%+v: limited %v", tc.limits, got)
		}
	}

	ctx := WithLibraries(WithMaxRating(context.Background(), 12), nil)
	if l := LimitsFromContext(ctx); l.Libraries == nil || l.Key() != "12/" {
		t.Errorf("a person of no library, capped at 12: %q", l.Key())
	}
	if l := LimitsFromContext(context.Background()); l.Limited() {
		t.Errorf("nobody's limits: %+v", l)
	}
}
