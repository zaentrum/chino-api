package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/katalog"
)

// historyCatalog is a katalog-api that ranks as 5.C23's: movies m1, m2 (Ant,
// Zebra) and series s1, s2, s3 (Moth, Owl, Bee). s1 has two episodes and a
// special, s2 has forty, s3 a special and one episode. "hidden" titles are
// served to nobody. It says the last viewings sent and how many titles were
// watched, unless noLast: a katalog-api from before that. older answers a POST
// with 405.
type historyCatalog struct {
	*httptest.Server
	noLast bool
	mu     sync.Mutex
	asked  []string
	// fail is a part of the paths answered 500; gone is shows whose episode
	// list is empty, as after a rescan.
	fail string
	gone map[string]bool
	// shows is id and title of the series, episodes their episodes.
	shows    [][2]string
	episodes map[string][]string
}

var historyEpisodes = map[string][]string{ // id:season
	"s1": {"e1a:1", "e1b:1", "x1:0"},
	"s2": func() (out []string) {
		for i := range 40 {
			out = append(out, fmt.Sprintf("e2-%d:1", i))
		}
		return
	}(),
	"s3": {"x3:0", "e3a:1"},
}

func newHistoryCatalog(t *testing.T, older bool) *historyCatalog {
	t.Helper()
	c := &historyCatalog{shows: [][2]string{{"s1", "Moth"}, {"s2", "Owl"}, {"s3", "Bee"}}, episodes: historyEpisodes}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.asked = append(c.asked, r.Method+" "+r.URL.RequestURI())
		fail, gone := c.fail, c.gone
		c.mu.Unlock()
		if fail != "" && strings.Contains(r.URL.Path, fail) {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		if show, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/series/"), "/episodes"); ok {
			eps := []map[string]any{}
			for _, e := range c.episodes[show] {
				if gone[show] {
					break
				}
				id, season, _ := strings.Cut(e, ":")
				n := 1
				if season == "0" {
					n = 0
				}
				eps = append(eps, map[string]any{"id": id, "type": "episode", "season_number": n})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": eps})
			return
		}
		if older && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Viewings map[string]float64
			ViewedAt map[string]time.Time `json:"viewed_at"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		type title struct {
			id, name string
			times    float64
			watched  bool
			last     time.Time
		}
		var titles []title
		switch r.URL.Path {
		case "/api/v1/movies":
			for _, m := range [][2]string{{"m1", "Ant"}, {"m2", "Zebra"}, {"m3", "Unwatched"}} {
				n := body.Viewings[m[0]]
				titles = append(titles, title{m[0], m[1], n, n > 0, body.ViewedAt[m[0]]})
			}
		case "/api/v1/series":
			for _, s := range c.shows {
				var sum, eps float64
				var last time.Time
				for _, e := range c.episodes[s[0]] {
					id, season, _ := strings.Cut(e, ":")
					if season != "0" {
						sum, eps = sum+body.Viewings[id], eps+1
						if at := body.ViewedAt[id]; at.After(last) {
							last = at
						}
					}
				}
				titles = append(titles, title{s[0], s[1], float64(int(sum/eps*10+0.5)) / 10, sum > 0, last})
			}
		default:
			http.NotFound(w, r)
			return
		}
		slices.SortFunc(titles, func(a, b title) int {
			switch {
			case a.watched != b.watched && a.watched, a.watched == b.watched && a.times > b.times:
				return -1
			case a.watched != b.watched, a.times < b.times:
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		items, watched := []map[string]any{}, 0
		for _, v := range titles {
			item := map[string]any{"id": v.id, "title": v.name, "year": 2001, "times_watched": v.times}
			if v.watched {
				watched++
				if !c.noLast && !v.last.IsZero() {
					item["last_viewed_at"] = v.last
				}
			}
			items = append(items, item)
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		page := items[min(offset, len(items)):]
		answer := map[string]any{"items": page[:min(limit, len(page))], "total": len(items)}
		if !c.noLast && body.ViewedAt != nil {
			answer["watched"] = watched
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(c.Close)
	return c
}

// historyOf is a most-watched answer as "count: id=times@day ...".
func historyOf(t *testing.T, h http.Handler, header http.Header, query string) string {
	t.Helper()
	w := do(h, http.MethodGet, "/api/v1/me/viewings/most-watched?"+query, header)
	var v struct {
		Count int `json:"count"`
		Items []struct {
			ID     string   `json:"id"`
			Title  string   `json:"title"`
			Year   int      `json:"year"`
			Poster string   `json:"poster_url"`
			Times  *float64 `json:"times_watched"`
			Last   string   `json:"last_watched_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK || v.Items == nil {
		t.Fatalf("%s: %d %q %v", query, w.Code, w.Body, err)
	}
	out := []string{}
	for _, i := range v.Items {
		if i.Title == "" || i.Year != 2001 || i.Poster == "" || i.Times == nil || len(i.Last) < 10 {
			t.Fatalf("%s: a row lacks a field: %s", query, w.Body)
		}
		out = append(out, fmt.Sprintf("%s=%v@%s", i.ID, *i.Times, i.Last[:10]))
	}
	return fmt.Sprintf("%d: %s", v.Count, strings.Join(out, " "))
}

