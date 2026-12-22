package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v2"

	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The count of the accounts chino-api keeps data of that are gone (#66),
// against Postgres (CHINO_API_TEST_DATABASE_URL), with a portal-api that is a
// fake (newAccountsPortal: it fails the test for a request that is not GET
// /api/portal/accounts/{sub} with the deletion token and no sign-in).

const goneRoute = "/api/v1/admin/accounts/gone"

// counting is chino-api on st with the portal-api pa, and an admin's header.
func counting(t *testing.T, pa *accountsPortal, st *store.Store) (http.Handler, http.Header) {
	t.Helper()
	is := newIssuer(t)
	h := accountRouter(t, is, pa.URL, deletionToken, st)
	return h, http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))}}
}

// accountsOf gives each of subs two rows, each account written for earlier
// than the one after it, so that a count asks for them in subs' order.
func accountsOf(t *testing.T, st *store.Store, dsn string, subs ...string) {
	t.Helper()
	for i, sub := range subs {
		person64(t, st, sub)
		at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
		sqlIn(t, dsn, `UPDATE playback_progress SET updated_at = $2 WHERE user_id = $1`, sub, at.Add(-time.Minute))
		sqlIn(t, dsn, `UPDATE likes SET liked_at = $2 WHERE user_id = $1`, sub, at)
	}
}

func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%02d", prefix, i)
	}
	return out
}

// counted asks for the count and holds it to the numbers adding up.
func counted(t *testing.T, h http.Handler, admin http.Header) map[string]any {
	t.Helper()
	w := do(h, http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusOK {
		t.Fatalf("the count: %d %s", w.Code, w.Body)
	}
	v := answer(t, w)
	if sum := v["there"].(float64) + v["gone"].(float64) + v["unknown"].(float64) + v["notAsked"].(float64); sum != v["accounts"] {
		t.Errorf("there, gone, unknown and notAsked are %v of %v accounts: %s", sum, v["accounts"], w.Body)
	}
	return v
}

// numbers is the counts of an answer, as one line.
func numbers(v map[string]any) string {
	return fmt.Sprintf("complete=%v accounts=%v there=%v gone=%v unknown=%v notAsked=%v",
		v["complete"], v["accounts"], v["there"], v["gone"], v["unknown"], v["notAsked"])
}

// subs is the ids a list of the answer names, in its order.
func subs(t *testing.T, v map[string]any, list string) []string {
	t.Helper()
	l, ok := v[list].([]any)
	if !ok {
		t.Fatalf("%s is no list: %v", list, v[list])
	}
	out := []string{}
	for _, e := range l {
		out = append(out, e.(map[string]any)["sub"].(string))
	}
	return out
}

// Only an answer that names the account and says gone counts as gone. A
// failure of one account's, an answer about another, and a state of neither
// word are unknown, and the count goes on to the next. Nothing is changed.
func TestOnlyAnAnswerThatNamesTheAccountCountsAsGone(t *testing.T) {
	st, dsn := testStoreAt(t)
	all := []string{"gone@1", "there-1", "fails-502", "fails-500", "other-id", "no-id", "odd-state", "gone-2"}
	accountsOf(t, st, dsn, all...)
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		switch sub {
		case "gone@1", "gone-2":
			return gone64(sub)
		case "there-1":
			return there64(sub)
		case "fails-502":
			return http.StatusBadGateway, "the identity provider did not answer of this account"
		case "fails-500":
			return http.StatusInternalServerError, ""
		case "other-id":
			return gone64("gone@1")
		case "no-id":
			return http.StatusOK, `{"state":"gone"}`
		}
		return http.StatusOK, fmt.Sprintf(`{"account":%q,"state":"disabled"}`, sub)
	})
	h, admin := counting(t, pa, st)

	w := do(h, http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the count: %d %v %s", w.Code, w.Header(), w.Body)
	}
	v := answer(t, w)
	if got, want := numbers(v), "complete=true accounts=8 there=1 gone=2 unknown=5 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if got := subs(t, v, "goneAccounts"); !slices.Equal(got, []string{"gone@1", "gone-2"}) {
		t.Errorf("gone: %v", got)
	}
	if got := subs(t, v, "unknownAccounts"); !slices.Equal(got, []string{"fails-502", "fails-500", "other-id", "no-id", "odd-state"}) {
		t.Errorf("unknown: %v", got)
	}
	// The id, the last activity and the number of rows: nothing else.
	first := v["goneAccounts"].([]any)[0]
	if want := map[string]any{"sub": "gone@1", "lastActivity": "2026-06-01T12:00:00Z", "rows": 2.0}; !reflect.DeepEqual(first, want) {
		t.Errorf("an account listed: %v, want %v", first, want)
	}
	if _, stopped := v["stopped"]; stopped {
		t.Errorf("stopped: %v", v["stopped"])
	}
	asked := pa.take()
	slices.Sort(asked)
	slices.Sort(all)
	if !slices.Equal(asked, all) {
		t.Errorf("asked about %v, want each account once", asked)
	}
	for _, sub := range all {
		if rowsKept(t, dsn, sub) != 2 {
			t.Errorf("the count changed the rows of %s", sub)
		}
	}
	if n := countIn(t, dsn, `SELECT (SELECT count(*) FROM deleted_accounts) + (SELECT count(*) FROM own_deletions)`); n != 0 {
		t.Errorf("the count began %d deletions", n)
	}
}

