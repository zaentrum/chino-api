package http

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// listCatalog is a katalog-api that answers every list with one title of a
// total, and keeps what it was last asked.
type listCatalog struct {
	*httptest.Server
	mu    sync.Mutex
	total int
	path  string
	query url.Values
}

func newListCatalog(t *testing.T, total int) *listCatalog {
	t.Helper()
	c := &listCatalog{total: total}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.path, c.query = r.URL.Path, r.URL.Query()
		items := `[{"id":"m1","type":"movie","title":"Night"}]`
		if c.total == 0 {
			items = `[]`
		}
		_, _ = io.WriteString(w, fmt.Sprintf(`{"items":%s,"total":%d,"limit":2,"offset":0}`, items, c.total))
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *listCatalog) asked() (string, url.Values) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path, c.query
}

// listAnswer is the answer of GET /api/v1/items; total nil where it has none.
type listAnswer struct {
	Items []struct {
		ID string `json:"id"`
	} `json:"items"`
	Total *int `json:"total"`
}

func getList(t *testing.T, h http.Handler, header http.Header, query string) listAnswer {
	t.Helper()
	w := do(h, http.MethodGet, "/api/v1/items?"+query, header)
	var out listAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%s: %d %q %v", query, w.Code, w.Body, err)
	}
	return out
}

// 5.C1: the list passes every genre, the title search, the order and the page
// on to katalog-api, and its total back, for each kind of title.
func Test5C1ListPassesTheFiltersAndTheTotal(t *testing.T) {
	kat := newListCatalog(t, 57)
	is := newIssuer(t)
	h := filesRouter(t, is, kat.URL, nil)
	viewer := bearerWith(t, is, "viewer-1", nil)
	for typ, path := range map[string]string{"movie": "/api/v1/movies", "series": "/api/v1/series", "episode": "/api/v1/episodes"} {
		got := getList(t, h, viewer, "type="+typ+"&genre=Drama&genre=&genre=Comedy&genre=Drama&title_contains=+The+Night+"+
			"&sort=rating&year_min=2000&limit=2&offset=4")
		if got.Total == nil || *got.Total != 57 || len(got.Items) != 1 {
			t.Errorf("%s: %+v, want one item of a total of 57", typ, got)
		}
		upstream, q := kat.asked()
		want := url.Values{"genre": {"Drama", "Comedy"}, "title_contains": {"The Night"}, "sort": {"rating"},
			"year_min": {"2000"}, "limit": {"2"}, "offset": {"4"}}
		if upstream != path || q.Encode() != want.Encode() {
			t.Errorf("%s: katalog-api was asked %s?%s, want %s?%s", typ, upstream, q.Encode(), path, want.Encode())
		}
	}
	// One genre, and no title search: as before.
	getList(t, h, viewer, "type=movie&genre=Sci-Fi+%26+Fantasy&title_contains=+++")
	if _, q := kat.asked(); !slices.Equal(q["genre"], []string{"Sci-Fi & Fantasy"}) || q.Has("title_contains") {
		t.Errorf("one genre: %v", q)
	}
	// Albums have no filters; their total is passed on too.
	if got := getList(t, h, viewer, "type=album&limit=2"); got.Total == nil || *got.Total != 57 {
		t.Errorf("albums: %+v", got)
	}
}

// 5.C1: a total of none is 0, not left out; beside unwatched, whose list is
// not what katalog-api counts, there is no total.
func Test5C1ListTotalOfNoneAndOfUnwatched(t *testing.T) {
	is := newIssuer(t)
	viewer := bearerWith(t, is, "viewer-1", nil)
	none := newListCatalog(t, 0)
	if got := getList(t, filesRouter(t, is, none.URL, nil), viewer, "type=movie&title_contains=zzz"); got.Total == nil || *got.Total != 0 {
		t.Errorf("no match: %+v, want total 0", got)
	}
	some := newListCatalog(t, 57)
	if got := getList(t, filesRouter(t, is, some.URL, nil), viewer, "type=movie&unwatched=true&limit=2"); got.Total != nil {
		t.Errorf("unwatched: total %d, want none", *got.Total)
	}
}

// 5.C1: at most 64 genres and 200 characters of the title search are passed
// on.
func Test5C1ListBoundsGenresAndTitleSearch(t *testing.T) {
	v := url.Values{"title_contains": {strings.Repeat("é", 250)}}
	for i := range 80 {
		v.Add("genre", fmt.Sprint("g", i))
	}
	got := buildBrowseFilter(httptest.NewRequest(http.MethodGet, "/api/v1/items?"+v.Encode(), nil))
	if len(got["genre"]) != 64 || got["genre"][63] != "g63" {
		t.Errorf("genres: %d %q", len(got["genre"]), got["genre"])
	}
	if got.Get("title_contains") != strings.Repeat("é", 200) {
		t.Errorf("title_contains: %d bytes", len(got.Get("title_contains")))
	}
}

// 5.C1: /api/config says features.browse_filters only where the katalog-api
// behind it says it takes the filters; it asks it without a bearer.
func Test5C1AppConfigSaysWhetherTheCatalogTakesTheFilters(t *testing.T) {
	is := newIssuer(t)
	for _, c := range []struct {
		name, healthz string
		want          bool
	}{
		{"a katalog-api that takes them", `{"status":"ok","features":{"browse_filters":true}}`, true},
		{"an older katalog-api", `{"status":"ok"}`, false},
		{"one that says it does not", `{"status":"ok","features":{"browse_filters":false}}`, false},
	} {
		kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
				t.Errorf("%s: katalog-api was asked %s with %q", c.name, r.URL.Path, r.Header.Get("Authorization"))
			}
			_, _ = io.WriteString(w, c.healthz)
		}))
		t.Cleanup(kat.Close)
		f := featuresOf(t, do(filesRouter(t, is, kat.URL, nil), http.MethodGet, "/api/config", nil))
		if got, ok := f["browse_filters"]; !ok || got != c.want {
			t.Errorf("%s: features.browse_filters = %v (present %v), want %v", c.name, got, ok, c.want)
		}
	}
	f := featuresOf(t, do(filesRouter(t, is, "http://katalog-api.invalid", nil), http.MethodGet, "/api/config", nil))
	if got, ok := f["browse_filters"]; !ok || got {
		t.Errorf("no katalog-api: features.browse_filters = %v (present %v), want false", got, ok)
	}
}
