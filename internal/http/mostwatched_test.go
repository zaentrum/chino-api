package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/store"
)

// rankingCatalog is a katalog-api that answers a POST of a list with one title
// watched and one not, or, older, with 405; it keeps what it was last asked.
type rankingCatalog struct {
	*httptest.Server
	mu           sync.Mutex
	method, path string
	query        url.Values
	body         map[string]any
}

func newRankingCatalog(t *testing.T, older bool) *rankingCatalog {
	t.Helper()
	c := &rankingCatalog{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.URL.Path == "/healthz" {
			if older {
				_, _ = io.WriteString(w, `{"status":"ok","features":{"browse_filters":true}}`)
			} else {
				_, _ = io.WriteString(w, `{"status":"ok","features":{"browse_filters":true,"most_watched":true}}`)
			}
			return
		}
		c.method, c.path, c.query, c.body = r.Method, r.URL.Path, r.URL.Query(), nil
		if r.Method == http.MethodPost {
			if older {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&c.body)
			_, _ = io.WriteString(w, `{"items":[{"id":"m1","type":"movie","title":"Night","times_watched":1.5},`+
				`{"id":"m2","type":"movie","title":"Day","times_watched":0}],"total":7}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"m2","type":"movie","title":"Day"}],"total":7}`)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *rankingCatalog) asked() (string, url.Values, map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.method + " " + c.path, c.query, c.body
}

func watchedTwiceByMeOnceByAnother(t *testing.T) *store.Store {
	t.Helper()
	st := testStore(t)
	ctx := context.Background()
	for _, w := range []struct{ user, item string }{{"viewer-1", "m1"}, {"viewer-1", "m1"}, {"viewer-2", "m1"}, {"viewer-2", "m3"}} {
		if err := st.MarkWatched(ctx, w.user, w.item); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func rankedAnswer(t *testing.T, h http.Handler, header http.Header, query string) map[string]any {
	t.Helper()
	w := do(h, http.MethodGet, "/api/v1/items?"+query, header)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%s: %d %q %v", query, w.Code, w.Body, err)
	}
	return out
}

// timesOf is the items' ids with their times_watched, "-" where one has none.
func timesOf(answer map[string]any) string {
	var out []string
	for _, v := range answer["items"].([]any) {
		item := v.(map[string]any)
		n := "-"
		if x, ok := item["times_watched"]; ok {
			b, _ := json.Marshal(x)
			n = string(b)
		}
		out = append(out, item["id"].(string)+"="+n)
	}
	return strings.Join(out, " ")
}

// The two sorts send the viewings of the account, or of all accounts, with the
// list's filters, page and the viewer's cap, and answer each title's number,
// 0 too, and the total.
func Test5C23MostWatchedSendsTheViewingsAndSaysTheNumbers(t *testing.T) {
	st := watchedTwiceByMeOnceByAnother(t)
	kat := newRankingCatalog(t, false)
	is := newIssuer(t)
	h := filesRouter(t, is, kat.URL, st)
	viewer := bearerWith(t, is, "viewer-1", 12)
	for _, c := range []struct {
		sort, typ, path string
		views           map[string]any
	}{
		// The marks of one test are one viewing for each call.
		{"watched_by_me", "movie", "POST /api/v1/movies", map[string]any{"m1": 2.0}},
		{"watched_here", "series", "POST /api/v1/series", map[string]any{"m1": 3.0, "m3": 1.0}},
	} {
		got := rankedAnswer(t, h, viewer, "type="+c.typ+"&sort="+c.sort+"&genre=Drama&title_contains=ni&year_min=2000&limit=2&offset=4")
		if timesOf(got) != "m1=1.5 m2=0" || got["total"] != 7.0 {
			t.Errorf("%s: %v", c.sort, got)
		}
		asked, q, sent := kat.asked()
		want := url.Values{"genre": {"Drama"}, "title_contains": {"ni"}, "year_min": {"2000"},
			"limit": {"2"}, "offset": {"4"}, "max_rating": {"12"}}
		if asked != c.path || q.Encode() != want.Encode() {
			t.Errorf("%s: katalog-api was asked %s?%s, want %s?%s", c.sort, asked, q.Encode(), c.path, want.Encode())
		}
		if !reflect.DeepEqual(sent, map[string]any{"viewings": c.views}) {
			t.Errorf("%s: sent %v, want the viewings %v alone", c.sort, sent, c.views)
		}
	}
}

// With unwatched the account's marked titles are left out by katalog-api, so
// the offset is its, and there is no total.
func Test5C23MostWatchedUnwatchedLeavesTheMarkedOut(t *testing.T) {
	st := watchedTwiceByMeOnceByAnother(t)
	kat := newRankingCatalog(t, false)
	is := newIssuer(t)
	h := filesRouter(t, is, kat.URL, st)
	got := rankedAnswer(t, h, bearerWith(t, is, "viewer-1", nil), "sort=watched_here&unwatched=true&limit=2&offset=4")
	_, q, sent := kat.asked()
	if _, total := got["total"]; total || q.Get("offset") != "4" || q.Get("limit") != "2" ||
		!reflect.DeepEqual(sent["exclude"], []any{"m1"}) {
		t.Errorf("%v: asked %v with %v", got, q, sent)
	}
}

// A list of another kind, and one of a server that keeps nothing, is in title
// order with no number.
func Test5C23MostWatchedOfMoviesAndShowsAlone(t *testing.T) {
	kat := newRankingCatalog(t, false)
	is := newIssuer(t)
	viewer := bearerWith(t, is, "viewer-1", nil)
	for _, c := range []struct {
		st    *store.Store
		query string
	}{
		{watchedTwiceByMeOnceByAnother(t), "type=episode&sort=watched_here"},
		{nil, "type=movie&sort=watched_here"},
	} {
		got := rankedAnswer(t, filesRouter(t, is, kat.URL, c.st), viewer, c.query)
		asked, q, _ := kat.asked()
		if !strings.HasPrefix(asked, "GET ") || q.Has("sort") || timesOf(got) != "m2=-" {
			t.Errorf("%s: %v, asked %s %v", c.query, got, asked, q)
		}
	}
}

// Behind an older katalog-api the list is the title order's, its total with it,
// also with unwatched, and no number is said.
func Test5C23MostWatchedBehindAnOlderKatalog(t *testing.T) {
	st := watchedTwiceByMeOnceByAnother(t)
	kat := newRankingCatalog(t, true)
	is := newIssuer(t)
	h := filesRouter(t, is, kat.URL, st)
	viewer := bearerWith(t, is, "viewer-1", nil)
	got := rankedAnswer(t, h, viewer, "type=movie&sort=watched_here&genre=Drama")
	asked, q, _ := kat.asked()
	if asked != "GET /api/v1/movies" || q.Has("sort") || q.Get("genre") != "Drama" || timesOf(got) != "m2=-" || got["total"] != 7.0 {
		t.Errorf("%v, asked %s %v", got, asked, q)
	}
	if got := rankedAnswer(t, h, viewer, "type=movie&sort=watched_by_me&unwatched=true"); timesOf(got) != "m2=-" {
		t.Errorf("unwatched: %v", got)
	}
}

// /api/config says features.most_watched only where the server keeps viewings
// and katalog-api ranks by them.
func Test5C23AppConfigSaysWhetherTheListsRank(t *testing.T) {
	is := newIssuer(t)
	st := testStore(t)
	for _, c := range []struct {
		name  string
		older bool
		st    *store.Store
		want  bool
	}{
		{"ranks and keeps", false, st, true},
		{"older katalog-api", true, st, false},
		{"no database", false, nil, false},
	} {
		h := filesRouter(t, is, newRankingCatalog(t, c.older).URL, c.st)
		// browse_filters turning true says katalog-api's answer is in.
		f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		for end := time.Now().Add(5 * time.Second); !f["browse_filters"] && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
			f = featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		}
		if got, ok := f["most_watched"]; !ok || got != c.want || !f["browse_filters"] {
			t.Errorf("%s: features %v, want most_watched %v", c.name, f, c.want)
		}
	}
}