// 16.C32: movies and shows by their viewings in the period, a show's number
// its average without the specials, ties by title, one entry each, with the
// last day in the period in the viewer's zone. Another account's viewings and
// titles the viewer is not served count for nothing.
func Test16C32MostWatchedRanksTheAccountsViewings(t *testing.T) {
	for name, noLast := range map[string]bool{"the catalog says the last viewings": false, "the episode lists do": true} {
		t.Run(name, func(t *testing.T) { rankTheAccountsViewings(t, noLast) })
	}
}

func rankTheAccountsViewings(t *testing.T, noLast bool) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat := newHistoryCatalog(t, false)
	kat.noLast = noLast
	h := filesRouter(t, is, kat.URL, st)
	setHistoryNow(t, "2026-06-15T12:00:00Z")
	y := 2026
	on := func(year int, rest string) string { return fmt.Sprintf("%d-%s", year, rest) }
	viewAt(t, dsn, "v1", [][2]string{
		{"m1", on(y-2, "05-01T10:00:00Z")},
		{"m2", on(y-1, "03-01T10:00:00Z")},
		{"m2", on(y-1, "12-31T23:30:00Z")}, // this year at +01:00
		{"e1a", on(y-1, "04-01T10:00:00Z")},
		{"e1a", on(y-1, "04-02T10:00:00Z")},
		{"e1b", on(y-1, "04-03T10:00:00Z")},
		{"x1", on(y-1, "06-01T10:00:00Z")},   // a special: neither counted nor the last day
		{"e2-0", on(y-1, "07-01T10:00:00Z")}, // 1 of 40: 0.0, still listed
		{"x3", on(y-1, "08-01T10:00:00Z")},   // specials alone: not listed
		{"hidden", on(y-1, "09-01T10:00:00Z")},
	})
	viewAt(t, dsn, "v2", [][2]string{{"m1", on(y-1, "05-01T10:00:00Z")}, {"e3a", on(y-1, "05-01T10:00:00Z")}})
	user := bearerWith(t, is, "v1", nil)
	day := func(year int, md string) string { return "@" + on(year, md) }

	all := "4: m2=2" + day(y-1, "12-31") + " s1=1.5" + day(y-1, "04-03") +
		" m1=1" + day(y-2, "05-01") + " s2=0" + day(y-1, "07-01")
	for _, c := range []struct{ query, want string }{
		{"tz=UTC", all},
		{"period=all_time&kind=all&tz=UTC", all},
		{"kind=movies&tz=UTC", "2: m2=2" + day(y-1, "12-31") + " m1=1" + day(y-2, "05-01")},
		{"kind=shows&tz=UTC", "2: s1=1.5" + day(y-1, "04-03") + " s2=0" + day(y-1, "07-01")},
		{"period=last_year&tz=UTC", "3: m2=2" + day(y-1, "12-31") + " s1=1.5" + day(y-1, "04-03") + " s2=0" + day(y-1, "07-01")},
		{"period=this_year&tz=UTC", "0: "},
		{"period=this_year&" + tz("Europe/Zurich"), "1: m2=1" + day(y, "01-01")},
		{"period=last_year&" + tz("Europe/Zurich"), "3: s1=1.5" + day(y-1, "04-03") + " m2=1" + day(y-1, "03-01") + " s2=0" + day(y-1, "07-01")},
		{"tz=UTC&limit=2&offset=1", "4: s1=1.5" + day(y-1, "04-03") + " m1=1" + day(y-2, "05-01")},
		{"tz=UTC&offset=9", "4: "},
	} {
		if got := historyOf(t, h, user, c.query); got != c.want {
			t.Errorf("%s: %q, want %q", c.query, got, c.want)
		}
	}
	// Equal numbers go by title, across the kinds too: Ant, Moth, Zebra.
	viewAt(t, dsn, "v3", [][2]string{{"m2", "2020-01-01T10:00:00Z"}, {"e1a", "2020-01-02T10:00:00Z"},
		{"e1b", "2020-01-03T10:00:00Z"}, {"m1", "2020-01-04T10:00:00Z"}})
	want := "3: m1=1@2020-01-04 s1=1@2020-01-03 m2=1@2020-01-01"
	if got := historyOf(t, h, bearerWith(t, is, "v3", nil), "tz=UTC"); got != want {
		t.Errorf("ties: %q, want %q", got, want)
	}
	if got := historyOf(t, h, bearerWith(t, is, "nobody", nil), "tz=UTC"); got != "0: " {
		t.Errorf("no history: %q", got)
	}
	for _, q := range []string{"", "tz=Nowhere", "tz=UTC&period=2025", "tz=UTC&period=all_time&period=all_time", "tz=UTC&kind=music"} {
		if w := do(h, http.MethodGet, "/api/v1/me/viewings/most-watched?"+q, user); w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", q, w.Code, w.Body)
		}
	}
}

