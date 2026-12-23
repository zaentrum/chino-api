package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/store"
)

// showCatalog is a katalog-api of one series, "show", with the episodes of
// codes (as filed takes them). A viewer capped at an age is not listed the
// episodes of hidden. broken fails the episode list alone, down every
// request.
type showCatalog struct {
	*recorder
	broken, down atomic.Bool
}

func newShowCatalog(t *testing.T, hidden []string, codes ...string) *showCatalog {
	t.Helper()
	eps := filed("show", codes...)
	c := &showCatalog{}
	c.recorder = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		var body any
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/")
		switch {
		case c.down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		case path == "visible":
			body = map[string]any{"ids": strings.Split(r.URL.Query().Get("ids"), ",")}
		case path == "series/show/episodes":
			if c.broken.Load() {
				http.Error(w, "broken", http.StatusInternalServerError)
				return
			}
			list := []fileEpisode{}
			for _, e := range eps {
				if r.URL.Query().Get("max_rating") == "" || !slices.Contains(hidden, e.ID) {
					list = append(list, e)
				}
			}
			body = map[string]any{"items": list}
		case path == "items/show":
			body = map[string]string{"id": "show", "type": "series", "title": "Series"}
		default:
			i := slices.IndexFunc(eps, func(e fileEpisode) bool { return "items/"+e.ID == path })
			if i < 0 {
				http.NotFound(w, r)
				return
			}
			body = eps[i]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	return c
}

// showKept is what the database keeps of user: "id=viewings" for each of ids,
// with a * on each that is marked.
func showKept(t *testing.T, dsn, user string, ids ...string) string {
	t.Helper()
	var out []string
	for _, id := range ids {
		views, mark := viewingTimes(t, dsn, user, id)
		s := fmt.Sprintf("%s=%d", id, len(views))
		if mark != "" {
			s += "*"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

var showCodes = []string{"S00E01", "S01E01", "S01E02-E03", "S02E01"}

var showIDs = []string{"show", "s00e01", "s01e01", "s01e02", "s01e03", "s02e01"}

func markShow(t *testing.T, h http.Handler, method string, header http.Header, day string, want int) {
	t.Helper()
	body, query := "", ""
	if day != "" {
		body, query = `{"watched_on":"`+day+`"}`, "?tz="+url.QueryEscape("Europe/Zurich")
	}
	if w := send(h, method, "/api/v1/me/items/show/watched"+query, header, body); w.Code != want {
		t.Fatalf("%s show %s: %d %s, want %d", method, day, w.Code, w.Body, want)
	}
}

// 6.C28: a mark of a show is one of every episode, specials and those of one
// file too, at the chosen day; an episode already marked gets no viewing and
// keeps its mark; the show gets its mark and no viewing. Marked again, every
// episode gets a viewing. Taken off, no episode keeps the mark and each keeps
// its viewings.
func Test6C28AShowsMarkIsItsEpisodes(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, showCodes...).URL, st)
	user := bearerWith(t, is, "v1", nil)
	kept := func() string { return showKept(t, dsn, "v1", showIDs...) }

	if w := send(h, "POST", "/api/v1/me/items/s01e01/watched?tz=UTC", user, `{"watched_on":"2026-03-01"}`); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	markShow(t, h, "POST", user, "2026-06-15", http.StatusNoContent)
	if got, want := kept(), "show=0* s00e01=1* s01e01=1* s01e02=1* s01e03=1* s02e01=1*"; got != want {
		t.Fatalf("marked: %s, want %s", got, want)
	}
	for id, at := range map[string]string{"show": "2026-06-15T10:00:00Z", "s00e01": "2026-06-15T10:00:00Z", "s01e01": "2026-03-01T12:00:00Z"} {
		if _, mark := viewingTimes(t, dsn, "v1", id); mark != at {
			t.Errorf("%s's mark: %s, want %s", id, mark, at)
		}
	}

	markShow(t, h, "POST", user, "2026-01-10", http.StatusNoContent)
	if got, want := kept(), "show=0* s00e01=2* s01e01=2* s01e02=2* s01e03=2* s02e01=2*"; got != want {
		t.Fatalf("marked again: %s, want %s", got, want)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "s02e01"); views[0] != "2026-01-10T11:00:00Z" || mark != "2026-06-15T10:00:00Z" {
		t.Errorf("an earlier day: %v, mark %s", views, mark)
	}

	markShow(t, h, "DELETE", user, "", http.StatusNoContent)
	if got, want := kept(), "show=0 s00e01=2 s01e01=2 s01e02=2 s01e03=2 s02e01=2"; got != want {
		t.Fatalf("taken off: %s, want %s", got, want)
	}
	// Marked anew: no episode is marked, so each gets a viewing.
	markShow(t, h, "POST", user, "", http.StatusNoContent)
	if got, want := kept(), "show=0* s00e01=3* s01e01=3* s01e02=3* s01e03=3* s02e01=3*"; got != want {
		t.Fatalf("marked anew: %s, want %s", got, want)
	}
}

// 6.C28: mark again with Today, the plain call, adds a viewing to an episode
// that was marked by playing it too; a first mark does not. A mark sent with
// its age reaches the episodes at that age.
func Test6C28MarkAgainAddsToPlayedEpisodes(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, "S01E01", "S01E02").URL, st)
	user := bearerWith(t, is, "v1", nil)
	if w := send(h, "POST", "/api/v1/items/s01e01/progress", user, `{"position_sec":1300,"duration_sec":1300}`); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for i, want := range []string{"show=0* s01e01=1* s01e02=1*", "show=0* s01e01=2* s01e02=2*"} {
		markShow(t, h, "POST", user, "", http.StatusNoContent)
		ageShowMarks(t, dsn)
		if got := showKept(t, dsn, "v1", "show", "s01e01", "s01e02"); got != want {
			t.Errorf("plain mark %d: %s, want %s", i+1, got, want)
		}
	}

	other := bearerWith(t, is, "v2", nil)
	before := dbNow(t, dsn)
	if w := send(h, "POST", "/api/v1/me/items/show/watched", other, `{"played_ms_ago":3600000}`); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for _, id := range []string{"show", "s01e02"} {
		_, mark := viewingTimes(t, dsn, "v2", id)
		if mark >= before.UTC().Format("2006-01-02T15:04:05Z") {
			t.Errorf("%s marked an hour ago: %s", id, mark)
		}
	}
}