// After a failure the next account would meet too, no further account is
// asked for, and the answer says that it is incomplete and why.
func TestACountStopsWherePortalAPICannotTell(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, numbered("acc", 40)...)
	for _, c := range []struct {
		name   string
		status int // 0: no answer at all
	}{
		{"the identity provider away or not the platform's", http.StatusServiceUnavailable},
		{"another deletion token", http.StatusForbidden},
		{"a portal-api without the route", http.StatusNotFound},
		{"a portal-api without a token", http.StatusNotImplemented},
		{"a gateway that gave up", http.StatusGatewayTimeout},
		{"a redirect", http.StatusFound},
		{"no answer", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			pa := newAccountsPortal(t, func(string) (int, string) { return c.status, "" })
			if c.status == 0 {
				pa.Close()
			}
			h, admin := counting(t, pa, st)
			v := counted(t, h, admin)
			unknown, notAsked := int(v["unknown"].(float64)), int(v["notAsked"].(float64))
			if v["complete"] != false || v["gone"] != 0.0 || v["there"] != 0.0 || unknown < 1 || unknown > goneAsks || notAsked != 40-unknown {
				t.Errorf("%s", numbers(v))
			}
			if asked := pa.take(); c.status != 0 && len(asked) != unknown {
				t.Errorf("asked %d, %d unknown", len(asked), unknown)
			}
			stopped, _ := v["stopped"].(map[string]any)
			values, _ := stopped["values"].(map[string]any)
			if stopped["error"] != "portal_cannot_tell" || stopped["detail"] == "" {
				t.Errorf("stopped: %v", stopped)
			}
			if c.status == 0 && values != nil || c.status != 0 && values["status"] != float64(c.status) {
				t.Errorf("stopped with the status %v, portal-api answered %d", values, c.status)
			}
		})
	}
}

// The warning of a count that stopped says why, and names no account and not
// portal-api's address, though the client's error carries both.
func TestTheWarningOfACountNamesNoAccountAndNoAddress(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "sub-of-a-person")
	logged := levelled(t)
	for _, c := range []struct{ status, why string }{
		{"", "connection refused"},
		{"503", "it answered 503"},
	} {
		logged.Reset()
		pa := newAccountsPortal(t, func(string) (int, string) { return http.StatusServiceUnavailable, "" })
		if c.status == "" {
			pa.Close()
		}
		h, admin := counting(t, pa, st)
		counted(t, h, admin)
		loggedAt(t, logged, "WARN", "account count: stopped")
		all := strings.Join(logged.lines(), "\n")
		if !strings.Contains(all, c.why) {
			t.Errorf("logged without %q: %s", c.why, all)
		}
		for _, not := range []string{"sub-of-a-person", strings.TrimPrefix(pa.URL, "http://"), "127.0.0.1", "/api/portal/"} {
			if strings.Contains(all, not) {
				t.Errorf("logged with %q: %s", not, all)
			}
		}
	}
}

