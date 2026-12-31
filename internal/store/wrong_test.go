package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// wrongRow is a title's row and how many words of it are kept.
type wrongRow struct {
	Seq, Sent int64
	Words     int
}

func wrongRowOf(t *testing.T, st *Store, item string) (r wrongRow) {
	t.Helper()
	err := st.p.QueryRow(context.Background(), `SELECT COALESCE(max(seq), 0), COALESCE(max(sent), 0),
		(SELECT count(*) FROM wrong_words WHERE item_id = $1) FROM wrong_titles WHERE item_id = $1`, item).Scan(&r.Seq, &r.Sent, &r.Words)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func execWrong(t *testing.T, st *Store, sql string, args ...any) {
	t.Helper()
	if _, err := st.p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// nextWrong is the next number due, which there has to be.
func nextWrong(t *testing.T, st *Store) WrongNumber {
	t.Helper()
	n, due, err := st.NextWrong(context.Background())
	if err != nil || !due {
		t.Fatalf("a number due: %v, %v", due, err)
	}
	return n
}

func noneDue(t *testing.T, st *Store, when string) {
	t.Helper()
	if n, due, err := st.NextWrong(context.Background()); err != nil || due {
		t.Errorf("%s a number is due: %+v, %v", when, n, err)
	}
}

func okWrong(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// 6.C32: each change makes a later number of the whole title, one said again
// none; what the catalog has taken is not due, and a number changed meanwhile
// stays so.
func Test6C32EachChangeIsALaterNumber(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	m := WrongMatch{Revision: 1}
	okWrong(t, st.SayWrong(ctx, "one", "film", m))
	okWrong(t, st.SayWrong(ctx, "two", "film", m))
	select {
	case <-st.WrongChanged():
	default:
		t.Error("nobody is told of the change")
	}
	first := nextWrong(t, st)
	if first.ItemID != "film" || first.Count != 2 || !first.Match.Same(m) {
		t.Errorf("the number: %+v, want 2", first)
	}
	noneDue(t, st, "while one is told")

	seq := wrongRowOf(t, st, "film").Seq
	okWrong(t, st.SayWrong(ctx, "one", "film", m))
	if got := wrongRowOf(t, st, "film").Seq; got != seq {
		t.Errorf("said again: seq %d, want %d", got, seq)
	}
	okWrong(t, st.TakeBackWrong(ctx, "one", "film"))
	okWrong(t, st.WrongTaken(ctx, first)) // of before the change
	second := nextWrong(t, st)
	if second.Count != 1 || second.Seq <= first.Seq {
		t.Errorf("after one was taken back: %+v, was %+v", second, first)
	}
	okWrong(t, st.WrongTaken(ctx, second))
	noneDue(t, st, "once taken")

	okWrong(t, st.TakeBackWrong(ctx, "nobody", "film"))
	noneDue(t, st, "where nobody's word was taken back")

	okWrong(t, st.TakeBackWrong(ctx, "two", "film"))
	last := nextWrong(t, st)
	if last.Count != 0 {
		t.Errorf("nobody says it: %+v", last)
	}
	okWrong(t, st.WrongTaken(ctx, last))
	if r := wrongRowOf(t, st, "film"); r != (wrongRow{}) {
		t.Errorf("a title nobody has a word of is kept: %+v", r)
	}
}

// 6.C32: with another match or an answer the words end and the number is of
// those said since; 30 days after the answer, or after the match was learned of,
// they are deleted, and one that stands never.
func Test6C32AnAnswerEndsTheWords(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	day := 24 * time.Hour
	at := func(d time.Duration) *time.Time { v := time.Now().Add(d).UTC().Truncate(time.Microsecond); return &v }
	for _, item := range []string{"answered", "anew", "stands", "long ago"} {
		okWrong(t, st.SayWrong(ctx, "one", item, WrongMatch{Revision: 1}))
	}
	answers := map[string]WrongMatch{"answered": {Revision: 1, At: at(-29 * day)}, "anew": {Revision: 2}, "stands": {Revision: 1},
		"long ago": {Revision: 1, At: at(-31 * day)}}
	for range 8 {
		n, due, err := st.NextWrong(ctx)
		okWrong(t, err)
		if !due {
			break
		}
		if now := answers[n.ItemID]; now.Same(n.Match) {
			if want := map[bool]int{true: 1}[n.ItemID == "stands"]; n.Count != want {
				t.Errorf("%s: %d say it, want %d", n.ItemID, n.Count, want)
			}
			okWrong(t, st.WrongTaken(ctx, n))
		} else {
			okWrong(t, st.WrongMatchChanged(ctx, n, now))
		}
	}
	noneDue(t, st, "after the answers")
	kept := func() map[string]bool {
		words, err := st.WrongWords(ctx, "one", []string{"answered", "anew", "stands", "long ago"})
		okWrong(t, err)
		out := map[string]bool{}
		for item := range words {
			out[item] = true
		}
		return out
	}
	okWrong(t, st.SweepWrong(ctx))
	if got := fmt.Sprint(kept()); got != "map[anew:true answered:true stands:true]" {
		t.Errorf("at once: %s", got)
	}
	execWrong(t, st, `UPDATE wrong_words SET ended_at = ended_at - interval '2 days', said_at = said_at - interval '1 year'`)
	okWrong(t, st.SweepWrong(ctx))
	if got := fmt.Sprint(kept()); got != "map[anew:true stands:true]" {
		t.Errorf("two days on: %s", got)
	}
	execWrong(t, st, `UPDATE wrong_words SET ended_at = ended_at - interval '28 days 1 minute'`)
	okWrong(t, st.SweepWrong(ctx))
	if got := fmt.Sprint(kept()); got != "map[stands:true]" {
		t.Errorf("30 days on: %s", got)
	}

	// Said again of the new match, it stands again.
	okWrong(t, st.SayWrong(ctx, "one", "anew", WrongMatch{Revision: 2}))
	if n := nextWrong(t, st); n.Count > 1 {
		t.Errorf("%+v", n)
	}
}

// 6.C32: a word that ended and is said again of the match there is now stands
// again, and no sweep takes it; so does one whose match comes back.
func Test6C32AWordSaidAgainStandsAgain(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	was, now := WrongMatch{Of: "film", Revision: 1}, WrongMatch{Of: "film", Revision: 2}
	open := func() (n int) {
		t.Helper()
		okWrong(t, st.p.QueryRow(ctx, `SELECT count(*) FROM wrong_words WHERE ended_at IS NULL`).Scan(&n))
		return n
	}
	for _, who := range []string{"again", "silent"} {
		okWrong(t, st.SayWrong(ctx, who, "film", was))
	}
	okWrong(t, st.WrongMatchChanged(ctx, nextWrong(t, st), now))
	if n := open(); n != 0 {
		t.Fatalf("%d words stand of another match", n)
	}
	execWrong(t, st, `UPDATE wrong_words SET ended_at = now() - interval '40 days'`)
	okWrong(t, st.SayWrong(ctx, "again", "film", now))
	if n := open(); n != 1 {
		t.Errorf("said again %d words stand, want 1", n)
	}
	okWrong(t, st.SweepWrong(ctx))
	if words, err := st.WrongWords(ctx, "again", []string{"film"}); err != nil || !words["film"].Same(now) {
		t.Errorf("after the sweep the word is %+v, %v", words, err)
	}
	if words, err := st.WrongWords(ctx, "silent", []string{"film"}); err != nil || len(words) != 0 {
		t.Errorf("the other's is kept: %+v, %v", words, err)
	}
	okWrong(t, st.WrongMatchChanged(ctx, nextWrong(t, st), was))
	okWrong(t, st.WrongMatchChanged(ctx, nextWrong(t, st), now))
	if n := open(); n != 1 {
		t.Errorf("its match came back, and %d words stand, want 1", n)
	}
}

// 6.C32: a match of the same revision and answer is another one where it is
// another series': the word of before ends and is not counted.
func Test6C32AnotherSeriesMatchIsAnother(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	was, now := WrongMatch{Of: "show", Revision: 1}, WrongMatch{Of: "another", Revision: 1}
	okWrong(t, st.SayWrong(ctx, "one", "ep", was))
	okWrong(t, st.WrongMatchChanged(ctx, nextWrong(t, st), now))
	n := nextWrong(t, st)
	if n.Count != 0 || !n.Match.Same(now) {
		t.Errorf("of the other series' match: %+v", n)
	}
	okWrong(t, st.SayWrong(ctx, "one", "ep", now))
	if n = nextWrong(t, st); n.Count != 1 || !n.Match.Same(now) {
		t.Errorf("said again: %+v", n)
	}
}

// 6.C32: a deletion that is committed has the catalog told at once.
func Test6C32ADeletionIsToldAtOnce(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	okWrong(t, st.SayWrong(ctx, "one", "film", WrongMatch{}))
	<-st.WrongChanged()
	d, err := st.DeleteUserData(ctx, "one")
	okWrong(t, err)
	okWrong(t, d.Commit(ctx))
	select {
	case <-st.WrongChanged():
	default:
		t.Error("nobody is told of the deletion")
	}
}

// 6.C32: the catalog's later number, of before this database's, is passed; one
// that no title comes to is not, and leaves the title's own due later; a title it
// has not takes its words along.
func Test6C32WhatTheCatalogRefuses(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	okWrong(t, st.SayWrong(ctx, "one", "film", WrongMatch{Revision: 1}))
	n := nextWrong(t, st)
	okWrong(t, st.WrongOlder(ctx, n, 50))
	if n = nextWrong(t, st); n.Seq != 51 || n.Count != 1 {
		t.Errorf("after the catalog's 50: %+v", n)
	}
	okWrong(t, st.WrongOlder(ctx, n, 7))
	if got := wrongRowOf(t, st, "film").Seq; got != 51 {
		t.Errorf("an earlier one put it to %d", got)
	}
	for _, seq := range []int64{wrongSeqMost + 1, 1 << 53, math.MaxInt64} {
		okWrong(t, st.WrongOlder(ctx, n, seq))
		if got := wrongRowOf(t, st, "film").Seq; got != 51 {
			t.Errorf("%d put it to %d", seq, got)
		}
		noneDue(t, st, "after a number no title comes to")
	}
	okWrong(t, st.WrongTitleGone(ctx, WrongNumber{ItemID: "film", Seq: n.Seq - 1}))
	if r := wrongRowOf(t, st, "film"); r.Words != 1 {
		t.Errorf("an answer to an earlier number deleted the words: %+v", r)
	}
	okWrong(t, st.WrongTitleGone(ctx, n))
	if r := wrongRowOf(t, st, "film"); r != (wrongRow{}) {
		t.Errorf("the title is gone, and %+v is kept", r)
	}
}

// 6.C32: 20 presses in 10 minutes, a word taken back among them and whichever
// the titles; the 21st is refused and does not count, and 10 minutes later the
// times are gone.
func Test6C32TwentyPressesInTenMinutes(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	for i := range WrongPresses {
		if i%2 == 0 {
			okWrong(t, st.SayWrong(ctx, "one", fmt.Sprint("film", i), WrongMatch{}))
		} else {
			okWrong(t, st.TakeBackWrong(ctx, "one", "film0"))
		}
	}
	var often *TooManyWrong
	for _, err := range []error{st.SayWrong(ctx, "one", "more", WrongMatch{}), st.TakeBackWrong(ctx, "one", "film2")} {
		if !errors.As(err, &often) || often.RetryAfter <= 9*time.Minute || often.RetryAfter > WrongPressesIn {
			t.Errorf("the 21st: %v, %+v", err, often)
		}
	}
	if wrongRowOf(t, st, "more").Words != 0 || wrongRowOf(t, st, "film2").Words != 1 {
		t.Error("a refused press changed something")
	}
	okWrong(t, st.SayWrong(ctx, "two", "more", WrongMatch{}))

	execWrong(t, st, `UPDATE wrong_presses SET at = array(SELECT p - interval '9 minutes' FROM unnest(at) p) WHERE user_id = 'one'`)
	if err := st.SayWrong(ctx, "one", "more", WrongMatch{}); !errors.As(err, &often) || often.RetryAfter > time.Minute {
		t.Errorf("9 minutes on: %v", err)
	}
	execWrong(t, st, `UPDATE wrong_presses SET at = array(SELECT p - interval '61 seconds' FROM unnest(at) p) WHERE user_id = 'one'`)
	okWrong(t, st.SayWrong(ctx, "one", "more", WrongMatch{}))
	times := func(user string) (n int) {
		okWrong(t, st.p.QueryRow(ctx, `SELECT COALESCE(sum(cardinality(at)), 0) FROM wrong_presses WHERE user_id = $1`, user).Scan(&n))
		return n
	}
	if n := times("one"); n != 1 {
		t.Errorf("%d times kept past their 10 minutes, want the last alone", n)
	}
	// Also of who presses no more.
	execWrong(t, st, `UPDATE wrong_presses SET at = at || ARRAY[now() - interval '11 minutes'] WHERE user_id = 'one'`)
	execWrong(t, st, `UPDATE wrong_presses SET at = ARRAY[now() - interval '11 minutes'] WHERE user_id = 'two'`)
	okWrong(t, st.SweepWrong(ctx))
	if one, two := times("one"), times("two"); one != 1 || two != 0 {
		t.Errorf("after the sweep %d and %d times, want 1 and 0", one, two)
	}
}

// 6.C32: an account's words go with it by every way, and the catalog gets the
// lower number: its own deletion, an admin's, and one an earlier chino-api makes
// beside this one, which knows no such table.
func Test6C32AnAccountsWordsGoWithIt(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	commit := func(d *Deletion, err error) error {
		if err != nil {
			return err
		}
		return d.Commit(ctx)
	}
	for way, gone := range map[string]func(user string) error{
		"its own":  func(u string) error { return commit(st.DeleteUserData(ctx, u)) },
		"an admin": func(u string) error { return commit(st.DeleteUserDataBeforeAccount(ctx, u)) },
		"an earlier chino-api": func(u string) error {
			return pgx.BeginFunc(ctx, st.p, func(tx pgx.Tx) error { return markDeleted(ctx, tx, u, "x") })
		},
	} {
		okWrong(t, st.SayWrong(ctx, "stays", way, WrongMatch{}))
		okWrong(t, st.SayWrong(ctx, way, way, WrongMatch{}))
		okWrong(t, st.WrongTaken(ctx, nextWrong(t, st)))
		okWrong(t, gone(way))
		if n := nextWrong(t, st); n.ItemID != way || n.Count != 1 {
			t.Errorf("%s: the catalog is told %+v, want 1", way, n)
		} else {
			okWrong(t, st.WrongTaken(ctx, n))
		}
		var rows int
		okWrong(t, st.p.QueryRow(ctx, `SELECT (SELECT count(*) FROM wrong_words WHERE user_id = $1) +
			(SELECT count(*) FROM wrong_presses WHERE user_id = $1)`, way).Scan(&rows))
		if rows != 0 {
			t.Errorf("%s: %d rows of the account stay", way, rows)
		}
		if err := st.SayWrong(ctx, way, way, WrongMatch{}); !errors.Is(err, ErrAccountDeleted) {
			t.Errorf("%s: a word after it: %v", way, err)
		}
	}
	d, err := st.DeleteUserData(ctx, "stays")
	okWrong(t, err)
	okWrong(t, d.Rollback(ctx))
	noneDue(t, st, "after a deletion that was taken back")
}

// 6.C32: words said and taken back, numbers told, accounts deleted and old rows
// swept all at once wait for none of the others for good, and the last number is
// how many say it.
func Test6C32ManyAtOnce(t *testing.T) {
	st, ctx := testStoreSized(t, 12), context.Background()
	films := []string{"a", "b", "c"}
	var wg sync.WaitGroup
	fail := func(what string, err error) {
		if err != nil && !errors.Is(err, ErrAccountDeleted) && !errors.Is(err, ErrAccountBusy) {
			t.Errorf("%s: %v", what, err)
		}
	}
	for u := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user := fmt.Sprint("user", u)
			for i := range 18 {
				film := films[(u*7+i*5)%3]
				if (u+i)%4 == 3 {
					fail("taken back", st.TakeBackWrong(ctx, user, film))
				} else {
					fail("said", st.SayWrong(ctx, user, film, WrongMatch{Revision: i % 2}))
				}
			}
			if u%2 == 0 {
				d, err := st.DeleteUserData(ctx, user)
				if fail("deleted", err); err == nil {
					fail("deleted", d.Commit(ctx))
				}
			}
		}()
	}
	stop := make(chan struct{})
	var tellers sync.WaitGroup
	for range 3 {
		tellers.Add(1)
		go func() {
			defer tellers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n, due, err := st.NextWrong(ctx)
				fail("next", err)
				if due {
					fail("taken", st.WrongTaken(ctx, n))
				}
				fail("sweep", st.SweepWrong(ctx))
			}
		}()
	}
	wg.Wait()
	close(stop)
	tellers.Wait()
	execWrong(t, st, `UPDATE wrong_titles SET next_at = now(), sent = seq - 1`)
	for {
		n, due, err := st.NextWrong(ctx)
		okWrong(t, err)
		if !due {
			break
		}
		var say int
		okWrong(t, st.p.QueryRow(ctx, `SELECT count(*) FROM wrong_words WHERE item_id = $1 AND revision = $2`, n.ItemID, n.Match.Revision).Scan(&say))
		if n.Count != say {
			t.Errorf("%s: told %d, %d say it", n.ItemID, n.Count, say)
		}
		okWrong(t, st.WrongTaken(ctx, n))
	}
	var orphans int
	okWrong(t, st.p.QueryRow(ctx, `SELECT count(*) FROM wrong_words w WHERE NOT EXISTS (SELECT 1 FROM wrong_titles t WHERE t.item_id = w.item_id)
		OR user_id IN (SELECT user_id FROM deleted_accounts)`).Scan(&orphans))
	if orphans != 0 {
		t.Errorf("%d words without a title's row or of a deleted account", orphans)
	}
}

