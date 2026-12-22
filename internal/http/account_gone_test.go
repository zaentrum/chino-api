package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The second step after a restore (#66): the data of one account that is gone,
// deleted. Against Postgres (CHINO_API_TEST_DATABASE_URL), with a portal-api
// that is a fake (newAccountsPortal).

func goneAccountRoute(sub string) string { return "/api/v1/admin/accounts/" + sub + "/gone" }

// everyRowBut is every row of every table of the test's schema, as text, but
// those that name but, an id no other row holds.
func everyRowBut(t *testing.T, dsn, but string) map[string][]string {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	texts := func(sql string, args ...any) []string {
		t.Helper()
		rows, err := c.Query(ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	all := map[string][]string{}
	for _, table := range texts(`SELECT table_name::text FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`) {
		all[table] = texts(fmt.Sprintf(`SELECT r::text FROM %s r WHERE position($1 in r::text) = 0 ORDER BY 1`, pgx.Identifier{table}.Sanitize()), but)
	}
	return all
}

// fullAccount gives sub a row in tables of each kind: its own, a list and its
// item, and the code with its wrong tries, 8 rows; the title and the list's
// name are the same for every account.
func fullAccount(t *testing.T, st *store.Store, dsn, sub string) {
	t.Helper()
	person64(t, st, sub)
	sqlIn(t, dsn, `INSERT INTO viewings (user_id, item_id, watched_at) VALUES ($1, 'm1', '2026-05-01')`, sub)
	sqlIn(t, dsn, `INSERT INTO watchlists (id, user_id, name) VALUES ('list-' || $1::text, $1, 'Weekend')`, sub)
	sqlIn(t, dsn, `INSERT INTO watchlist_items (list_id, item_id) VALUES ('list-' || $1::text, 'm1')`, sub)
	sqlIn(t, dsn, `INSERT INTO account_settings (user_id) VALUES ($1)`, sub)
	sqlIn(t, dsn, `INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, 'h', '2026-01-01')`, sub)
	sqlIn(t, dsn, `INSERT INTO account_lock_tries (user_id, device, tries, tried_at) VALUES ($1, 'd', 1, '2026-01-01')`, sub)
}

// One account's data goes, all of it, with the code, and as many rows as the
// count said; every row of any other account, gone or there, and every row
// that is nobody's stays as it was.
func Test66TheDataOfOneGoneAccountGoesAndNothingElse(t *testing.T) {
	st, dsn := testStoreAt(t)
	for _, sub := range []string{"gone@1", "gone-2", "there-1"} {
		fullAccount(t, st, dsn, sub)
	}
	sqlIn(t, dsn, `INSERT INTO feedback_reports (fingerprint, work_package_id) VALUES ('f', 1)`)
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "there-1" {
			return there64(sub)
		}
		return gone64(sub)
	})
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=true accounts=3 there=1 gone=2 unknown=0 notAsked=0"; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	for _, a := range v["goneAccounts"].([]any) {
		if rows := a.(map[string]any)["rows"]; rows != 8.0 {
			t.Fatalf("the count: %v, want 8 rows", a)
		}
	}
	others := everyRowBut(t, dsn, "gone@1")
	pa.take()

	w := do(h, http.MethodDelete, goneAccountRoute("gone%401"), admin)
	got := answer(t, w)
	deleted, _ := got["deleted"].(map[string]any)
	if w.Code != http.StatusOK || got["account"] != "gone" || got["rows"] != 8.0 || deleted["progress"] != 1.0 || deleted["watchlistItems"] != 1.0 {
		t.Errorf("%d %s, want 200, gone, 8 rows", w.Code, w.Body)
	}
	if asked := pa.take(); !reflect.DeepEqual(asked, []string{"gone@1"}) {
		t.Errorf("asked %v, want gone@1 once, right before", asked)
	}
	if now := everyRowBut(t, dsn, "gone@1"); !reflect.DeepEqual(now, others) {
		t.Errorf("rows that are not the account's changed:\n%v\nwere\n%v", now, others)
	}
	v = counted(t, h, admin)
	if got, want := numbers(v), "complete=true accounts=2 there=1 gone=1 unknown=0 notAsked=0"; got != want {
		t.Errorf("after it: %s\nwant %s", got, want)
	}
	// Once more it is no error, and takes nothing.
	if w := do(h, http.MethodDelete, goneAccountRoute("gone%401"), admin); w.Code != http.StatusOK || answer(t, w)["rows"] != 0.0 {
		t.Errorf("again: %d %s", w.Code, w.Body)
	}
}

