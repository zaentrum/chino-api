package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// The tests of the play sessions (P.C7) run against Postgres. None waits: a
// session is aged by moving its times (aged), which is also what a step of
// the database's clock does to them.

const (
	playFilm  = "0f000000-0000-4000-8000-000000000001"
	playOther = "0f000000-0000-4000-8000-000000000002"
	playExtra = "0b6b2d0e-0000-4000-8000-000000000001"
)

// opening is a session's opening of kind on device.
func opening(kind, device string) PlayOpening {
	return PlayOpening{Name: "Mia", Kind: kind, ItemID: playFilm, DeviceID: device, DeviceName: "Living Room TV", DeviceKind: "tv", Client: "app 1.0"}
}

// opened is the id of a new session of userID's of kind on device.
func opened(t *testing.T, st *Store, userID, kind, device string) string {
	t.Helper()
	id, _, err := st.OpenPlaySession(context.Background(), userID, opening(kind, device))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// aged moves the times of the session id back by ago: what passes of its
// time in ago, or a clock set forward by it; ahead of the clock for a
// negative one, as a clock set back leaves them.
func aged(t *testing.T, st *Store, id string, ago time.Duration) {
	t.Helper()
	playExec(t, st, `UPDATE play_sessions SET started_at = started_at - $2 * interval '1 second',
		last_beat_at = last_beat_at - $2 * interval '1 second', expires_at = expires_at - $2 * interval '1 second' WHERE id = $1`, id, ago.Seconds())
}

func playExec(t *testing.T, st *Store, sql string, args ...any) {
	t.Helper()
	if _, err := st.p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// ends fails t unless userID's session id ended by by, "" for one that is
// alive.
func ends(t *testing.T, st *Store, what, userID, id, by string) {
	t.Helper()
	end, err := st.PlaySessionEnd(context.Background(), userID, id)
	got := ""
	if end != nil {
		got = end.By
	}
	if err != nil || got != by {
		t.Errorf("%s: ended by %q (%v), want %q", what, got, err, by)
	}
}

// beats fails t unless a beat of userID's session id is answered by by, ""
// for one that is alive.
func beats(t *testing.T, st *Store, what, userID, id, by string) {
	t.Helper()
	end, err := st.BeatPlaySession(context.Background(), userID, id, PlayBeat{})
	got := ""
	if end != nil {
		got = end.By
	}
	if err != nil || got != by {
		t.Errorf("%s: a beat is answered %q (%v), want %q", what, got, err, by)
	}
}

// A session is alive for 90 seconds after its opening and after each beat;
// then it ran out, at the 90th second, for good: a beat that comes after it
// changes nothing.
func TestPC7ASessionIsAliveFor90SecondsAfterABeat(t *testing.T) {
	st := testStore(t)
	id := opened(t, st, "kid-1", PlayKindPlay, phone)
	ends(t, st, "just opened", "kid-1", id, "")
	aged(t, st, id, 85*time.Second)
	ends(t, st, "85 s after its opening", "kid-1", id, "")
	beats(t, st, "85 s after its opening", "kid-1", id, "")
	aged(t, st, id, 85*time.Second)
	ends(t, st, "85 s after a beat", "kid-1", id, "")
	aged(t, st, id, 6*time.Second)
	beats(t, st, "91 s after a beat", "kid-1", id, PlayEndedByTimeout)
	ends(t, st, "after that beat", "kid-1", id, PlayEndedByTimeout)
	beats(t, st, "a second late beat", "kid-1", id, PlayEndedByTimeout)
	var atThe90th bool
	if err := st.p.QueryRow(context.Background(),
		`SELECT ended_at = last_beat_at + interval '90 seconds' FROM play_sessions WHERE id = $1`, id).Scan(&atThe90th); err != nil || !atThe90th {
		t.Errorf("it did not end 90 s after its last beat (%v)", err)
	}
}

// A session lasts 6 hours at most, however many beats come; a download is
// alive for those without a beat.
func TestPC7ASessionLasts6HoursAtMost(t *testing.T) {
	st := testStore(t)
	id, expires, err := st.OpenPlaySession(context.Background(), "kid-1", opening(PlayKindZap, phone))
	if err != nil || expires.Before(time.Now().Add(6*time.Hour-time.Minute)) || expires.After(time.Now().Add(6*time.Hour+time.Minute)) {
		t.Fatalf("it runs out %v (%v), want in 6 hours", expires, err)
	}
	download := opened(t, st, "kid-1", PlayKindDownload, phone)
	for _, s := range []string{id, download} {
		aged(t, st, s, 6*time.Hour-10*time.Second)
	}
	ends(t, st, "a download without a beat, 10 s before its 6 hours are over", "kid-1", download, "")
	playExec(t, st, `UPDATE play_sessions SET last_beat_at = now() WHERE id = $1`, id)
	beats(t, st, "a player 10 s before its 6 hours are over", "kid-1", id, "")
	for _, s := range []string{id, download} {
		playExec(t, st, `UPDATE play_sessions SET expires_at = expires_at - interval '11 seconds' WHERE id = $1`, s)
		beats(t, st, "after 6 hours", "kid-1", s, PlayEndedByTimeout)
	}
}

// Opening a session ends the one the same person had on the same device, by
// the person, and no other: not another device's, not the phone's for a
// screen it casts to, not another person's on that device, and not the
// download of a phone that plays, nor its player for a download. One whose
// time had run out is not ended by the person: it ran out.
func TestPC7ASessionADevice(t *testing.T) {
	st := testStore(t)
	first := opened(t, st, "kid-1", PlayKindPlay, phone)
	elsewhere := map[string]string{
		"another device's": opened(t, st, "kid-1", PlayKindPlay, tv),
		"the cast's":       opened(t, st, "kid-1", PlayKindPlay, phone+"/cast"),
		"the download's":   opened(t, st, "kid-1", PlayKindDownload, phone),
	}
	parents := opened(t, st, "parent-1", PlayKindPlay, phone)
	ends(t, st, "before it is opened again", "kid-1", first, "")

	second := opened(t, st, "kid-1", PlayKindZap, phone)
	ends(t, st, "opened again on the device", "kid-1", first, PlayEndedBySelf)
	ends(t, st, "the new one", "kid-1", second, "")
	for what, id := range elsewhere {
		ends(t, st, what, "kid-1", id, "")
	}
	ends(t, st, "another person's", "parent-1", parents, "")

	download := opened(t, st, "kid-1", PlayKindDownload, phone)
	ends(t, st, "a download opened again", "kid-1", elsewhere["the download's"], PlayEndedBySelf)
	ends(t, st, "the player beside it", "kid-1", second, "")

	aged(t, st, second, 2*time.Minute)
	opened(t, st, "kid-1", PlayKindPlay, phone)
	ends(t, st, "one that had run out", "kid-1", second, PlayEndedByTimeout)
	ends(t, st, "the download", "kid-1", download, "")
}

// Openings at once on one device, from two replicas, leave one session
// alive, and every other ended; none of them fails.
func TestPC7OpeningsAtOnceLeaveOneSessionAlive(t *testing.T) {
	st := testStoreSized(t, 12)
	other, err := New(context.Background(), st.p.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	const n = 24
	ids, errs := make([]string, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			on := st
			if i%2 == 1 {
				on = other
			}
			ids[i], _, errs[i] = on.OpenPlaySession(context.Background(), "kid-1", opening(PlayKindPlay, phone))
		}()
	}
	wg.Wait()
	alive := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("an opening beside others: %v", errs[i])
		}
		end, err := other.PlaySessionEnd(context.Background(), "kid-1", ids[i])
		if err != nil {
			t.Fatal(err)
		}
		if end == nil {
			alive++
		} else if end.By != PlayEndedBySelf {
			t.Errorf("one of them ended by %q", end.By)
		}
	}
	if alive != 1 {
		t.Errorf("%d sessions alive on one device, want 1", alive)
	}
}