// 6.C28: only the episodes katalog-api lists for the viewer are marked, and
// only theirs are taken off.
func Test6C28ALimitedViewersShowIsTheEpisodesItSees(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, []string{"s02e01"}, "S01E01", "S02E01").URL, st)
	kid := bearerWith(t, is, "kid", 12)
	kept := func() string { return showKept(t, dsn, "kid", "show", "s01e01", "s02e01") }

	markShow(t, h, "POST", kid, "", http.StatusNoContent)
	if got, want := kept(), "show=0* s01e01=1* s02e01=0"; got != want {
		t.Fatalf("marked: %s, want %s", got, want)
	}
	if err := st.MarkWatched(context.Background(), "kid", "s02e01"); err != nil {
		t.Fatal(err)
	}
	markShow(t, h, "DELETE", kid, "", http.StatusNoContent)
	if got, want := kept(), "show=0 s01e01=1 s02e01=1*"; got != want {
		t.Fatalf("taken off: %s, want %s", got, want)
	}
}

// 6.C28: all or nothing. Where katalog-api does not say what the title is or
// which episodes it has, the answer is 502 and nothing changes; and where the
// database refuses one episode, none is written.
func Test6C28AShowIsMarkedWholeOrNotAtAll(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat := newShowCatalog(t, nil, showCodes...)
	user := bearerWith(t, is, "v1", nil)
	none := "show=0 s00e01=0 s01e01=0 s01e02=0 s01e03=0 s02e01=0"
	all := "show=0* s00e01=1* s01e01=1* s01e02=1* s01e03=1* s02e01=1*"
	kept := func() string { return showKept(t, dsn, "v1", showIDs...) }
	failing := func(method, want string) {
		t.Helper()
		for _, f := range []*atomic.Bool{&kat.broken, &kat.down} {
			f.Store(true)
			// A new router: nothing of the catalog is kept.
			markShow(t, filesRouter(t, is, kat.URL, st), method, user, "", http.StatusBadGateway)
			f.Store(false)
			if got := kept(); got != want {
				t.Errorf("%s with the catalog failing: %s, want %s", method, got, want)
			}
		}
	}

	failing("POST", none)

	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `ALTER TABLE watched_history ADD CONSTRAINT refuse CHECK (item_id <> 's02e01')`); err != nil {
		t.Fatal(err)
	}
	h := filesRouter(t, is, kat.URL, st)
	w := send(h, "POST", "/api/v1/me/items/show/watched", user, "")
	if w.Code < 500 {
		t.Fatalf("a refused row: %d %s", w.Code, w.Body)
	}
	if got := kept(); got != none {
		t.Errorf("after a refused row: %s, want %s", got, none)
	}
	if _, err := c.Exec(ctx, `ALTER TABLE watched_history DROP CONSTRAINT refuse`); err != nil {
		t.Fatal(err)
	}
	markShow(t, h, "POST", user, "", http.StatusNoContent)
	failing("DELETE", all)
}