// The state counts that is told right before the deletion: an account that
// was gone at the count and is there again keeps everything, and can be
// written for.
func Test66AnAccountThatIsBackKeepsItsData(t *testing.T) {
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "back-1")
	state := gone64
	pa := newAccountsPortal(t, func(sub string) (int, string) { return state(sub) })
	h, admin := counting(t, pa, st)
	if v := counted(t, h, admin); v["gone"] != 1.0 {
		t.Fatalf("the count: %v", v)
	}
	before := everyRowBut(t, dsn, "nobody")
	state = there64
	w := do(h, http.MethodDelete, goneAccountRoute("back-1"), admin)
	if w.Code != http.StatusConflict || answer(t, w)["error"] != "account_there" {
		t.Errorf("%d %s, want 409 account_there", w.Code, w.Body)
	}
	if now := everyRowBut(t, dsn, "nobody"); !reflect.DeepEqual(now, before) {
		t.Errorf("the rows changed:\n%v\nwere\n%v", now, before)
	}
	if err := st.SetFlag(context.Background(), store.LikesTable, "back-1", "m2", true); err != nil {
		t.Errorf("a write of the account that is there: %v", err)
	}
}

// Someone who signs in for the first time while a count runs, or between the
// count and the deletion, is not taken for gone: the count under way names
// only the accounts it began with, and the deletion asks for the account.
func Test66AFirstSignInDuringACountIsNotTakenForGone(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "gone-1")
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "gone-1" {
			person64(t, st, "new-1") // signs in and watches while gone-1 is asked for
			return gone64(sub)
		}
		return there64(sub)
	})
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=true accounts=1 there=0 gone=1 unknown=0 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if got := subs(t, v, "goneAccounts"); !reflect.DeepEqual(got, []string{"gone-1"}) {
		t.Errorf("gone: %v", got)
	}
	if w := do(h, http.MethodDelete, goneAccountRoute("new-1"), admin); w.Code != http.StatusConflict {
		t.Errorf("the new account: %d %s, want 409", w.Code, w.Body)
	}
	if n := rowsKept(t, dsn, "new-1"); n != 2 {
		t.Errorf("the new account has %d rows, want 2", n)
	}
}

