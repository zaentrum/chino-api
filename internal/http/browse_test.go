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
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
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
}

// 5.C1: the list of albums leaves the filters and the offset out, so what
// katalog-api counts is not the list that was asked for: no total.
func Test5C1ListOfAlbumsHasNoTotal(t *testing.T) {
	kat := newListCatalog(t, 57)
	is := newIssuer(t)
	h := filesRouter(t, is, kat.URL, nil)
	got := getList(t, h, bearerWith(t, is, "viewer-1", nil), "type=album&limit=2&offset=4&genre=Drama&title_contains=night")
	if got.Total != nil || len(got.Items) != 1 {
		t.Errorf("albums: %+v, want one item and no total", got)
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

// startedRouter is filesRouter for a server that starts (StartRouter).
func startedRouter(t *testing.T, is *issuer, katalogURL string) http.Handler {
	t.Helper()
	h, err := StartRouter(t.Context(), config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: katalogURL, StreamBaseURL: "http://chino-stream.invalid",
		ArtworkBaseURL: "http://katalog-manager.invalid", StreamSigningKey: signingKey}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// 5.C1: the server asks katalog-api for its features as it starts, before
// any client asks for /api/config.
func Test5C1CatalogFeaturesAreAskedAtTheStart(t *testing.T) {
	asked := make(chan string, 1)
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case asked <- r.URL.Path:
		default:
		}
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	t.Cleanup(kat.Close)
	startedRouter(t, newIssuer(t), kat.URL)
	select {
	case path := <-asked:
		if path != "/healthz" {
			t.Errorf("katalog-api was asked %s, want /healthz", path)
		}
	case <-time.After(5 * time.Second):
		t.Error("katalog-api was not asked")
	}
}

// 5.C23: a katalog-api that is not up yet as the server starts is asked again
// without a client asking, so the first /api/config says its features.
func Test5C23ACatalogNotUpAtTheStartIsAskedAgain(t *testing.T) {
	var asked atomic.Int32
	answered := make(chan struct{}, 1)
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) == 1 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"features":{"browse_filters":true}}`)
		select {
		case answered <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(kat.Close)
	h := startedRouter(t, newIssuer(t), kat.URL)
	select {
	case <-answered:
	case <-time.After(15 * time.Second):
		t.Fatal("katalog-api was not asked again")
	}
	// The answer is kept a moment after it was given.
	time.Sleep(200 * time.Millisecond)
	if f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil)); !f["browse_filters"] {
		t.Errorf("the first /api/config says %v", f)
	}
}

// 5.C1: a web app waits for /api/config as it starts, so a katalog-api that
// takes the connection and never answers does not delay it.
func Test5C1AppConfigDoesNotWaitForTheCatalog(t *testing.T) {
	kat := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(kat.Close)
	h := startedRouter(t, newIssuer(t), kat.URL)
	for range 3 {
		from := time.Now()
		f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		if took := time.Since(from); took > 500*time.Millisecond || f["browse_filters"] {
			t.Errorf("/api/config took %v and says browse_filters %v", took, f["browse_filters"])
		}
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
		answered := make(chan struct{}, 1)
		kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
				t.Errorf("%s: katalog-api was asked %s with %q", c.name, r.URL.Path, r.Header.Get("Authorization"))
			}
			_, _ = io.WriteString(w, c.healthz)
			answered <- struct{}{}
		}))
		t.Cleanup(kat.Close)
		h := startedRouter(t, is, kat.URL)
		select {
		case <-answered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: katalog-api was not asked", c.name)
		}
		// The answer is kept a moment after it was given.
		f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		for end := time.Now().Add(5 * time.Second); f["browse_filters"] != c.want && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
			f = featuresOf(t, do(h, http.MethodGet, "/api/config", nil))
		}
		if got, ok := f["browse_filters"]; !ok || got != c.want {
			t.Errorf("%s: features.browse_filters = %v (present %v), want %v", c.name, got, ok, c.want)
		}
	}
	f := featuresOf(t, do(startedRouter(t, is, "http://katalog-api.invalid"), http.MethodGet, "/api/config", nil))
	if got, ok := f["browse_filters"]; !ok || got {
		t.Errorf("no katalog-api: features.browse_filters = %v (present %v), want false", got, ok)
	}
}
