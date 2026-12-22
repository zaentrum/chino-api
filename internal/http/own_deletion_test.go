package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The tests of a person's own deletion that was begun and not ended (#64),
// against Postgres (CHINO_API_TEST_DATABASE_URL).

// sqlIn runs sql on the test's schema, past the store.
func sqlIn(t *testing.T, dsn, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// commitsFail has every commit of a deletion fail in the database, as the
// commit itself and no statement before it, until the function it answers is
// called.
func commitsFail(t *testing.T, dsn string) (mend func()) {
	t.Helper()
	sqlIn(t, dsn, `
		CREATE FUNCTION no_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no commit'; END $$;
		CREATE CONSTRAINT TRIGGER no_commit AFTER INSERT OR UPDATE ON deleted_accounts
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION no_commit();`)
	return func() { t.Helper(); sqlIn(t, dsn, `DROP TRIGGER no_commit ON deleted_accounts`) }
}

// countIn is the number sql answers on the test's schema.
func countIn(t *testing.T, dsn, sql string, args ...any) int {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var n int
	if err := c.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// rowsKept is how many positions and likes are kept of sub, and deletionsKept
// how many own deletions.
func rowsKept(t *testing.T, dsn, sub string) int {
	t.Helper()
	return countIn(t, dsn, `SELECT (SELECT count(*) FROM playback_progress WHERE user_id = $1) + (SELECT count(*) FROM likes WHERE user_id = $1)`, sub)
}

func deletionsKept(t *testing.T, dsn, sub string) int {
	t.Helper()
	return countIn(t, dsn, `SELECT count(*) FROM own_deletions WHERE user_id = $1`, sub)
}

// person64 gives sub two rows: a position and a like.
func person64(t *testing.T, st *store.Store, sub string) {
	t.Helper()
	ctx := context.Background()
	if err := st.SaveProgress(ctx, sub, []string{"m1"}, 600, 5400); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFlag(ctx, store.LikesTable, sub, "m1", true); err != nil {
		t.Fatal(err)
	}
}

// begun64 is a deletion sub's person asked for ago, free to be tried.
func begun64(t *testing.T, st *store.Store, dsn, sub string, ago time.Duration) {
	t.Helper()
	if _, _, err := st.BeginOwnDeletion(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	sqlIn(t, dsn, `UPDATE own_deletions SET begun_at = now() - make_interval(secs => $2), try_after = now() - interval '1 second' WHERE user_id = $1`, sub, ago.Seconds())
}

// accountsPortal is portal-api's GET /api/portal/accounts/{sub}: answer is
// its answer for an account, and asked the accounts it was asked about.
type accountsPortal struct {
	*httptest.Server
	mu     sync.Mutex
	asked  []string
	answer func(sub string) (int, string)
}

func newAccountsPortal(t *testing.T, answer func(sub string) (int, string)) *accountsPortal {
	t.Helper()
	p := &accountsPortal{answer: answer}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub, ok := strings.CutPrefix(r.URL.Path, "/api/portal/accounts/")
		if !ok || r.Method != http.MethodGet || r.Header.Get(portal.DeletionHeader) != deletionToken || r.Header.Get("Authorization") != "" {
			t.Errorf("portal-api was asked %s %s with %v", r.Method, r.URL, r.Header)
		}
		p.mu.Lock()
		p.asked = append(p.asked, sub)
		p.mu.Unlock()
		code, body := p.answer(sub)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *accountsPortal) end(st *store.Store) {
	endOwnDeletions(context.Background(), st, portal.New(p.URL), deletionToken)
}

func (p *accountsPortal) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.asked
	p.asked = nil
	return out
}

func gone64(sub string) (int, string) {
	return http.StatusOK, fmt.Sprintf(`{"account":%q,"state":"gone"}`, sub)
}

func there64(sub string) (int, string) {
	return http.StatusOK, fmt.Sprintf(`{"account":%q,"state":"there"}`, sub)
}

// #64: the commit fails after portal-api deleted the account. The person is
// told that their account is deleted, which it is, and that the data follows;
// not to sign in again, which they cannot. The rows go later by themselves,
// with what a device still signed in wrote meanwhile, from a chino-api started
// anew too; and after them a write is refused.
func Test64ACommitThatFailsOnceTheAccountIsGone(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := deletionRouter(t, is, newFakePortal(t).URL, st)
	person := bearerWith(t, is, "own-commit-fails", nil)
	if w := send(h, http.MethodPost, "/api/v1/items/m1/progress", person, `{"position_sec":600,"duration_sec":5400}`); w.Code != http.StatusNoContent {
		t.Fatalf("before the deletion: %d %s", w.Code, w.Body)
	}
	mend := commitsFail(t, dsn)
	w := do(h, http.MethodDelete, "/api/v1/me", person)
	if strings.Contains(strings.ToLower(w.Body.String()), "sign in") {
		t.Errorf("the person is told to sign in to an account that is gone: %s", w.Body)
	}
	if got := answer(t, w); w.Code != http.StatusOK || got["account"] != "deleted" || got["data"] != "pending" {
		t.Errorf("%d %s, want 200, account deleted, data pending", w.Code, w.Body)
	}
	if w := send(h, http.MethodPut, "/api/v1/me/likes/m2", person, ``); w.Code != http.StatusNoContent {
		t.Fatalf("a write before the rows go: %d %s", w.Code, w.Body)
	}
	if n := rowsKept(t, dsn, "own-commit-fails"); n != 2 {
		t.Fatalf("%d rows after the commit that failed, want 2", n)
	}

	pa := newAccountsPortal(t, gone64)
	again, err := store.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	// Held for the request that began it; then a try whose commit fails too.
	pa.end(again)
	if asked := pa.take(); len(asked) != 0 {
		t.Errorf("asked about %v while the request may still run", asked)
	}
	due := func() {
		sqlIn(t, dsn, `UPDATE own_deletions SET try_after = now() - interval '1 second'`)
	}
	due()
	pa.end(again)
	if n := rowsKept(t, dsn, "own-commit-fails"); n != 2 || deletionsKept(t, dsn, "own-commit-fails") != 1 {
		t.Errorf("a later try whose commit fails: %d rows, %d deletions kept", n, deletionsKept(t, dsn, "own-commit-fails"))
	}
	mend()
	due()
	pa.end(again)
	if n := rowsKept(t, dsn, "own-commit-fails"); n != 0 {
		t.Errorf("%d rows of the deleted account stay", n)
	}
	if n := deletionsKept(t, dsn, "own-commit-fails"); n != 0 {
		t.Errorf("the deletion is still kept once it is done")
	}
	if w := send(h, http.MethodPut, "/api/v1/me/likes/m3", person, ``); w.Code != http.StatusUnauthorized || w.Body.String() != accountDeletedAnswer {
		t.Errorf("a write after the rows went: %d %s, want 401 account_deleted", w.Code, w.Body)
	}
}

// #64: chino-api stops while portal-api is asked, so that nothing but the
// deletion begun is left of the request. Only an answer that names the
// account and says gone takes its rows, however old the deletion is, as one a
// restored backup brings back; an account still there stays with its rows,
// and its deletion is forgotten once it has surely ended.
func Test64OnlyAnAccountThatIsGoneLosesItsRows(t *testing.T) {
	st, dsn := testStoreAt(t)
	const old = 30 * 24 * time.Hour
	says := func(code int, body string) func(string) (int, string) {
		return func(string) (int, string) { return code, body }
	}
	for i, c := range []struct {
		name            string
		answer          func(string) (int, string)
		ago             time.Duration
		rows, deletions int
	}{
		{"gone", gone64, 3 * time.Minute, 0, 0},
		{"gone, from a restored backup", gone64, old, 0, 0},
		{"there, the deletion may still run", there64, 3 * time.Minute, 2, 1},
		{"there, the deletion has ended", there64, store.OwnDeletionEnds + time.Minute, 2, 0},
		{"there, from a restored backup", there64, old, 2, 0},
		{"a portal-api without the route", says(http.StatusNotFound, "404 page not found"), old, 2, 1},
		{"a 404 that says gone", says(http.StatusNotFound, `{"account":"gone","state":"gone"}`), old, 2, 1},
		{"gone, of no account", says(http.StatusOK, `{"state":"gone"}`), old, 2, 1},
		{"gone, of another account", says(http.StatusOK, `{"account":"someone-else","state":"gone"}`), old, 2, 1},
		{"an empty object", says(http.StatusOK, `{}`), old, 2, 1},
		{"a page", says(http.StatusOK, `<html>gone</html>`), old, 2, 1},
		{"the token refused", says(http.StatusForbidden, "forbidden"), old, 2, 1},
		{"no identity provider", says(http.StatusServiceUnavailable, "not now"), old, 2, 1},
		{"no answer about this account", says(http.StatusBadGateway, "not this one"), old, 2, 1},
	} {
		sub := fmt.Sprintf("own-later-%d", i)
		person64(t, st, sub)
		begun64(t, st, dsn, sub, c.ago)
		pa := newAccountsPortal(t, c.answer)
		pa.end(st)
		if asked := pa.take(); len(asked) != 1 || asked[0] != sub {
			t.Errorf("%s: asked about %v, want it once", c.name, asked)
		}
		if rows, deletions := rowsKept(t, dsn, sub), deletionsKept(t, dsn, sub); rows != c.rows || deletions != c.deletions {
			t.Errorf("%s: %d rows and %d deletions kept, want %d and %d", c.name, rows, deletions, c.rows, c.deletions)
		}
	}
	// No answer at all.
	person64(t, st, "own-later-none")
	begun64(t, st, dsn, "own-later-none", old)
	pa := newAccountsPortal(t, gone64)
	pa.Close()
	pa.end(st)
	if rows, deletions := rowsKept(t, dsn, "own-later-none"), deletionsKept(t, dsn, "own-later-none"); rows != 2 || deletions != 1 {
		t.Errorf("no answer: %d rows and %d deletions kept, want 2 and 1", rows, deletions)
	}
}

// #64: a deletion portal-api refuses is not kept; one it does not answer is,
// for a later look, and so is one refused where an ask before it had no
// answer. The rows stay each time.
func Test64WhatARefusedOrUnansweredDeletionLeaves(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var answers []int
	pa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(answers[0])
		answers = answers[1:]
	}))
	t.Cleanup(pa.Close)
	h := deletionRouter(t, is, pa.URL, st)
	for i, c := range []struct {
		name      string
		answers   []int
		before    bool
		code      int
		deletions int
	}{
		{"refused", []int{409}, false, http.StatusConflict, 0},
		{"not answered", []int{500, 503}, false, http.StatusBadGateway, 1},
		{"not answered, then refused", []int{500, 409}, false, http.StatusConflict, 1},
		{"refused after a deletion not answered", []int{409}, true, http.StatusConflict, 1},
	} {
		sub := fmt.Sprintf("own-refused-%d", i)
		person64(t, st, sub)
		if c.before {
			begun64(t, st, dsn, sub, time.Minute)
		}
		answers = c.answers
		if w := do(h, http.MethodDelete, "/api/v1/me", bearerWith(t, is, sub, nil)); w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.code)
		}
		if rows, deletions := rowsKept(t, dsn, sub), deletionsKept(t, dsn, sub); rows != 2 || deletions != c.deletions {
			t.Errorf("%s: %d rows and %d deletions kept, want 2 and %d", c.name, rows, deletions, c.deletions)
		}
	}
}