// 16.C32: a capped viewer's cap goes with the ranking and the episode lists,
// and behind an older katalog-api the list is 501, never one of another order.
func Test16C32MostWatchedAsksWithTheCapAndSaysAnOlderCatalog(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	viewAt(t, dsn, "v1", [][2]string{{"e1a", "2020-01-02T10:00:00Z"}})
	kat := newHistoryCatalog(t, false)
	kat.noLast = true // so that episode lists are asked too
	historyOf(t, filesRouter(t, is, kat.URL, st), bearerWith(t, is, "v1", 12), "tz=UTC")
	kat.mu.Lock()
	for _, asked := range kat.asked {
		if strings.Contains(asked, "/api/v1/") && !strings.Contains(asked, "max_rating=12") {
			t.Errorf("asked without the cap: %s", asked)
		}
	}
	kat.mu.Unlock()
	old := filesRouter(t, is, newHistoryCatalog(t, true).URL, st)
	if w := do(old, http.MethodGet, "/api/v1/me/viewings/most-watched?tz=UTC", bearerWith(t, is, "v1", nil)); w.Code != http.StatusNotImplemented {
		t.Errorf("older katalog-api: %d %s", w.Code, w.Body)
	}
}

// 16.C32: /api/config says features.history_most_watched only where the server
// keeps viewings and katalog-api ranks by them; an app offers the choice then.
func Test16C32AppConfigSaysWhetherTheHistoryRanks(t *testing.T) {
	is := newIssuer(t)
	st := testStore(t)
	for _, c := range []struct {
		older, want bool
	}{{false, true}, {true, false}} {
		h := filesRouter(t, is, newRankingCatalog(t, c.older).URL, st)
		f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		for end := time.Now().Add(5 * time.Second); !f["browse_filters"] && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
			f = featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		}
		if got, ok := f["history_most_watched"]; !ok || got != c.want {
			t.Errorf("older %v: features %v", c.older, f)
		}
	}
}