// 6.C28: a mark and its taking off at once leave the show and its episodes
// alike.
func Test6C28AMarkAndAnUnmarkAtOnceAgree(t *testing.T) {
	st, dsn := testStoreAt(t)
	ctx := context.Background()
	eps := []string{"a", "b", "c"}
	for round := range 20 {
		var wg sync.WaitGroup
		for _, write := range []func() error{
			func() error { return st.MarkShowWatched(ctx, "v1", "show", eps, store.MarkTime{}) },
			func() error { return st.UnmarkShowWatched(ctx, "v1", "show", eps) },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := write(); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		marked, err := st.WatchedAtBatch(ctx, "v1", append([]string{"show"}, eps...))
		if err != nil {
			t.Fatal(err)
		}
		if len(marked) != 0 && len(marked) != 4 {
			t.Fatalf("round %d: %v; %s", round, marked, showKept(t, dsn, "v1", "show", "a", "b", "c"))
		}
	}
}

// 6.C28: a show of many episodes is marked and taken off in one request each,
// and the watched list's pages give each title once though all share a time.
func Test6C28ALargeShow(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var codes []string
	for season := 1; season <= 12; season++ {
		for n := 1; n <= 99; n++ {
			codes = append(codes, fmt.Sprintf("S%02dE%02d", season, n))
		}
	}
	h := filesRouter(t, is, newShowCatalog(t, nil, codes...).URL, st)
	user := bearerWith(t, is, "v1", nil)
	markShow(t, h, "POST", user, "2026-06-15", http.StatusNoContent)

	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	count := func(table string) (n int) {
		if err := c.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = 'v1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if marks, views := count("watched_history"), count("viewings"); marks != len(codes)+1 || views != len(codes) {
		t.Fatalf("%d marks and %d viewings, want %d and %d", marks, views, len(codes)+1, len(codes))
	}
	seen := map[string]bool{}
	for offset := 0; offset <= len(codes); offset += 200 {
		rows, err := st.ListWatched(ctx, "v1", 200, offset)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			seen[r.ItemID] = true
		}
	}
	if len(seen) != len(codes)+1 {
		t.Errorf("the pages gave %d titles, want %d", len(seen), len(codes)+1)
	}
	markShow(t, h, "DELETE", user, "", http.StatusNoContent)
	if n := count("watched_history"); n != 0 {
		t.Errorf("%d marks left", n)
	}
}