// Whatever is not an answer that names the account and says gone deletes
// nothing, and says why. The warning names no account and no address.
func Test66AnAccountThatCannotBeToldOfKeepsItsData(t *testing.T) {
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "sub-of-a-person")
	before := everyRowBut(t, dsn, "nobody")
	logged := levelled(t)
	for _, c := range []struct {
		name   string
		status int // 0: no answer at all
		body   string
	}{
		{"no answer", 0, ""},
		{"an outside identity provider, or one that is away", http.StatusServiceUnavailable, `{"account":"sub-of-a-person","state":"gone"}`},
		{"a failure", http.StatusInternalServerError, ""},
		{"a failure of the identity provider's", http.StatusBadGateway, ""},
		{"a refusal", http.StatusForbidden, "forbidden"},
		{"a portal-api without the route", http.StatusNotFound, `{"account":"gone"}`},
		{"a redirect", http.StatusFound, ""},
		{"another account", http.StatusOK, `{"account":"someone-else","state":"gone"}`},
		{"no account", http.StatusOK, `{"state":"gone"}`},
		{"a state of neither word", http.StatusOK, `{"account":"sub-of-a-person","state":"disabled"}`},
		{"no state", http.StatusOK, `{"account":"sub-of-a-person"}`},
		{"no JSON", http.StatusOK, `gone`},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged.Reset()
			pa := newAccountsPortal(t, func(string) (int, string) { return c.status, c.body })
			if c.status == 0 {
				pa.Close()
			}
			h, admin := counting(t, pa, st)
			w := do(h, http.MethodDelete, goneAccountRoute("sub-of-a-person"), admin)
			got := answer(t, w)
			values, _ := got["values"].(map[string]any)
			if w.Code != http.StatusBadGateway || got["error"] != "portal_cannot_tell" {
				t.Errorf("%d %s, want 502 portal_cannot_tell", w.Code, w.Body)
			}
			if c.status == 0 && values != nil || c.status != 0 && values["status"] != float64(c.status) {
				t.Errorf("the status %v, portal-api answered %d", values, c.status)
			}
			if now := everyRowBut(t, dsn, "nobody"); !reflect.DeepEqual(now, before) {
				t.Errorf("the rows changed:\n%v\nwere\n%v", now, before)
			}
			loggedAt(t, logged, "WARN", "its data stays")
			all := strings.Join(logged.lines(), "\n")
			for _, not := range []string{"sub-of-a-person", strings.TrimPrefix(pa.URL, "http://"), "/api/portal/"} {
				if strings.Contains(all, not) {
					t.Errorf("logged with %q: %s", not, all)
				}
			}
		})
	}
}

// Where accounts are not deleted here, as with an outside identity provider,
// nothing is deleted and the answer says why; nor without a database.
func Test66NothingIsDeletedWhereAccountsAreNot(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "acc-1")
	is := newIssuer(t)
	pa := newAccountsPortal(t, gone64)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))}}
	for name, h := range map[string]http.Handler{
		"no token":      accountRouter(t, is, pa.URL, "", st),
		"no portal-api": accountRouter(t, is, "", deletionToken, st),
	} {
		w := do(h, http.MethodDelete, goneAccountRoute("acc-1"), admin)
		if w.Code != http.StatusNotImplemented || answer(t, w)["error"] != "account_deletion_unavailable" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	w := do(accountRouter(t, is, pa.URL, deletionToken, nil), http.MethodDelete, goneAccountRoute("acc-1"), admin)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "no database") {
		t.Errorf("no database: %d %s", w.Code, w.Body)
	}
	if asked := pa.take(); len(asked) != 0 {
		t.Errorf("portal-api was asked about %v", asked)
	}
	if n := rowsKept(t, dsn, "acc-1"); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}

// The deletion is for an admin's bearer in the header; for no other caller is
// portal-api asked or a row deleted.
func Test66OnlyAnAdminsBearerInTheHeaderDeletes(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "acc-1")
	pa := newAccountsPortal(t, gone64)
	is := newIssuer(t)
	h := accountRouter(t, is, pa.URL, deletionToken, st)
	admin := is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))
	kid := is.tokenWith(t, "acc-1", "chino", realm("zaentrum-user"))
	route := goneAccountRoute("acc-1")
	for name, c := range map[string]struct {
		path   string
		header http.Header
		code   int
	}{
		"no bearer":                  {route, nil, http.StatusUnauthorized},
		"not an admin":               {route, http.Header{"Authorization": {"Bearer " + kid}}, http.StatusForbidden},
		"a non-admin with the token": {route, http.Header{"Authorization": {"Bearer " + kid}, "X-Account-Deletion-Token": {deletionToken}}, http.StatusForbidden},
		"the deletion token alone":   {route, http.Header{"X-Account-Deletion-Token": {deletionToken}}, http.StatusUnauthorized},
		"the bearer in the URL":      {route + "?token=" + admin, nil, http.StatusUnauthorized},
		"a stream token":             {route + "?stream=" + streamToken(t), nil, http.StatusUnauthorized},
	} {
		if w := do(h, http.MethodDelete, c.path, c.header); w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, c.code)
		}
	}
	if asked := pa.take(); len(asked) != 0 {
		t.Errorf("portal-api was asked about %v", asked)
	}
	if n := rowsKept(t, dsn, "acc-1"); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}