func setHistoryNow(t *testing.T, at string) {
	t.Helper()
	now, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	historyNow = func() time.Time { return now }
	t.Cleanup(func() { historyNow = time.Now })
}

// seriesAsked is how many episode lists were asked since the last call.
func (c *historyCatalog) seriesAsked() (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, asked := range c.asked {
		if strings.Contains(asked, "/episodes") {
			n++
		}
	}
	c.asked = nil
	return n
}

// 16.C32: in the last hour of a year in UTC, this year is already the next one
// for a viewer east of it.
func Test16C32MostWatchedYearIsTheViewersAtTheTurn(t *testing.T) {
	setHistoryNow(t, "2026-12-31T23:30:00Z")
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newHistoryCatalog(t, false).URL, st)
	viewAt(t, dsn, "v1", [][2]string{{"m1", "2026-06-01T10:00:00Z"}, {"m2", "2026-12-31T23:10:00Z"}})
	user := bearerWith(t, is, "v1", nil)
	for query, want := range map[string]string{
		"period=this_year&tz=UTC":                 "2: m1=1@2026-06-01 m2=1@2026-12-31",
		"period=this_year&" + tz("Europe/Zurich"): "1: m2=1@2027-01-01",
		"period=last_year&" + tz("Europe/Zurich"): "1: m1=1@2026-06-01",
	} {
		if got := historyOf(t, h, user, query); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
}

// manyShows is a catalog of total series t0.., zero-padded, of one episode each, and views
// the viewings of the first n.
func manyShows(t *testing.T, total, n int) (*historyCatalog, [][2]string) {
	t.Helper()
	c := newHistoryCatalog(t, false)
	c.shows, c.episodes = nil, map[string][]string{}
	var views [][2]string
	for i := range total {
		id := fmt.Sprintf("t%0*d", len(fmt.Sprint(total-1)), i)
		c.shows = append(c.shows, [2]string{id, "Show " + id})
		c.episodes[id] = []string{id + "e:1"}
		if i < n {
			views = append(views, [2]string{id + "e", "2020-01-02T10:00:00Z"})
		}
	}
	return c, views
}

// 16.C32: a first page with many watched shows makes two catalog requests, one
// for the movies and one for the shows, and no episode list; the count is of
// every watched title, and a page further down reads the ranking that far.
func Test16C32MostWatchedAPageMakesAFixedNumberOfCatalogRequests(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat, views := manyShows(t, 460, 450)
	viewAt(t, dsn, "v1", append(views, [2]string{"m1", "2020-01-03T10:00:00Z"}))
	h := filesRouter(t, is, kat.URL, st)
	user := bearerWith(t, is, "v1", nil)
	requests := func() (n int, asked []string) {
		kat.mu.Lock()
		defer kat.mu.Unlock()
		for _, a := range kat.asked {
			if strings.Contains(a, "/api/v1/movies") || strings.Contains(a, "/api/v1/series") {
				asked = append(asked, a)
			}
		}
		kat.asked = nil
		return len(asked), asked
	}
	for _, c := range []struct {
		query, first, last string
		requests           int
	}{
		// m1, "Ant", is before every "Show".
		{"tz=UTC", "451: m1=1@2020-01-03 t000=1@2020-01-02 ", " t058=1@2020-01-02", 2},
		{"tz=UTC&kind=shows", "450: t000=1@2020-01-02 ", " t059=1@2020-01-02", 2},
		{"tz=UTC&kind=movies", "1: m1=1@2020-01-03", "", 1},
		{"tz=UTC&offset=300&limit=2", "451: t299=1@2020-01-02 ", " t300=1@2020-01-02", 3},
		{"tz=UTC&offset=450", "451: t449=1@2020-01-02", "", 4},
		{"tz=UTC&offset=9223372036854775807", "451: ", "", 4},
	} {
		got := historyOf(t, h, user, c.query)
		if !strings.HasPrefix(got, c.first) || !strings.HasSuffix(got, c.last) {
			t.Errorf("%s: %q, want %q...%q", c.query, got, c.first, c.last)
		}
		if n, asked := requests(); n != c.requests {
			t.Errorf("%s: %d catalog requests, want %d: %.300q", c.query, n, c.requests, asked)
		}
	}
}