// 6.C28: an episode one is in the middle of leaves Continue Watching once its
// show is marked, and no next episode takes its place; the episodes of the
// show read as watched.
func Test6C28AMarkedShowLeavesContinueWatching(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, "S01E01", "S01E02").URL, st)
	user := bearerWith(t, is, "v1", nil)
	if w := send(h, "POST", "/api/v1/items/s01e01/progress", user, `{"position_sec":600,"duration_sec":1300}`); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	cards := func() string {
		w := do(h, "GET", "/api/v1/me/continue-watching", user)
		b, _ := io.ReadAll(w.Body)
		var v struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("%d %s", w.Code, b)
		}
		var ids []string
		for _, i := range v.Items {
			ids = append(ids, i.ID)
		}
		return strings.Join(ids, " ")
	}
	if got := cards(); got != "s01e01" {
		t.Fatalf("before: %q", got)
	}
	markShow(t, h, "POST", user, "", http.StatusNoContent)
	if got := cards(); got != "" {
		t.Errorf("after: %q, want none", got)
	}
	w := do(h, "GET", "/api/v1/series/show/episodes", user)
	if n := strings.Count(w.Body.String(), `"watched_at"`); n != 2 {
		t.Errorf("watched episodes: %d, %s", n, w.Body)
	}
}

// ageShowMarks makes every show's mark a minute older as a request, so that
// the next one is not taken for its retry.
func ageShowMarks(t *testing.T, dsn string) {
	t.Helper()
	dbExec(t, dsn, `UPDATE watched_history SET show_asked_at = show_asked_at - interval '1 minute'`)
}

func dbExec(t *testing.T, dsn, sql string, args ...any) {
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

// 6.C28: the same mark of a show again within seconds, a retry after a lost
// answer, adds no viewing; another day, or the same later, is mark again.
func Test6C28ARetriedMarkAddsNothing(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, "S01E01", "S01E02").URL, st)
	user := bearerWith(t, is, "v1", nil)
	kept := func() string { return showKept(t, dsn, "v1", "show", "s01e01", "s01e02") }
	once, twice := "show=0* s01e01=1* s01e02=1*", "show=0* s01e01=2* s01e02=2*"

	for _, day := range []string{"", "2026-06-15"} {
		dbExec(t, dsn, `DELETE FROM watched_history`)
		dbExec(t, dsn, `DELETE FROM viewings`)
		markShow(t, h, "POST", user, day, http.StatusNoContent)
		markShow(t, h, "POST", user, day, http.StatusNoContent)
		if got := kept(); got != once {
			t.Errorf("%q retried: %s, want %s", day, got, once)
		}
		ageShowMarks(t, dsn)
		markShow(t, h, "POST", user, day, http.StatusNoContent)
		markShow(t, h, "POST", user, day, http.StatusNoContent)
		if got := kept(); got != twice {
			t.Errorf("%q marked again and retried: %s, want %s", day, got, twice)
		}
	}
	markShow(t, h, "POST", user, "2026-01-10", http.StatusNoContent)
	if got, want := kept(), "show=0* s01e01=3* s01e02=3*"; got != want {
		t.Errorf("another day at once: %s, want %s", got, want)
	}
}