// A deletion the database fails takes nothing, says so, and can be asked for
// again; what is logged of one that failed and of one that was made names no
// account.
func Test66ADeletionThatFailsTakesNothing(t *testing.T) {
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "sub-of-a-person")
	h, admin := counting(t, newAccountsPortal(t, gone64), st)
	before := everyRowBut(t, dsn, "nobody")
	logged := levelled(t)
	mend := commitsFail(t, dsn)
	if w := do(h, http.MethodDelete, goneAccountRoute("sub-of-a-person"), admin); w.Code != http.StatusInternalServerError {
		t.Errorf("%d %s, want 500", w.Code, w.Body)
	}
	if now := everyRowBut(t, dsn, "nobody"); !reflect.DeepEqual(now, before) {
		t.Errorf("the rows changed:\n%v\nwere\n%v", now, before)
	}
	loggedAt(t, logged, "ERROR", "could not be deleted")
	mend()
	if w := do(h, http.MethodDelete, goneAccountRoute("sub-of-a-person"), admin); w.Code != http.StatusOK || answer(t, w)["rows"] != 8.0 {
		t.Errorf("asked again: %d %s, want 200 with 8 rows", w.Code, w.Body)
	}
	loggedAt(t, logged, "INFO", "an admin deleted the data of an account that is gone")
	if all := strings.Join(logged.lines(), "\n"); strings.Contains(all, "sub-of-a-person") {
		t.Errorf("logged with the account: %s", all)
	}
}

// A refusal carries the sentence zae prints, beside its code and its line for
// the log; the count's 501 too.
func Test66ARefusalHasASentence(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "acc-1")
	is := newIssuer(t)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))}}
	there := newAccountsPortal(t, there64)
	silent := newAccountsPortal(t, func(string) (int, string) { return http.StatusServiceUnavailable, "" })
	unavailable := `{"error":"account_deletion_unavailable","message":"Accounts are not deleted on this server.","detail":"accounts are not deleted from the apps on this server"}`
	for _, c := range []struct {
		portal, token, method, path string
		code                        int
		want                        string
	}{
		{there.URL, deletionToken, http.MethodDelete, goneAccountRoute("acc-1"), http.StatusConflict,
			`{"error":"account_there","message":"The account is there. Its data stays.","detail":"the account is there: its data stays"}`},
		{silent.URL, deletionToken, http.MethodDelete, goneAccountRoute("acc-1"), http.StatusBadGateway,
			`{"error":"portal_cannot_tell","message":"portal-api can't say whether accounts are gone. Nothing was deleted.","values":{"status":503},"detail":"portal-api can't say whether accounts are gone"}`},
		{there.URL, "", http.MethodDelete, goneAccountRoute("acc-1"), http.StatusNotImplemented, unavailable},
		{there.URL, "", http.MethodGet, goneRoute, http.StatusNotImplemented, unavailable},
	} {
		w := do(accountRouter(t, is, c.portal, c.token, st), c.method, c.path, admin)
		if w.Code != c.code || strings.TrimSpace(w.Body.String()) != c.want {
			t.Errorf("%s %s: %d %s\nwant %d %s", c.method, c.path, w.Code, w.Body, c.code, c.want)
		}
	}
	if n := rowsKept(t, dsn, "acc-1"); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}

// slowPortal says an account is gone only once it was given up, or after two
// seconds to whoever still waits; asked is told of each question.
func slowPortal(t *testing.T) (pa *accountsPortal, asked chan struct{}) {
	t.Helper()
	asked = make(chan struct{}, 10)
	pa = &accountsPortal{}
	pa.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		code, body := gone64(strings.TrimPrefix(r.URL.Path, "/api/portal/accounts/"))
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(pa.Close)
	return pa, asked
}

