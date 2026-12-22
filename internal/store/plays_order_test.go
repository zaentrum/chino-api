package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// The order of the openings of one device (ErrPlaySuperseded), against
// Postgres.

// Whatever order the openings of one device are written in, on two servers
// that share the database, the one that arrived last stays: every other is
// refused as late, or was written before and is ended.
func TestTheOpeningThatArrivedLastStays(t *testing.T) {
	st := testStoreSized(t, 12)
	other, err := New(context.Background(), st.p.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	const n = 24
	for round := range 3 {
		ids, errs := make([]string, n), make([]error, n)
		now := time.Now()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				o := opening(PlayKindPlay, phone)
				// The first arrived last, each other a second before the one
				// ahead of it.
				o.Arrived = now.Add(-time.Duration(i) * time.Second)
				on := st
				if i%2 == 1 {
					on = other
				}
				ids[i], _, errs[i] = on.OpenPlaySession(context.Background(), "kid-1", o)
			}()
		}
		close(start)
		wg.Wait()
		if errs[0] != nil {
			t.Fatalf("round %d: the one that arrived last: %v", round, errs[0])
		}
		ends(t, other, "the one that arrived last", "kid-1", ids[0], "")
		for i := 1; i < n; i++ {
			switch {
			case errors.Is(errs[i], ErrPlaySuperseded):
				if ids[i] != "" {
					t.Errorf("round %d: a late opening has the id %s", round, ids[i])
				}
			case errs[i] != nil:
				t.Fatalf("round %d: an opening beside others: %v", round, errs[i])
			default:
				ends(t, st, "one that arrived before it", "kid-1", ids[i], PlayEndedBySelf)
			}
		}
		playExec(t, st, `DELETE FROM play_sessions`)
	}
}

// A clock set back leaves sessions whose start lies ahead of it, alive or
// ended: they make no later opening of the device late.
func TestAClockSetBackMakesNoOpeningLate(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	gone := opened(t, st, "kid-1", PlayKindPlay, phone)
	if err := st.EndPlaySession(ctx, "kid-1", gone); err != nil {
		t.Fatal(err)
	}
	aged(t, st, gone, -time.Hour)
	there := opened(t, st, "kid-1", PlayKindPlay, phone)
	aged(t, st, there, -time.Hour)

	o := opening(PlayKindPlay, phone)
	o.Arrived = time.Now()
	id, _, err := st.OpenPlaySession(ctx, "kid-1", o)
	if err != nil {
		t.Fatalf("an opening after the clock was set back by an hour: %v", err)
	}
	ends(t, st, "the one before it", "kid-1", there, PlayEndedBySelf)
	ends(t, st, "the new one", "kid-1", id, "")
}