// Whatever kept an answer from coming, its cause is said without the address
// and the account the client's error names.
func TestACountsCauseCarriesNoAddress(t *testing.T) {
	const address, sub = "people.internal.example:8443", "sub-of-a-person"
	of := func(cause error) error {
		return fmt.Errorf("%w: %w", portal.ErrPortalUnavailable,
			&url.Error{Op: "Get", URL: "http://" + address + "/api/portal/accounts/" + sub, Err: cause})
	}
	for want, cause := range map[string]error{
		"no answer: its name was not resolved": &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: "people.internal.example", Server: "10.1.2.3:53"}},
		"no answer: connection refused": &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 1, 2, 3), Port: 8443},
			Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
		"no answer in time":                    context.DeadlineExceeded,
		"no answer: the connection was closed": io.EOF,
		"no answer (*errors.errorString)":      errors.New("tls: a certificate for " + address),
	} {
		if got := unheard(of(cause)).Error(); got != want {
			t.Errorf("%v: %q, want %q", cause, got, want)
		}
	}
	// An answer is said by its status.
	answered := fmt.Errorf("asked about %s: %w", sub, &portal.Answered{Status: http.StatusForbidden})
	if got, want := unheard(answered).Error(), (&portal.Answered{Status: http.StatusForbidden}).Error(); got != want || !strings.HasSuffix(got, "it answered 403") {
		t.Errorf("an answer: %q, want %q", got, want)
	}
}

// A count that stops half-way keeps what it found, and says how many it did
// not ask for.
func TestACountThatStopsHalfWayKeepsWhatItFound(t *testing.T) {
	st, dsn := testStoreAt(t)
	all := numbered("acc", 10)
	accountsOf(t, st, dsn, all...)
	defer func(n int) { goneAsks = n }(goneAsks)
	goneAsks = 1
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		switch sub {
		case "acc-00", "acc-02":
			return gone64(sub)
		case "acc-04":
			return http.StatusServiceUnavailable, "the identity provider did not answer"
		}
		return there64(sub)
	})
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=false accounts=10 there=2 gone=2 unknown=1 notAsked=5"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if asked := pa.take(); !slices.Equal(asked, all[:5]) {
		t.Errorf("asked about %v, want the first five", asked)
	}
	if got := subs(t, v, "goneAccounts"); !slices.Equal(got, []string{"acc-00", "acc-02"}) {
		t.Errorf("gone: %v", got)
	}

	// The last account failing so leaves none unasked, and is incomplete too.
	pa = newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "acc-09" {
			return http.StatusServiceUnavailable, ""
		}
		return there64(sub)
	})
	h, admin = counting(t, pa, st)
	if got, want := numbers(counted(t, h, admin)), "complete=false accounts=10 there=9 gone=0 unknown=1 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}

// A count keeps nothing: an account that was gone at one and is there at the
// next is there.
func TestAnAccountThatIsBackIsThereAtTheNextCount(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "back-1")
	state := gone64
	pa := newAccountsPortal(t, func(sub string) (int, string) { return state(sub) })
	h, admin := counting(t, pa, st)
	if got, want := numbers(counted(t, h, admin)), "complete=true accounts=1 there=0 gone=1 unknown=0 notAsked=0"; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	state = there64
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=true accounts=1 there=1 gone=0 unknown=0 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if got := subs(t, v, "goneAccounts"); len(got) != 0 {
		t.Errorf("gone: %v", got)
	}
	if asked := pa.take(); len(asked) != 2 {
		t.Errorf("asked %v, want it asked at each count", asked)
	}
}

// With no data nobody is asked, whatever portal-api would say: the count is
// complete and its lists are empty.
func TestACountWithNoData(t *testing.T) {
	st := testStore(t)
	pa := newAccountsPortal(t, func(string) (int, string) { return http.StatusServiceUnavailable, "" })
	h, admin := counting(t, pa, st)
	w := do(h, http.MethodGet, goneRoute, admin)
	want := `{"complete":true,"accounts":0,"there":0,"gone":0,"unknown":0,"notAsked":0,"goneAccounts":[],"unknownAccounts":[]}`
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("%d %s\nwant %s", w.Code, w.Body, want)
	}
	if asked := pa.take(); len(asked) != 0 {
		t.Errorf("asked about %v", asked)
	}
}