// A caller who leaves while portal-api is asked has nothing deleted.
func Test66ACallerWhoLeavesBeforeTheAnswerDeletesNothing(t *testing.T) {
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "gone-1")
	before := everyRowBut(t, dsn, "nobody")
	pa, asked := slowPortal(t)
	h, admin := counting(t, pa, st)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	r := httptest.NewRequest(http.MethodDelete, goneAccountRoute("gone-1"), nil).WithContext(ctx)
	r.Header = admin
	w := httptest.NewRecorder()
	over := make(chan struct{})
	go func() { defer close(over); h.ServeHTTP(w, r) }()
	<-asked
	leave()
	<-over
	if w.Code == http.StatusOK {
		t.Errorf("%d %s, want no deletion", w.Code, w.Body)
	}
	if now := everyRowBut(t, dsn, "nobody"); !reflect.DeepEqual(now, before) {
		t.Errorf("the rows changed:\n%v\nwere\n%v", now, before)
	}
}

// An answer that takes longer than deletionAsk is none: nothing is deleted.
func Test66AnAnswerThatTakesTooLongDeletesNothing(t *testing.T) {
	prev := deletionAsk
	deletionAsk = 200 * time.Millisecond
	t.Cleanup(func() { deletionAsk = prev })
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "gone-1")
	before := everyRowBut(t, dsn, "nobody")
	pa, _ := slowPortal(t)
	h, admin := counting(t, pa, st)
	w := do(h, http.MethodDelete, goneAccountRoute("gone-1"), admin)
	if w.Code != http.StatusBadGateway || answer(t, w)["error"] != "portal_cannot_tell" {
		t.Errorf("%d %s, want 502 portal_cannot_tell", w.Code, w.Body)
	}
	if now := everyRowBut(t, dsn, "nobody"); !reflect.DeepEqual(now, before) {
		t.Errorf("the rows changed:\n%v\nwere\n%v", now, before)
	}
}