// 6.C32: the hourly round tells again what the catalog took before it, a few at
// a time and each once.
func Test6C32TheHourlyRoundIsInSmallGroups(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	for i := range 5 {
		okWrong(t, st.SayWrong(ctx, "one", fmt.Sprint("film", i), WrongMatch{}))
		okWrong(t, st.WrongTaken(ctx, nextWrong(t, st)))
	}
	round, err := st.WrongClock(ctx)
	okWrong(t, err)
	told := map[string]int{}
	for _, want := range []int64{2, 2, 1, 0} {
		n, err := st.WrongAgain(ctx, round, 2)
		okWrong(t, err)
		if n != want {
			t.Errorf("a group of %d, want %d", n, want)
		}
		for range n {
			again := nextWrong(t, st)
			if again.Count != 1 {
				t.Errorf("told again: %+v", again)
			}
			told[again.ItemID]++
			okWrong(t, st.WrongTaken(ctx, again))
		}
		noneDue(t, st, "between two groups")
	}
	if len(told) != 5 {
		t.Errorf("told again: %v", told)
	}
}

// 6.C32: applied twice, over rows an earlier run left, the migration changes
// nothing.
func Test6C32TheMigrationTwice(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	okWrong(t, st.SayWrong(ctx, "one", "film", WrongMatch{}))
	before := wrongRowOf(t, st, "film")
	execWrong(t, st, `DELETE FROM schema_migrations WHERE version = '023_wrong_titles.sql'`)
	okWrong(t, st.Migrate(ctx))
	if got := wrongRowOf(t, st, "film"); got != before {
		t.Errorf("%+v, was %+v", got, before)
	}
}