// A session ended is ended for every replica at once, and beats sent while
// it ends do not bring it back: whatever came first, the end stays.
func TestPC7NoBeatBringsASessionBack(t *testing.T) {
	st := testStoreSized(t, 12)
	for round := range 10 {
		id := opened(t, st, "kid-1", PlayKindPlay, fmt.Sprintf("%032x", round))
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if end, err := st.BeatPlaySession(context.Background(), "kid-1", id, PlayBeat{}); err != nil || end != nil && end.By != PlayEndedBySelf {
					t.Errorf("a beat beside the end: %+v, %v", end, err)
				}
			}()
		}
		if err := st.EndPlaySession(context.Background(), "kid-1", id); err != nil {
			t.Error(err)
		}
		ends(t, st, "right after its end", "kid-1", id, PlayEndedBySelf)
		wg.Wait()
		ends(t, st, "after the beats beside its end", "kid-1", id, PlayEndedBySelf)
		beats(t, st, "after its end", "kid-1", id, PlayEndedBySelf)
	}
}

// How a session ended first is how it ended: ended by its person after it
// ran out, it ran out; ended by an admin, a beat says so, with the admin's
// name, and the person's own end after it changes nothing.
func TestPC7TheFirstEndStays(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	id := opened(t, st, "kid-1", PlayKindPlay, phone)
	aged(t, st, id, 2*time.Minute)
	if err := st.EndPlaySession(ctx, "kid-1", id); err != nil {
		t.Fatal(err)
	}
	ends(t, st, "ended after it ran out", "kid-1", id, PlayEndedByTimeout)

	id = opened(t, st, "kid-1", PlayKindPlay, phone)
	playExec(t, st, `UPDATE play_sessions SET ended_at = now(), ended_by = 'admin', ended_by_name = 'Alex' WHERE id = $1`, id)
	if err := st.EndPlaySession(ctx, "kid-1", id); err != nil {
		t.Fatal(err)
	}
	if end, err := st.BeatPlaySession(ctx, "kid-1", id, PlayBeat{}); err != nil || end == nil || *end != (PlayEnd{By: PlayEndedByAdmin, Name: "Alex"}) {
		t.Errorf("a beat of a session an admin ended: %+v, %v", end, err)
	}
}