// A caller who leaves once the deletion has begun does not end it: held up by
// another transaction's lock when they go, it is made all the same.
func Test66ADeletionBegunEndsWithoutItsCaller(t *testing.T) {
	st, dsn := testStoreAt(t)
	fullAccount(t, st, dsn, "gone-1")
	h, admin := counting(t, newAccountsPortal(t, gone64), st)
	bg := context.Background()
	c, err := pgx.Connect(bg, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(bg)
	tx, err := c.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, `SELECT 1 FROM likes WHERE user_id = 'gone-1' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(bg)
	defer leave()
	r := httptest.NewRequest(http.MethodDelete, goneAccountRoute("gone-1"), nil).WithContext(ctx)
	r.Header = admin
	w := httptest.NewRecorder()
	over := make(chan struct{})
	go func() { defer close(over); h.ServeHTTP(w, r) }()
	for waiting, end := 0, time.Now().Add(10*time.Second); waiting == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the deletion never waited for the row")
		}
		if err := tx.QueryRow(bg, `SELECT count(*) FROM pg_locks l WHERE NOT l.granted AND pg_backend_pid() = ANY (pg_blocking_pids(l.pid))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	leave()
	select {
	case <-over:
		t.Error("the deletion ended with its caller")
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Rollback(bg); err != nil {
		t.Fatal(err)
	}
	<-over
	if w.Code != http.StatusOK || answer(t, w)["rows"] != 8.0 {
		t.Errorf("%d %s, want 200 with 8 rows", w.Code, w.Body)
	}
	if n := rowsKept(t, dsn, "gone-1"); n != 0 {
		t.Errorf("%d rows left", n)
	}
}

// chino-api's start asks for no account but those whose own deletion is kept,
// and deletes nothing of one that is gone: the count and the deletion run only
// when an admin asks.
func Test66NothingRunsByItself(t *testing.T) {
	st, dsn := testStoreAt(t)
	person64(t, st, "gone-1")
	pa := newAccountsPortal(t, gone64)
	counting(t, pa, st)
	endOwnDeletions(context.Background(), st, portal.New(pa.URL), deletionToken)
	if asked := pa.take(); len(asked) != 0 || rowsKept(t, dsn, "gone-1") != 2 {
		t.Errorf("unasked: portal-api asked about %v, %d rows left of 2", asked, rowsKept(t, dsn, "gone-1"))
	}
}

// The descriptor zae is given names calls the router serves, with the method,
// for an admin; the one that deletes asks for the account's id to be typed and
// takes one account; and what each shows is in the answer.
func Test66TheDeclaredCommandsAreServed(t *testing.T) {
	type output struct {
		Items    string
		Fields   []struct{ Label, Path string }
		Columns  []struct{ Heading, Path string }
		Sections []output
	}
	var d struct {
		CapabilityVersion   int
		Service, Kind, Base string
		Commands            []struct {
			Name, Method, Path, Role string
			Params                   []struct {
				Name, In, Type       string
				Required, Positional bool
			}
			Confirm *struct{ Type struct{ Input string } }
			Output  output
		}
	}
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "gone-1", "odd-1")
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "odd-1" {
			return http.StatusServiceUnavailable, ""
		}
		return gone64(sub)
	})
	h, admin := counting(t, pa, st)
	w := do(h, http.MethodGet, capabilityPath, nil)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("the descriptor: %d %v", w.Code, w.Header())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.CapabilityVersion != 2 || d.Service != "chino" || d.Kind != "platform" || d.Base != "/api" || len(d.Commands) != 2 {
		t.Fatalf("the descriptor: %+v", d)
	}
	member := func(v any, path string) any {
		for _, name := range strings.Split(path, ".") {
			m, _ := v.(map[string]any)
			v = m[name]
		}
		return v
	}
	for _, c := range d.Commands {
		if c.Role != "admin" {
			t.Errorf("%s: for %q", c.Name, c.Role)
		}
		if c.Method != http.MethodGet {
			if c.Confirm == nil || c.Confirm.Type.Input != "account" || len(c.Params) != 1 || c.Params[0].Type != "string" || !c.Params[0].Required || c.Params[0].In != "path" {
				t.Errorf("%s: it changes something and does not ask for one account's id: %+v", c.Name, c)
			}
		}
		path := d.Base + strings.ReplaceAll(c.Path, "{account}", "gone-1")
		if !h.(chi.Routes).Match(chi.NewRouteContext(), c.Method, path) {
			t.Errorf("%s: no route %s %s", c.Name, c.Method, path)
			continue
		}
		w := do(h, c.Method, path, admin)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", c.Name, w.Code, w.Body)
			continue
		}
		v := answer(t, w)
		for _, f := range c.Output.Fields {
			if member(v, f.Path) == nil {
				t.Errorf("%s shows %s, which the answer has not: %s", c.Name, f.Path, w.Body)
			}
		}
		for _, s := range c.Output.Sections {
			rows, _ := member(v, s.Items).([]any)
			if len(rows) == 0 {
				t.Errorf("%s: no rows at %s: %s", c.Name, s.Items, w.Body)
				continue
			}
			for _, col := range s.Columns {
				if member(rows[0], col.Path) == nil {
					t.Errorf("%s shows %s of %s, which a row has not: %v", c.Name, col.Path, s.Items, rows[0])
				}
			}
		}
	}
	// Both say what an identity provider from an older backup does: the count
	// in what it shows, the deletion in the line above its question.
	if n := strings.Count(string(capability), "newer accounts read as gone"); n != 3 ||
		!strings.Contains(string(capability), "one account that is gone; identity provider from an older backup: newer accounts read as gone") {
		t.Errorf("the identity provider's older backup is said %d times", n)
	}
	// The count and the deletion are declared, and the README names both.
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range d.Commands {
		if !strings.Contains(string(readme), "`zae chino "+c.Name) {
			t.Errorf("the README does not name zae chino %s", c.Name)
		}
	}
}