// #64: an account portal-api cannot tell about holds up no other, in the same
// run or a later one; a portal-api that answers nobody is asked once a run.
func Test64OneAccountHoldsUpNoOther(t *testing.T) {
	st, dsn := testStoreAt(t)
	for _, sub := range []string{"own-a", "own-b", "own-c"} {
		person64(t, st, sub)
		begun64(t, st, dsn, sub, 5*time.Minute)
	}
	sqlIn(t, dsn, `UPDATE own_deletions SET try_after = now() - interval '1 hour' WHERE user_id = 'own-a'`)
	status := http.StatusServiceUnavailable
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "own-a" {
			return status, "not this one"
		}
		return gone64(sub)
	})
	pa.end(st)
	if asked := pa.take(); len(asked) != 1 {
		t.Errorf("after a 503 asked on: %v", asked)
	}
	// The next run starts with the others: the one that failed waits.
	pa.end(st)
	if asked := pa.take(); len(asked) != 2 || rowsKept(t, dsn, "own-b")+rowsKept(t, dsn, "own-c") != 0 {
		t.Errorf("the next run asked about %v; the others' rows went: %v", asked, rowsKept(t, dsn, "own-b")+rowsKept(t, dsn, "own-c") == 0)
	}
	// A failure of the one account's: the same run goes on.
	for _, sub := range []string{"own-d", "own-e"} {
		person64(t, st, sub)
		begun64(t, st, dsn, sub, 5*time.Minute)
	}
	sqlIn(t, dsn, `UPDATE own_deletions SET try_after = now() - interval '1 hour' WHERE user_id = 'own-a'`)
	status = http.StatusBadGateway
	pa.end(st)
	if asked := pa.take(); len(asked) != 3 || asked[0] != "own-a" || rowsKept(t, dsn, "own-d")+rowsKept(t, dsn, "own-e") != 0 {
		t.Errorf("after a 502 of one account asked about %v, want it and the two others, whose rows go", asked)
	}
	if rowsKept(t, dsn, "own-a") != 2 || deletionsKept(t, dsn, "own-a") != 1 {
		t.Error("the account portal-api could not tell about lost something")
	}
}