// A step of the database's clock. Set forward by less than what is left of
// the 90 seconds, it ends nothing. Set back, a session seen ended stays
// ended; and one whose player is gone lives 90 seconds from the next
// opening of its person's or the next sweep, not for as long as the clock
// went back.
func TestPC7AClockStepBringsNothingBack(t *testing.T) {
	st := testStore(t)
	id := opened(t, st, "kid-1", PlayKindPlay, phone)
	aged(t, st, id, 50*time.Second)
	ends(t, st, "the clock set forward by 50 s", "kid-1", id, "")

	aged(t, st, id, 50*time.Second)
	ends(t, st, "without a beat for 100 s", "kid-1", id, PlayEndedByTimeout)
	aged(t, st, id, -time.Hour)
	ends(t, st, "the clock then set back by an hour", "kid-1", id, PlayEndedByTimeout)
	beats(t, st, "the clock then set back by an hour", "kid-1", id, PlayEndedByTimeout)

	for what, look := range map[string]func(){
		"an opening": func() { opened(t, st, "kid-1", PlayKindPlay, phone) },
		"a sweep": func() {
			if _, err := st.SweepPlaySessions(context.Background()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		gone := opened(t, st, "kid-1", PlayKindPlay, tv)
		aged(t, st, gone, -time.Hour)
		look()
		ends(t, st, what+" after the clock was set back by an hour", "kid-1", gone, "")
		aged(t, st, gone, 91*time.Second)
		ends(t, st, "91 s after "+what, "kid-1", gone, PlayEndedByTimeout)
	}
}

// refused fails t unless an opening of userID's on device, with a limit of one
// stream, is refused with the session counted and no other.
func refused(t *testing.T, st *Store, what, userID, device, counted string) {
	t.Helper()
	o, one := opening(PlayKindPlay, device), 1
	o.MaxStreams = &one
	id, _, err := st.OpenPlaySession(context.Background(), userID, o)
	var full *TooManyStreams
	if id != "" || !errors.As(err, &full) || len(full.Streams) != 1 || full.Streams[0].ID != counted {
		t.Errorf("%s: opened %q (%v), want a refusal that counts %s", what, id, err, counted)
	}
}

// A refusal keeps what it repaired of a clock set back: a player that is gone
// holds its place for 90 seconds from the refused opening, not for as long as
// the clock went back.
func TestPC8AClockStepHoldsNoPlaceForGood(t *testing.T) {
	st := testStore(t)
	gone := opened(t, st, "kid-1", PlayKindPlay, tv)
	aged(t, st, gone, -time.Hour)
	refused(t, st, "after the clock was set back by an hour", "kid-1", phone, gone)

	aged(t, st, gone, 91*time.Second)
	o, one := opening(PlayKindPlay, phone), 1
	o.MaxStreams = &one
	if _, _, err := st.OpenPlaySession(context.Background(), "kid-1", o); err != nil {
		t.Errorf("91 s after the refusal: %v, want the place free", err)
	}
	ends(t, st, "91 s after the refusal", "kid-1", gone, PlayEndedByTimeout)
}

// A refused opening opens nothing and ends nothing, not the session the same
// device had either.
func TestPC8ARefusalOpensAndEndsNothing(t *testing.T) {
	st := testStore(t)
	elsewhere := opened(t, st, "kid-1", PlayKindPlay, tv)
	here := opened(t, st, "kid-1", PlayKindPlay, phone)
	refused(t, st, "a limit of one", "kid-1", phone, elsewhere)

	ends(t, st, "the other device's", "kid-1", elsewhere, "")
	ends(t, st, "the same device's", "kid-1", here, "")
	var n int
	if err := st.p.QueryRow(context.Background(), `SELECT count(*) FROM play_sessions`).Scan(&n); err != nil || n != 2 {
		t.Errorf("sessions after the refusal: %d (%v), want 2", n, err)
	}
}

// Another person's session is as one there is not: no beat keeps it, and no
// end ends it.
func TestPC7AnotherPersonsSessionIsAsNone(t *testing.T) {
	st := testStore(t)
	id := opened(t, st, "kid-1", PlayKindPlay, phone)
	beats(t, st, "another person's beat", "parent-1", id, PlayEndedByTimeout)
	ends(t, st, "another person's look", "parent-1", id, PlayEndedByTimeout)
	if err := st.EndPlaySession(context.Background(), "parent-1", id); err != nil {
		t.Fatal(err)
	}
	ends(t, st, "ended by another person", "kid-1", id, "")
	beats(t, st, "a session of none", "kid-1", fmt.Sprintf("%032x", 7), PlayEndedByTimeout)
}

// A session keeps what it was opened with and what its last beat said: a
// beat that names a title names its extra or none, and one that leaves
// something out leaves it as it was.
func TestPC7WhatASessionKeeps(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	extra, height := playExtra, 1080
	o := opening(PlayKindPlay, phone)
	o.ExtraID, o.MaxHeight = &extra, &height
	id, _, err := st.OpenPlaySession(ctx, "kid-1", o)
	if err != nil {
		t.Fatal(err)
	}
	keeps := func(what, want string) {
		t.Helper()
		var got string
		if err := st.p.QueryRow(ctx, `SELECT concat_ws(' ', user_id, user_name, kind, item_id, coalesce(extra_id, '-'), device_id, device_name,
			device_kind, client, max_height, coalesce(state, '-'), coalesce(position_sec::text, '-'), coalesce(height::text, '-'))
			FROM play_sessions WHERE id = $1`, id).Scan(&got); err != nil || got != want {
			t.Errorf("%s: keeps %q (%v), want %q", what, got, err, want)
		}
	}
	who, on := "kid-1 Mia play ", " "+phone+" Living Room TV tv app 1.0 1080 "
	keeps("opened", who+playFilm+" "+playExtra+on+"- - -")
	str, num := func(s string) *string { return &s }, func(n int) *int { return &n }
	for _, b := range []struct {
		what string
		beat PlayBeat
		want string
	}{
		{"a beat that says all", PlayBeat{State: str("playing"), ItemID: str(playFilm), ExtraID: &extra, PositionSec: num(12), Height: num(720)}, playFilm + " " + playExtra + on + "playing 12 720"},
		{"a beat that says nothing", PlayBeat{}, playFilm + " " + playExtra + on + "playing 12 720"},
		{"a pause", PlayBeat{State: str("paused"), PositionSec: num(0)}, playFilm + " " + playExtra + on + "paused 0 720"},
		{"the next title", PlayBeat{State: str("playing"), ItemID: str(playOther), PositionSec: num(1)}, playOther + " -" + on + "playing 1 720"},
	} {
		if end, err := st.BeatPlaySession(ctx, "kid-1", id, b.beat); err != nil || end != nil {
			t.Fatalf("%s: %+v, %v", b.what, end, err)
		}
		keeps(b.what, who+b.want)
	}
}

// A session that ended is kept for 24 hours and then deleted; one whose time
// ran out unseen is ended by the sweep, at the time it ran out; one that is
// alive stays.
func TestPC7AnEndedSessionIsKeptForADay(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	alive := opened(t, st, "kid-1", PlayKindPlay, phone)
	day := opened(t, st, "kid-1", PlayKindPlay, tv)
	if err := st.EndPlaySession(ctx, "kid-1", day); err != nil {
		t.Fatal(err)
	}
	unseen := opened(t, st, "parent-1", PlayKindPlay, tv)
	aged(t, st, unseen, 25*time.Hour)
	recent := opened(t, st, "parent-1", PlayKindPlay, phone)
	aged(t, st, recent, 5*time.Hour)

	sweep := func(want int64) {
		t.Helper()
		if n, err := st.SweepPlaySessions(ctx); err != nil || n != want {
			t.Errorf("the sweep deleted %d (%v), want %d", n, err, want)
		}
	}
	sweep(1) // unseen
	sweep(0)
	ends(t, st, "ended just now", "kid-1", day, PlayEndedBySelf)
	ends(t, st, "ran out unseen 5 hours ago", "parent-1", recent, PlayEndedByTimeout)
	playExec(t, st, `UPDATE play_sessions SET ended_at = ended_at - interval '23 hours 59 minutes' WHERE id = $1`, day)
	sweep(0)
	playExec(t, st, `UPDATE play_sessions SET ended_at = ended_at - interval '2 minutes' WHERE id = $1`, day)
	sweep(1)
	ends(t, st, "the one that is alive", "kid-1", alive, "")
}

// The migration runs on a database with rows of everyone's, beside a
// chino-api from before that goes on writing: it adds a table and touches
// none. Run again it changes nothing.
func TestPC7TheMigrationAddsATableAndTouchesNoRow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	seedUser(t, st, "kid-1")
	playExec(t, st, `DROP TABLE play_sessions`)
	playExec(t, st, `DELETE FROM schema_migrations WHERE version >= '016'`)
	before := map[string]string{}
	snapshot := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		rows, err := st.p.Query(ctx, `SELECT table_name::text FROM information_schema.tables
			WHERE table_schema = current_schema() AND table_name NOT IN ('schema_migrations', 'play_sessions')`)
		if err != nil {
			t.Fatal(err)
		}
		var tables []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			tables = append(tables, name)
		}
		rows.Close()
		for _, name := range tables {
			var all string
			if err := st.p.QueryRow(ctx, `SELECT coalesce(string_agg(t::text, '|' ORDER BY t::text), '') FROM `+name+` t`).Scan(&all); err != nil {
				t.Fatal(err)
			}
			out[name] = all
		}
		return out
	}
	before = snapshot()

	// A transaction of the old version's is open on its rows the while.
	old, err := st.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(ctx, `UPDATE playback_progress SET position_sec = position_sec`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	after := snapshot()
	if len(before) < 10 || len(after) != len(before) {
		t.Errorf("%d tables before, %d after", len(before), len(after))
	}
	for name, rows := range before {
		if after[name] != rows {
			t.Errorf("%s: its rows changed", name)
		}
	}
	id := opened(t, st, "kid-1", PlayKindPlay, phone)
	playExec(t, st, `DELETE FROM schema_migrations WHERE version >= '016'`)
	if err := st.Migrate(ctx); err != nil {
		t.Errorf("run again: %v", err)
	}
	ends(t, st, "a session, the migration run again", "kid-1", id, "")
}

// Without a database there are no sessions: none is opened, and a pass that
// names one is of a session that ran out.
func TestPC7WithoutADatabaseThereAreNoSessions(t *testing.T) {
	var st *Store
	ctx := context.Background()
	if _, _, err := st.OpenPlaySession(ctx, "kid-1", opening(PlayKindPlay, phone)); !errors.Is(err, ErrPlayNoDatabase) {
		t.Errorf("an opening: %v", err)
	}
	if _, err := st.BeatPlaySession(ctx, "kid-1", "x", PlayBeat{}); !errors.Is(err, ErrPlayNoDatabase) {
		t.Errorf("a beat: %v", err)
	}
	if err := st.EndPlaySession(ctx, "kid-1", "x"); !errors.Is(err, ErrPlayNoDatabase) {
		t.Errorf("an end: %v", err)
	}
	if _, err := st.SweepPlaySessions(ctx); !errors.Is(err, ErrPlayNoDatabase) {
		t.Errorf("a sweep: %v", err)
	}
	if end, err := st.PlaySessionEnd(ctx, "kid-1", "x"); err != nil || end == nil || end.By != PlayEndedByTimeout {
		t.Errorf("a look: %+v, %v", end, err)
	}
}
