package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// historyCatalog is a katalog-api that ranks as 5.C23's: movies m1, m2 (Ant,
// Zebra) and series s1, s2, s3 (Moth, Owl, Bee). s1 has two episodes and a
// special, s2 has forty, s3 a special and one episode. "hidden" titles are
// served to nobody. older answers a POST with 405.
type historyCatalog struct {
	*httptest.Server
	mu    sync.Mutex
	asked []string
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
	c := &historyCatalog{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.asked = append(c.asked, r.Method+" "+r.URL.RequestURI())
		c.mu.Unlock()
		if show, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/series/"), "/episodes"); ok {
			var eps []map[string]any
			for _, e := range historyEpisodes[show] {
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
		var body struct{ Viewings map[string]float64 }
		_ = json.NewDecoder(r.Body).Decode(&body)
		type title struct {
			id, name string
			times    float64
			watched  bool
		}
		var titles []title
		switch r.URL.Path {
		case "/api/v1/movies":
			for _, m := range [][2]string{{"m1", "Ant"}, {"m2", "Zebra"}, {"m3", "Unwatched"}} {
				n := body.Viewings[m[0]]
				titles = append(titles, title{m[0], m[1], n, n > 0})
			}
		case "/api/v1/series":
			for _, s := range [][2]string{{"s1", "Moth"}, {"s2", "Owl"}, {"s3", "Bee"}} {
				var sum, eps float64
				for _, e := range historyEpisodes[s[0]] {
					id, season, _ := strings.Cut(e, ":")
					if season != "0" {
						sum, eps = sum+body.Viewings[id], eps+1
					}
				}
				titles = append(titles, title{s[0], s[1], float64(int(sum/eps*10+0.5)) / 10, sum > 0})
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
		items := []map[string]any{}
		for _, v := range titles {
			items = append(items, map[string]any{"id": v.id, "title": v.name, "year": 2001, "times_watched": v.times})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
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
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, newHistoryCatalog(t, false).URL, st)
	y := time.Now().UTC().Year()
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