// The count is for an admin's bearer in the header: no other caller has a
// count made, and portal-api is asked nothing for them.
func TestOnlyAnAdminsBearerInTheHeaderCounts(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "kid-1")
	pa := newAccountsPortal(t, gone64)
	is := newIssuer(t)
	h := accountRouter(t, is, pa.URL, deletionToken, st)
	admin := is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))
	kid := is.tokenWith(t, "kid-1", "chino", realm("zaentrum-user"))
	for name, c := range map[string]struct {
		path   string
		header http.Header
		code   int
	}{
		"no bearer":                  {goneRoute, nil, http.StatusUnauthorized},
		"not an admin":               {goneRoute, http.Header{"Authorization": {"Bearer " + kid}}, http.StatusForbidden},
		"the bearer in the URL":      {goneRoute + "?token=" + admin, nil, http.StatusUnauthorized},
		"the bearer in both":         {goneRoute + "?token=" + admin, http.Header{"Authorization": {"Bearer " + admin}}, http.StatusUnauthorized},
		"a stream token":             {goneRoute + "?stream=" + streamToken(t), nil, http.StatusUnauthorized},
		"a pass in the header":       {goneRoute, http.Header{"Authorization": {"Stream " + streamToken(t)}}, http.StatusUnauthorized},
		"the deletion token alone":   {goneRoute, http.Header{"X-Account-Deletion-Token": {deletionToken}}, http.StatusUnauthorized},
		"a non-admin with the token": {goneRoute, http.Header{"Authorization": {"Bearer " + kid}, "X-Account-Deletion-Token": {deletionToken}}, http.StatusForbidden},
	} {
		if w := do(h, http.MethodGet, c.path, c.header); w.Code != c.code || strings.Contains(w.Body.String(), "goneAccounts") {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, c.code)
		}
	}
	if asked := pa.take(); len(asked) != 0 {
		t.Errorf("portal-api was asked about %v", asked)
	}
	// An admin's bearer counts, without the deletion token.
	if w := do(h, http.MethodGet, goneRoute, http.Header{"Authorization": {"Bearer " + admin}}); w.Code != http.StatusOK {
		t.Errorf("the admin: %d %s", w.Code, w.Body)
	}
}

// Without the token, where accounts are not deleted here, and without a
// database there is no count.
func TestACountWhereThereCanBeNone(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "boss", "chino", realm("zaentrum-admin"))}}
	w := do(accountRouter(t, is, "http://portal-api.invalid", "", st), http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusNotImplemented || answer(t, w)["error"] != "account_deletion_unavailable" {
		t.Errorf("no token: %d %s", w.Code, w.Body)
	}
	w = do(accountRouter(t, is, "", deletionToken, st), http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("no portal-api: %d %s", w.Code, w.Body)
	}
	w = do(accountRouter(t, is, "http://portal-api.invalid", deletionToken, nil), http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "no database") {
		t.Errorf("no database: %d %s", w.Code, w.Body)
	}
}

// A count that ends early has asked for the accounts longest without activity:
// they are asked for first, whatever their ids and however they were stored.
func TestACountAsksTheLongestWithoutActivityFirst(t *testing.T) {
	st, dsn := testStoreAt(t)
	// Neither their ids nor the order they are stored in is that of their
	// activity.
	for _, a := range []struct{ sub, last string }{
		{"a-yesterday", "2026-12-21"},
		{"b-two-years-ago", "2024-12-22"},
		{"c-last-month", "2026-11-22"},
		{"d-last-year", "2025-12-22"},
	} {
		person64(t, st, a.sub)
		sqlIn(t, dsn, `UPDATE playback_progress SET updated_at = $2 WHERE user_id = $1`, a.sub, a.last)
		sqlIn(t, dsn, `UPDATE likes SET liked_at = $2 WHERE user_id = $1`, a.sub, a.last)
	}
	defer func(n int) { goneAsks = n }(goneAsks)
	goneAsks = 1
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "c-last-month" {
			return http.StatusServiceUnavailable, ""
		}
		return gone64(sub)
	})
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=false accounts=4 there=0 gone=2 unknown=1 notAsked=1"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	oldest := []string{"b-two-years-ago", "d-last-year", "c-last-month"}
	if asked := pa.take(); !slices.Equal(asked, oldest) {
		t.Errorf("asked about %v, want %v", asked, oldest)
	}
	if got := subs(t, v, "goneAccounts"); !slices.Equal(got, oldest[:2]) {
		t.Errorf("gone: %v", got)
	}
}

