package store

import (
	"context"
	"testing"
	"time"
)

// #64: a deletion is one taker's at a time; one left to later waits as long
// as it is old, from a minute to an hour; one asked for again is not ended by
// what was known of the one before; and an admin's deletion of the account's
// data, made while the account may stay, keeps it.
func Test64AnOwnDeletionIsKept(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	count := func() (n int) {
		t.Helper()
		if err := st.p.QueryRow(ctx, `SELECT count(*) FROM own_deletions WHERE user_id = 'own-1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	claim := func(want bool) OwnDeletion {
		t.Helper()
		o, found, err := st.ClaimOwnDeletion(ctx)
		if err != nil || found != want {
			t.Fatalf("claimed %+v, %v, %v; want %v", o, found, err, want)
		}
		return o
	}
	set := func(sql string) {
		t.Helper()
		if _, err := st.p.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	was, first, err := st.BeginOwnDeletion(ctx, "own-1")
	if err != nil || !first {
		t.Fatalf("begun: %v, first %v", err, first)
	}
	claim(false) // the request's own
	set(`UPDATE own_deletions SET try_after = now()`)
	if o := claim(true); o != was {
		t.Errorf("claimed %+v, want %+v", o, was)
	}
	claim(false) // the later try's

	for _, c := range []struct {
		age  string
		want time.Duration
	}{{"1 second", time.Minute}, {"7 minutes", 7 * time.Minute}, {"3 days", time.Hour}, {"-1 day", time.Minute}} {
		set(`UPDATE own_deletions SET begun_at = now() - interval '` + c.age + `'`)
		if err := st.LaterOwnDeletion(ctx, was); err != nil {
			t.Fatal(err)
		}
		var wait float64
		if err := st.p.QueryRow(ctx, `SELECT extract(epoch FROM try_after - now())::float8 FROM own_deletions`).Scan(&wait); err != nil {
			t.Fatal(err)
		}
		if d := time.Duration(wait*float64(time.Second)) - c.want; d < -5*time.Second || d > 5*time.Second {
			t.Errorf("%s old: waits %.0f s, want %v", c.age, wait, c.want)
		}
	}

	set(`UPDATE own_deletions SET begun_at = now() - interval '1 day'`)
	now, first, err := st.BeginOwnDeletion(ctx, "own-1")
	if err != nil || first || now.ID == was.ID {
		t.Fatalf("begun again: %+v after %+v, first %v, %v", now, was, first, err)
	}
	if err := st.DropOwnDeletion(ctx, was); err != nil || count() != 1 {
		t.Errorf("the deletion before took the later one: %v", err)
	}
	if dropped, err := st.DropEndedOwnDeletion(ctx, now); err != nil || dropped || count() != 1 {
		t.Errorf("one just begun counts as ended: %v, %v", dropped, err)
	}

	d, err := st.DeleteUserDataBeforeAccount(ctx, "own-1")
	if err != nil || d.Commit(ctx) != nil || count() != 1 {
		t.Errorf("an admin's deletion: %v, %d kept, want 1", err, count())
	}
	d, err = st.DeleteUserData(ctx, "own-1")
	if err != nil || d.Rollback(ctx) != nil || count() != 1 {
		t.Errorf("rolled back: %v, %d kept, want 1", err, count())
	}
	d, err = st.DeleteUserData(ctx, "own-1")
	if err != nil || d.Commit(ctx) != nil || count() != 0 {
		t.Errorf("done: %v, %d kept, want none", err, count())
	}
}