// 6.C28: an episode already marked and since started again leaves Continue
// Watching with its show's mark, whatever the day, and gets no viewing.
func Test6C28ARewatchedEpisodeLeavesContinueWatching(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, "S01E01").URL, st)
	user := bearerWith(t, is, "v1", nil)
	if err := st.MarkWatched(context.Background(), "v1", "s01e01"); err != nil {
		t.Fatal(err)
	}
	if w := send(h, "POST", "/api/v1/items/s01e01/progress", user, `{"position_sec":600,"duration_sec":1300}`); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/api/v1/me/continue-watching", user); !strings.Contains(w.Body.String(), `"s01e01"`) {
		t.Fatalf("before: %s", w.Body)
	}
	markShow(t, h, "POST", user, "2026-06-15", http.StatusNoContent)
	if w := do(h, "GET", "/api/v1/me/continue-watching", user); strings.Contains(w.Body.String(), `"s01e01"`) {
		t.Errorf("after: %s", w.Body)
	}
	if got, want := showKept(t, dsn, "v1", "show", "s01e01"), "show=0* s01e01=1*"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// 6.C28: a show marked before its episodes were (its mark alone) is a marked
// show: marking it is mark again, a viewing for every episode, and taking the
// mark off takes its own. Nothing is added to it until then.
func Test6C28AShowMarkedAloneBeforeIsMarkedAgain(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newShowCatalog(t, nil, "S01E01", "S01E02").URL, st)
	user := bearerWith(t, is, "v1", nil)
	kept := func() string { return showKept(t, dsn, "v1", "show", "s01e01", "s01e02") }
	if err := st.MarkWatched(context.Background(), "v1", "show"); err != nil {
		t.Fatal(err)
	}
	dbExec(t, dsn, `DELETE FROM viewings`) // as the mark of a show has none
	if got, want := kept(), "show=0* s01e01=0 s01e02=0"; got != want {
		t.Fatalf("before: %s, want %s", got, want)
	}
	markShow(t, h, "POST", user, "", http.StatusNoContent)
	if got, want := kept(), "show=0* s01e01=1* s01e02=1*"; got != want {
		t.Errorf("marked: %s, want %s", got, want)
	}
	markShow(t, h, "DELETE", user, "", http.StatusNoContent)
	if got, want := kept(), "show=0 s01e01=1 s01e02=1"; got != want {
		t.Errorf("taken off: %s, want %s", got, want)
	}
}

// 6.C28: a movie never played that the viewer was shown, by its page or in a
// list, is marked and unmarked while katalog-api does not answer; a show so
// shown is refused, as its episodes are not known.
func Test6C28AShownMovieIsMarkedWhileTheCatalogIsDown(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var down atomic.Bool
	kat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.URL.Path == "/api/v1/items/m1":
			_, _ = io.WriteString(w, `{"id":"m1","type":"movie","title":"Film"}`)
		case r.URL.Path == "/api/v1/items", r.URL.Path == "/api/v1/movies":
			_, _ = io.WriteString(w, `{"items":[{"id":"m2","type":"movie","title":"Film"},{"id":"show","type":"series","title":"Series"}],"total":2}`)
		default:
			http.NotFound(w, r)
		}
	})
	h := filesRouter(t, is, kat.URL, st)
	user := bearerWith(t, is, "v1", nil)
	for _, path := range []string{"/api/v1/items/m1", "/api/v1/items"} {
		if w := do(h, "GET", path, user); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	down.Store(true)
	for _, id := range []string{"m1", "m2"} {
		if w := do(h, "POST", "/api/v1/me/items/"+id+"/watched", user); w.Code != http.StatusNoContent {
			t.Fatalf("POST %s: %d %s", id, w.Code, w.Body)
		}
		if got := showKept(t, dsn, "v1", id); got != id+"=1*" {
			t.Errorf("POST: %s", got)
		}
		if w := do(h, "DELETE", "/api/v1/me/items/"+id+"/watched", user); w.Code != http.StatusNoContent {
			t.Fatalf("DELETE %s: %d %s", id, w.Code, w.Body)
		}
		if got := showKept(t, dsn, "v1", id); got != id+"=1" {
			t.Errorf("DELETE: %s", got)
		}
	}
	markShow(t, h, "POST", user, "", http.StatusBadGateway)
	if got := showKept(t, dsn, "v1", "show"); got != "show=0" {
		t.Errorf("a show: %s", got)
	}
}