// A list names goneListed accounts at most, the longest without activity; the
// numbers count them all.
func TestTheListsOfACountAreCut(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, numbered("gone", 5)...)
	for i := range 5 {
		accountsOf(t, st, dsn, fmt.Sprintf("unsure-%02d", i))
	}
	defer func(n int) { goneListed = n }(goneListed)
	goneListed = 3
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if strings.HasPrefix(sub, "gone-") {
			return gone64(sub)
		}
		return http.StatusBadGateway, ""
	})
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=true accounts=10 there=0 gone=5 unknown=5 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if got := subs(t, v, "goneAccounts"); !slices.Equal(got, numbered("gone", 3)) {
		t.Errorf("gone: %v", got)
	}
	if got := subs(t, v, "unknownAccounts"); len(got) != 3 {
		t.Errorf("unknown: %v", got)
	}
}

// No more than goneAsks accounts are asked for at the same time.
func TestACountAsksForFewAccountsAtATime(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, numbered("acc", 40)...)
	var (
		mu       sync.Mutex
		in, most int
		full     = make(chan struct{})
		once     sync.Once
	)
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		mu.Lock()
		in++
		most = max(most, in)
		if in == goneAsks {
			// Held a moment more, so that one too many would be seen.
			once.Do(func() { time.AfterFunc(300*time.Millisecond, func() { close(full) }) })
		}
		mu.Unlock()
		select {
		case <-full:
		case <-time.After(5 * time.Second):
		}
		mu.Lock()
		in--
		mu.Unlock()
		return there64(sub)
	})
	h, admin := counting(t, pa, st)
	if got, want := numbers(counted(t, h, admin)), "complete=true accounts=40 there=40 gone=0 unknown=0 notAsked=0"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != goneAsks || goneAsks != 8 {
		t.Errorf("%d asked for at once, want %d", most, goneAsks)
	}
}

// heldPortal is a portal-api that answers an account only once let, or when
// the question is given up; asked takes a value for each question it got.
func heldPortal(t *testing.T) (p *accountsPortal, asked chan string, let chan struct{}) {
	t.Helper()
	asked, let = make(chan string, 100), make(chan struct{})
	p = newAccountsPortal(t, func(sub string) (int, string) {
		asked <- sub
		select {
		case <-let:
		case <-time.After(10 * time.Second):
			t.Error("a question was held for 10 seconds")
		}
		return there64(sub)
	})
	return p, asked, let
}

// One count at a time: a second is refused while the first runs.
func TestOneCountAtATime(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "acc-1")
	pa, asked, let := heldPortal(t)
	h, admin := counting(t, pa, st)
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- do(h, http.MethodGet, goneRoute, admin) }()
	<-asked
	w := do(h, http.MethodGet, goneRoute, admin)
	if w.Code != http.StatusConflict || answer(t, w)["error"] != "count_running" {
		t.Errorf("a second count while one runs: %d %s", w.Code, w.Body)
	}
	close(let)
	if w := <-first; w.Code != http.StatusOK || answer(t, w)["there"] != 1.0 {
		t.Errorf("the first: %d %s", w.Code, w.Body)
	}
	if len(asked) != 0 {
		t.Errorf("the refused count asked about %d accounts", len(asked))
	}
	if w := do(h, http.MethodGet, goneRoute, admin); w.Code != http.StatusOK {
		t.Errorf("after the first: %d %s", w.Code, w.Body)
	}
}

// The request's end ends the count: the questions under way are given up, no
// other account is asked for, and the next count can run.
func TestTheEndOfARequestEndsItsCount(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, numbered("acc", 40)...)
	given := make(chan string, 100)
	asked := make(chan string, 100)
	var held sync.WaitGroup
	release := make(chan struct{})
	pa := &accountsPortal{}
	pa.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held.Add(1)
		defer held.Done()
		asked <- r.URL.Path
		select {
		case <-r.Context().Done():
			given <- r.URL.Path
		case <-release:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(pa.Close)
	t.Cleanup(func() { close(release); held.Wait() })
	h, admin := counting(t, pa, st)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, goneRoute, nil).WithContext(ctx)
	r.Header = admin
	w := httptest.NewRecorder()
	over := make(chan struct{})
	go func() { defer close(over); h.ServeHTTP(w, r) }()
	for range goneAsks {
		<-asked
	}
	cancel()
	select {
	case <-over:
	case <-time.After(5 * time.Second):
		t.Fatal("the count went on after its request ended")
	}
	for range goneAsks {
		select {
		case <-given:
		case <-time.After(5 * time.Second):
			t.Fatal("a question under way was not given up")
		}
	}
	if len(asked) != 0 {
		t.Errorf("%d further accounts were asked for", len(asked))
	}
	v := answer(t, w)
	if got, want := numbers(v), "complete=false accounts=40 there=0 gone=0 unknown=0 notAsked=40"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	_, done, err := st.BeginAccountCount(context.Background())
	if err != nil {
		t.Fatalf("the next count: %v", err)
	}
	done()
}

