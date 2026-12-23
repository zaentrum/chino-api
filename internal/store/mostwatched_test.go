package store

import (
	"context"
	"maps"
	"testing"
)

// The counts that order the most watched lists are of one account's viewings,
// or of all accounts' together; no user is never everyone.
func Test5C23ViewingCountsOfOneAccountAndOfAll(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, w := range []struct{ user, item string }{{"u1", "a"}, {"u1", "a"}, {"u1", "b"}, {"u2", "a"}, {"u2", "c"}} {
		if _, err := st.p.Exec(ctx, `INSERT INTO viewings (user_id, item_id) VALUES ($1, $2)`, w.user, w.item); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		got  func() (map[string]int64, error)
		want map[string]int64
	}{
		{"u1", func() (map[string]int64, error) { return st.ViewingCounts(ctx, "u1") }, map[string]int64{"a": 2, "b": 1}},
		{"no user", func() (map[string]int64, error) { return st.ViewingCounts(ctx, "") }, map[string]int64{}},
		{"all", func() (map[string]int64, error) { return st.ViewingCountsOfAll(ctx) }, map[string]int64{"a": 3, "b": 1, "c": 1}},
	} {
		got, err := c.got()
		if err != nil || !maps.Equal(got, c.want) {
			t.Errorf("%s: %v %v, want %v", c.name, got, err, c.want)
		}
	}
}