// 16.C32: behind a katalog-api that says no last viewings, more shows than are asked at once are all listed; their episode
// lists are asked once for the pages, again for other limits, and not at all
// where the viewings are movies'. A show whose episodes are gone since it was
// ranked is skipped, and those below it stay.
func Test16C32MostWatchedManyShows(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat, views := manyShows(t, 20, 14)
	kat.noLast = true
	viewAt(t, dsn, "v1", views)
	viewAt(t, dsn, "films", [][2]string{{"m1", "2020-01-02T10:00:00Z"}})
	h := filesRouter(t, is, kat.URL, st)
	user := bearerWith(t, is, "v1", nil)
	if got := historyOf(t, h, user, "tz=UTC&limit=200"); !strings.HasPrefix(got, "14: t00=1@") || !strings.Contains(got, " t13=1@") {
		t.Errorf("all shows: %q", got)
	}
	if n := kat.seriesAsked(); n != 18 { // three batches of six
		t.Errorf("%d episode lists asked, want 18", n)
	}
	historyOf(t, h, user, "tz=UTC&offset=6")
	if n := kat.seriesAsked(); n != 0 {
		t.Errorf("the next page asked %d episode lists", n)
	}
	historyOf(t, h, bearerWith(t, is, "v1", 12), "tz=UTC")
	if n := kat.seriesAsked(); n != 18 {
		t.Errorf("another cap asked %d episode lists, want its own 18", n)
	}
	for _, kind := range []string{"all", "shows"} {
		historyOf(t, h, bearerWith(t, is, "films", nil), "tz=UTC&kind="+kind)
		if n := kat.seriesAsked(); n != 0 {
			t.Errorf("movies alone, kind %s: %d episode lists asked", kind, n)
		}
	}
	kat.mu.Lock()
	kat.gone = map[string]bool{"t02": true}
	kat.mu.Unlock()
	got := historyOf(t, filesRouter(t, is, kat.URL, st), user, "tz=UTC")
	if !strings.HasPrefix(got, "13: ") || strings.Contains(got, "t02=") || !strings.Contains(got, " t13=1@") {
		t.Errorf("a show gone since it was ranked: %q", got)
	}
}

// 16.C32: a catalog that fails a ranking or an episode list is 502.
func Test16C32MostWatchedIs502WhereTheCatalogFails(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	viewAt(t, dsn, "v1", [][2]string{{"e1a", "2020-01-02T10:00:00Z"}})
	for _, part := range []string{"/movies", "/api/v1/series", "/episodes"} {
		kat := newHistoryCatalog(t, false)
		kat.fail, kat.noLast = part, true
		w := do(filesRouter(t, is, kat.URL, st), http.MethodGet, "/api/v1/me/viewings/most-watched?tz=UTC", bearerWith(t, is, "v1", nil))
		if w.Code != http.StatusBadGateway {
			t.Errorf("%s fails: %d %s", part, w.Code, w.Body)
		}
	}
}

// 16.C32: movies and shows of one number go by title as a title sort orders
// them: an accented letter beside its letter, and case no matter.
func Test16C32MostWatchedTiesCollateAccentedTitles(t *testing.T) {
	once := 1.0
	row := func(title string) mostWatchedRow {
		return mostWatchedRow{Item: katalog.Item{Title: title, TimesWatched: &once}}
	}
	var got []string
	for _, r := range mergeRanked(
		[]mostWatchedRow{row("apfel"), row("Élan"), row("Zug")},
		[]mostWatchedRow{row("Ärmel"), row("eben"), row("Über")}) {
		got = append(got, r.Title)
	}
	if want := "apfel Ärmel eben Élan Über Zug"; strings.Join(got, " ") != want {
		t.Errorf("%q, want %q", strings.Join(got, " "), want)
	}
}
