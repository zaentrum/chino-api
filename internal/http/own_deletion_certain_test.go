package http

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/config"
)

// The hard cases of a person's own deletion (#64), against Postgres
// (CHINO_API_TEST_DATABASE_URL).

// #64: portal-api says 204 of an account it deleted. A 200, or another 2xx,
// is of something in front of it, whatever it says: the account may be there,
// so its rows stay, and the deletion is looked at later.
func Test64Only204IsADeletedAccount(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := deletionRouter(t, is, fp.URL, st)
	person64(t, st, "own-2xx")
	for _, c := range []struct {
		code int
		body string
	}{
		{http.StatusOK, "<html>maintenance</html>"}, {http.StatusOK, ""}, {http.StatusOK, `{"account":"gone"}`},
		{http.StatusCreated, ""}, {http.StatusAccepted, ""}, {http.StatusPartialContent, ""},
	} {
		fp.mu.Lock()
		fp.status, fp.body = c.code, c.body
		fp.mu.Unlock()
		w := do(h, http.MethodDelete, "/api/v1/me", bearerWith(t, is, "own-2xx", nil))
		if w.Code != http.StatusBadGateway || answer(t, w)["error"] != "account_not_deleted" {
			t.Errorf("a %d of %q: %d %s, want 502 account_not_deleted", c.code, c.body, w.Code, w.Body)
		}
		if rows, kept := rowsKept(t, dsn, "own-2xx"), deletionsKept(t, dsn, "own-2xx"); rows != 2 || kept != 1 {
			t.Fatalf("a %d of %q: %d rows and %d deletions kept, want 2 and 1", c.code, c.body, rows, kept)
		}
	}
}

// #64: a chino-api that lost its token or portal-api's address ends no
// deletion any more. It says so at its start where some are kept, and is
// silent where none is.
func Test64DeletionsNobodyEndsAreSaid(t *testing.T) {
	st, dsn := testStoreAt(t)
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	noToken := config.Config{PortalBaseURL: "http://portal-api.invalid"}
	EndOwnDeletions(context.Background(), noToken, st)
	if logged.Len() != 0 {
		t.Errorf("none kept: %s", logged.String())
	}
	for _, sub := range []string{"own-lost-1", "own-lost-2"} {
		person64(t, st, sub)
		begun64(t, st, dsn, sub, 24*time.Hour)
	}
	for name, cfg := range map[string]config.Config{"no token": noToken, "no address": {AccountDeletionToken: deletionToken}} {
		logged.Reset()
		EndOwnDeletions(context.Background(), cfg, st)
		if s := logged.String(); strings.Count(s, "level=WARN") != 1 || !strings.Contains(s, "deletions=2") || strings.Contains(s, "own-lost") {
			t.Errorf("%s: %q, want one warning with the number", name, s)
		}
	}
	if rowsKept(t, dsn, "own-lost-1") != 2 || deletionsKept(t, dsn, "own-lost-1") != 1 {
		t.Error("what is kept changed")
	}
}

// #64: a deletion begun while the database's clock was ahead is tried now, not
// once that time has come, and is as old as its first try.
func Test64ADeletionFromAClockAhead(t *testing.T) {
	st, dsn := testStoreAt(t)
	ahead := func(sub string) {
		person64(t, st, sub)
		if _, _, err := st.BeginOwnDeletion(context.Background(), sub); err != nil {
			t.Fatal(err)
		}
		sqlIn(t, dsn, `UPDATE own_deletions SET begun_at = begun_at + interval '1 year', try_after = try_after + interval '1 year' WHERE user_id = $1`, sub)
	}
	ahead("own-ahead-gone")
	pa := newAccountsPortal(t, gone64)
	pa.end(st)
	if asked := pa.take(); len(asked) != 1 || rowsKept(t, dsn, "own-ahead-gone") != 0 {
		t.Errorf("gone: asked about %v, %d rows stay", asked, rowsKept(t, dsn, "own-ahead-gone"))
	}

	ahead("own-ahead-there")
	pa = newAccountsPortal(t, there64)
	pa.end(st)
	if n := countIn(t, dsn, `SELECT count(*) FROM own_deletions WHERE begun_at <= now() AND try_after <= now() + interval '2 minutes'`); n != 1 {
		t.Errorf("there: the deletion still has the time of the clock ahead")
	}
	sqlIn(t, dsn, `UPDATE own_deletions SET begun_at = begun_at - interval '11 minutes', try_after = now()`)
	pa.end(st)
	if rows, kept := rowsKept(t, dsn, "own-ahead-there"), deletionsKept(t, dsn, "own-ahead-there"); rows != 2 || kept != 0 {
		t.Errorf("there, once it has ended: %d rows and %d deletions kept, want 2 and 0", rows, kept)
	}

	// The longest wait a try leaves is no clock ahead.
	begun64(t, st, dsn, "own-waits", 48*time.Hour)
	pa = newAccountsPortal(t, func(string) (int, string) { return http.StatusBadGateway, "" })
	pa.end(st)
	pa.end(st)
	if asked := pa.take(); len(asked) != 1 {
		t.Errorf("one that waits an hour was asked about %d times", len(asked))
	}
}

// #64: the person asks again while a later try waits for its answer: that
// answer, there, ends nothing of the later request's.
func Test64AskedAgainDuringALaterTry(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "own-again")
	begun64(t, st, dsn, "own-again", time.Hour)
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if _, _, err := st.BeginOwnDeletion(context.Background(), sub); err != nil {
			t.Error(err)
		}
		return there64(sub)
	})
	pa.end(st)
	if rowsKept(t, dsn, "own-again") != 2 || deletionsKept(t, dsn, "own-again") != 1 ||
		countIn(t, dsn, `SELECT count(*) FROM own_deletions WHERE try_after > now() + interval '100 seconds'`) != 1 {
		t.Error("the later request's deletion was ended, or its hold changed")
	}
}
