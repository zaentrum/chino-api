package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Against Postgres: an account that still exists has the code it had after an
// admin's deletion of its data, whatever portal-api does next and whenever it
// does it. Past the hour the deletion's id is ignored and removed, and the
// code stays, read as set and checked alike, until chino-api is told that
// the account is gone (ClearLock).
func TestAnAdminsDeletionNeverTakesTheCodeByItself(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	adminDeletes := func(t *testing.T, user string) string {
		t.Helper()
		d, err := st.DeleteUserDataBeforeAccount(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	// anothersWrite is a write of another account's, which removes the ids
	// past their hour.
	anothersWrite := func(t *testing.T, user string) {
		t.Helper()
		if err := st.CheckAccount(ctx, "code-bystander"); err != nil {
			t.Fatal(err)
		}
		if n := keptIDs(t, st, user); n != 0 {
			t.Fatalf("%d ids of %s kept past the hour, want none", n, user)
		}
	}
	for _, c := range []struct {
		name, user string
		then       func(t *testing.T, user, deletion string)
	}{
		{"an undo after the hour", "code-late-undo", func(t *testing.T, user, deletion string) {
			anothersWrite(t, user)
			if err := st.ForgetDeletion(ctx, user, deletion); !errors.Is(err, ErrDeletionNotKept) {
				t.Errorf("the late undo: %v, want ErrDeletionNotKept", err)
			}
		}},
		{"a deletion tried again after the hour", "code-tried-again", func(t *testing.T, user, _ string) {
			if err := st.ForgetDeletion(ctx, user, adminDeletes(t, user)); err != nil {
				t.Errorf("the second deletion's undo: %v", err)
			}
		}},
		{"no undo at all", "code-no-undo", func(t *testing.T, user, _ string) {
			anothersWrite(t, user)
		}},
		{"no write of any account since", "code-no-write", func(*testing.T, string, string) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			setCode(t, st, c.user, "482913")
			deletion := adminDeletes(t, c.user)
			deletedAgo(t, st, c.user, DeletedAccountKept+time.Minute)
			c.then(t, c.user, deletion)

			if state, err := st.LockOf(ctx, c.user); err != nil || !state.Set {
				t.Errorf("the code, read: %+v, %v; want it set", state, err)
			}
			if err := st.CheckLock(ctx, c.user, tv, "482913"); err != nil {
				t.Errorf("the code, checked: %v; want it taken", err)
			}

			// Told that the account is gone, the code goes.
			if err := st.ClearLock(ctx, c.user); err != nil {
				t.Fatal(err)
			}
			if state, err := st.LockOf(ctx, c.user); err != nil || state.Set {
				t.Errorf("the code of the account that is gone: %+v, %v; want none", state, err)
			}
		})
	}
}