// A count that runs out of its time answers what it has found, and says so.
func TestACountThatRunsOutOfTime(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, numbered("acc", 40)...)
	defer func(d time.Duration) { goneCountFor = d }(goneCountFor)
	goneCountFor = time.Second
	stop := make(chan struct{})
	pa := newAccountsPortal(t, func(sub string) (int, string) {
		if sub == "acc-00" || sub == "acc-01" {
			return gone64(sub)
		}
		<-stop
		return there64(sub)
	})
	t.Cleanup(func() { close(stop) })
	h, admin := counting(t, pa, st)
	v := counted(t, h, admin)
	if got, want := numbers(v), "complete=false accounts=40 there=0 gone=2 unknown=0 notAsked=38"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	stopped, _ := v["stopped"].(map[string]any)
	if stopped["error"] != "time_up" || !reflect.DeepEqual(stopped["values"], map[string]any{"seconds": 1.0}) {
		t.Errorf("stopped: %v", stopped)
	}
}

// What the count's description says of deleting an account it lists: the
// account's data by the one-account route, which leaves its code, so that the
// account is listed until the code is cleared too.
func TestAGoneAccountLeavesTheCountByTheOneAccountRoutes(t *testing.T) {
	st, dsn := testStoreAt(t)
	accountsOf(t, st, dsn, "gone-1")
	sqlIn(t, dsn, `INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ('gone-1', 'h', '2026-01-01')`)
	pa := newAccountsPortal(t, gone64)
	h, admin := counting(t, pa, st)
	rows := func() any {
		t.Helper()
		l := counted(t, h, admin)["goneAccounts"].([]any)
		if len(l) == 0 {
			return nil
		}
		return l[0].(map[string]any)["rows"]
	}
	if got := rows(); got != 3.0 {
		t.Fatalf("rows %v, want 3", got)
	}
	with := admin.Clone()
	with.Set("X-Account-Deletion-Token", deletionToken)
	if w := do(h, http.MethodDelete, "/api/v1/admin/accounts/gone-1/data", with); w.Code != http.StatusOK {
		t.Fatalf("the data: %d %s", w.Code, w.Body)
	}
	if got := rows(); got != 1.0 {
		t.Errorf("after the data, rows %v, want the code's 1", got)
	}
	if w := do(h, http.MethodDelete, accountLockRoute("gone-1"), admin); w.Code != http.StatusNoContent {
		t.Fatalf("the code: %d %s", w.Code, w.Body)
	}
	if got := rows(); got != nil {
		t.Errorf("after the code, still listed with %v rows", got)
	}
}

// openapi.yaml describes the count's answer with the fields it has.
func TestOpenAPIDocumentsTheCount(t *testing.T) {
	var doc struct {
		Paths      map[string]map[string]any
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any
			}
		}
	}
	if err := yaml.Unmarshal(openapi, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Paths["/v1/admin/accounts/gone"]["get"] == nil {
		t.Error("openapi.yaml has no GET /v1/admin/accounts/gone")
	}
	for schema, of := range map[string]any{"GoneCount": goneCount{}, "CountedAccount": countedAccount{}} {
		var fields, properties []string
		for i := range reflect.TypeOf(of).NumField() {
			name, _, _ := strings.Cut(reflect.TypeOf(of).Field(i).Tag.Get("json"), ",")
			fields = append(fields, name)
		}
		for name := range doc.Components.Schemas[schema].Properties {
			properties = append(properties, name)
		}
		slices.Sort(fields)
		slices.Sort(properties)
		if !slices.Equal(fields, properties) {
			t.Errorf("openapi.yaml's %s has %v, the answer %v", schema, properties, fields)
		}
	}
}