// #64: two replicas on one database ask about each account once.
func Test64TwoReplicasTakeEachDeletionOnce(t *testing.T) {
	st, dsn := testStoreAt(t)
	other, err := store.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	const accounts = 3 // odd: one replica looks for another while the last is the other's
	for i := range accounts {
		sub := fmt.Sprintf("own-two-%d", i)
		person64(t, st, sub)
		begun64(t, st, dsn, sub, 5*time.Minute)
	}
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		time.Sleep(100 * time.Millisecond)
		return gone64(sub)
	})
	var both sync.WaitGroup
	for _, replica := range []*store.Store{st, other} {
		both.Add(1)
		go func() { defer both.Done(); pa.end(replica) }()
	}
	both.Wait()
	times := map[string]int{}
	for _, sub := range pa.take() {
		times[sub]++
	}
	for i := range accounts {
		sub := fmt.Sprintf("own-two-%d", i)
		if times[sub] != 1 || rowsKept(t, dsn, sub) != 0 || deletionsKept(t, dsn, sub) != 0 {
			t.Errorf("%s: asked about %d times, %d rows and %d deletions kept", sub, times[sub], rowsKept(t, dsn, sub), deletionsKept(t, dsn, sub))
		}
	}
}

// #64: a 404 that does not say the account is gone, as a server in front of
// portal-api answers one, takes no rows.
func Test64ABare404IsNoGoneAccount(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := deletionRouter(t, is, fp.URL, st)
	person := bearerWith(t, is, "own-bare-404", nil)
	if w := send(h, http.MethodPost, "/api/v1/items/m1/progress", person, `{"position_sec":600,"duration_sec":5400}`); w.Code != http.StatusNoContent {
		t.Fatalf("before the deletion: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{"", "404 page not found", `{"error":"not found"}`} {
		fp.mu.Lock()
		fp.status, fp.body = http.StatusNotFound, body
		fp.mu.Unlock()
		if w := do(h, http.MethodDelete, "/api/v1/me", person); w.Code != http.StatusBadGateway {
			t.Errorf("a 404 of %q: %d %s, want 502", body, w.Code, w.Body)
		}
	}
	if pos, err := st.GetProgress(context.Background(), "own-bare-404", "m1"); err != nil || pos != 600 {
		t.Errorf("position %d, %v; want 600 kept", pos, err)
	}
}

// #64: no transaction is open while portal-api is asked: what a device sends
// meanwhile is written at once, and stays where the deletion is refused.
func Test64AWriteWhilePortalAPIIsAsked(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := deletionRouter(t, is, fp.URL, st)
	person := bearerWith(t, is, "own-meanwhile", nil)
	var during *httptest.ResponseRecorder
	fp.status, fp.body = http.StatusConflict, "You are the last admin: make someone else an admin first."
	fp.hook = func() {
		during = send(h, http.MethodPost, "/api/v1/items/m1/progress", person, `{"position_sec":600,"duration_sec":5400}`)
	}
	if w := do(h, http.MethodDelete, "/api/v1/me", person); w.Code != http.StatusConflict {
		t.Fatalf("refused: %d %s", w.Code, w.Body)
	}
	if during == nil || during.Code != http.StatusNoContent {
		t.Fatalf("a write while portal-api is asked: %+v, want 204", during)
	}
	if pos, err := st.GetProgress(context.Background(), "own-meanwhile", "m1"); err != nil || pos != 600 {
		t.Errorf("position %d, %v; want 600 kept", pos, err)
	}
	// Not refused, the same write goes with the rest.
	fp.mu.Lock()
	fp.status, fp.body = http.StatusNoContent, ""
	fp.mu.Unlock()
	if w := do(h, http.MethodDelete, "/api/v1/me", person); w.Code != http.StatusOK {
		t.Fatalf("deleted: %d %s", w.Code, w.Body)
	}
	if during.Code != http.StatusNoContent {
		t.Errorf("a write while the account is deleted: %d %s, want 204", during.Code, during.Body)
	}
	if pos, err := st.GetProgress(context.Background(), "own-meanwhile", "m1"); err != nil || pos != 0 {
		t.Errorf("position %d, %v; want none", pos, err)
	}
}
