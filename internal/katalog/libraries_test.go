package katalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/auth"
)

// libraryCatalog is a katalog-api that holds an answer to the libraries of
// its request and says so, or, where old, one from before the libraries: it
// answers with every title and says nothing. A title is of the library in, and
// each of the client's calls is answered.
func libraryCatalog(t *testing.T, in map[string]string, old bool) (srv *httptest.Server, queries *[]url.Values) {
	t.Helper()
	queries = &[]url.Values{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		*queries = append(*queries, q)
		_, limited := q["libraries"]
		if limited && !old {
			w.Header().Set("X-Katalog-Held-To", "libraries")
		}
		if r.URL.Path != "/api/v1/visible" {
			_, _ = io.WriteString(w, `{"id":"x","type":"movie","items":[],"people":[],"genres":[],"episodes":[]}`)
			return
		}
		var out []string
		for _, id := range strings.Split(q.Get("ids"), ",") {
			if library, there := in[id]; there && (old || !limited || slices.Contains(strings.Split(q.Get("libraries"), ","), library)) {
				out = append(out, `"`+id+`"`)
			}
		}
		_, _ = io.WriteString(w, `{"ids":[`+strings.Join(out, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, queries
}

// Every catalog request for a person limited to some libraries names them,
// one for a person of none names none of them, and one for any other person
// says nothing of libraries.
func TestEveryCatalogRequestCarriesTheLibraries(t *testing.T) {
	up, queries := libraryCatalog(t, nil, false)
	calls := map[string]func(c *Client, ctx context.Context) error{
		"search": func(c *Client, ctx context.Context) error {
			_, err := c.Search(ctx, "tok", SearchOpts{Query: "a"})
			return err
		},
		"kinds": func(c *Client, ctx context.Context) error {
			_, err := c.Kinds(ctx, "tok", []string{"k1"})
			return err
		},
	}
	for path, call := range catalogCalls {
		calls[path] = call
	}
	for name, call := range calls {
		for _, tc := range []struct {
			ctx  context.Context
			want []string
		}{
			{context.Background(), nil},
			{auth.WithMaxRating(context.Background(), 12), nil},
			{auth.WithLibraries(context.Background(), []string{"shows", "kids"}), []string{"kids,shows"}},
			{auth.WithLibraries(context.Background(), nil), []string{""}},
		} {
			*queries = nil
			if err := call(New(up.URL), tc.ctx); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(*queries) == 0 {
				t.Fatalf("%s asked nothing", name)
			}
			for _, q := range *queries {
				if got, there := q["libraries"]; !slices.Equal(got, tc.want) || there != (tc.want != nil) {
					t.Errorf("%s: libraries %q (there: %v), want %q", name, got, there, tc.want)
				}
			}
		}
	}
}

// A katalog-api from before the libraries answers a person limited to some
// with every title: nothing of it is taken, on any call. Every other person is
// served as before.
func TestAnOlderKatalogServesALimitedPersonNothing(t *testing.T) {
	up, _ := libraryCatalog(t, map[string]string{"m1": "movies"}, true)
	kids := auth.WithLibraries(context.Background(), []string{"kids"})
	for path, call := range catalogCalls {
		if err := call(New(up.URL), kids); !errors.Is(err, errNotHeld) {
			t.Errorf("%s for a limited person: %v, want errNotHeld", path, err)
		}
		if err := call(New(up.URL), auth.WithLibraries(context.Background(), nil)); !errors.Is(err, errNotHeld) {
			t.Errorf("%s for a person of no library: %v, want errNotHeld", path, err)
		}
		if err := call(New(up.URL), auth.WithMaxRating(context.Background(), 12)); err != nil {
			t.Errorf("%s for a person with a cap alone: %v", path, err)
		}
		if err := call(New(up.URL), context.Background()); err != nil {
			t.Errorf("%s for a person without limits: %v", path, err)
		}
	}
	if ok, err := New(up.URL).VisibleOne(context.Background(), auth.Limits{Libraries: []string{"kids"}}, "m1"); ok || !errors.Is(err, errNotHeld) {
		t.Errorf("a title of another library: %v %v, want errNotHeld", ok, err)
	}
}

// What is kept for a person of some libraries is given to nobody of others,
// and to a person of the same ones whatever their order.
func TestAnAnswerIsKeptForItsLibrariesAlone(t *testing.T) {
	up, queries := libraryCatalog(t, map[string]string{"m1": "movies", "k1": "kids"}, false)
	c := New(up.URL)
	twelve := 12
	for _, tc := range []struct {
		name   string
		limits auth.Limits
		want   string
		asks   int
	}{
		{"movies", auth.Limits{Libraries: []string{"movies"}}, "m1", 1},
		{"kids", auth.Limits{Libraries: []string{"kids"}}, "k1", 1},
		{"kids, again", auth.Limits{Libraries: []string{"kids"}}, "k1", 0},
		{"both", auth.Limits{Libraries: []string{"movies", "kids"}}, "m1 k1", 1},
		{"both, the other way round", auth.Limits{Libraries: []string{"kids", "movies"}}, "m1 k1", 0},
		{"none", auth.Limits{Libraries: []string{}}, "", 1},
		{"kids at 12", auth.Limits{MaxRating: &twelve, Libraries: []string{"kids"}}, "k1", 1},
		{"12 alone", auth.Limits{MaxRating: &twelve}, "m1 k1", 1},
	} {
		*queries = nil
		got, err := c.Visible(context.Background(), tc.limits, []string{"m1", "k1"})
		if err != nil || strings.Join(got, " ") != tc.want || len(*queries) != tc.asks {
			t.Errorf("%s: %q %v, asked %d times; want %q, asked %d times", tc.name, got, err, len(*queries), tc.want, tc.asks)
		}
	}
}

// A client's own libraries are taken out of a query passed on, however they
// are written, and the rest of it stays as it was.
func TestWithoutLibraries(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                 "",
		"stream=a%3Bb&w=300":               "stream=a%3Bb&w=300",
		"libraries=movies":                 "",
		"libraries":                        "",
		"stream=t&libraries=movies&w=300":  "stream=t&w=300",
		"libraries=a&w=1&libraries=b":      "w=1",
		"librarie%73=movies&w=1":           "w=1",
		"%6Cibraries=movies;kids&w=1":      "w=1",
		"mylibraries=a&w=libraries":        "mylibraries=a&w=libraries",
		"w=%zz&libraries=%zz&x":            "w=%zz&x",
		"Libraries=other-name-stays&w=1+2": "Libraries=other-name-stays&w=1+2",
	} {
		if got := withoutLibraries(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
}

// An upstream's answer about a title goes on for the caller alone, with or
// without a body, and says so once where the upstream says it already; a
// person's portrait, which everyone is served, goes on as it came.
func TestATitlesAnswerIsKeptByNoSharedCache(t *testing.T) {
	for _, tc := range []struct{ path, cache, said, want, vary string }{
		{"/api/artwork/m1/poster", "public, max-age=604800", "", "private, max-age=604800", "Authorization"},
		{"/api/artwork/m1/poster", "max-age=60, Public", "", "max-age=60, private", "Authorization"},
		{"/api/play/m1/v0/seg-00001.m4s", "no-store", "", "no-store", "Authorization"},
		{"/api/play/m1/master.m3u8", "", "", "", "Authorization"},
		{"/api/play/m1/master.m3u8", "private, max-age=60", "Authorization", "private, max-age=60", "Authorization"},
		{"/api/play/m1/master.m3u8", "", "Accept-Encoding, authorization", "", "Accept-Encoding, authorization"},
		{"/api/play/m1/master.m3u8", "", "*", "", "*"},
		{"/api/play/m1/master.m3u8", "", "Accept-Encoding", "", "Accept-Encoding | Authorization"},
		{"/api/play/m1/master.m3u8", "", "X-Authorization", "", "X-Authorization | Authorization"},
		{"/api/artwork/person/p1/profile", "public, max-age=604800", "", "public, max-age=604800", ""},
		{"/api/artwork/person/p1/profile", "", "Accept-Encoding", "", "Accept-Encoding"},
	} {
		for _, status := range []int{http.StatusOK, http.StatusNotModified} {
			header := map[string]string{"Content-Type": "image/jpeg"}
			if tc.cache != "" {
				header["Cache-Control"] = tc.cache
			}
			if tc.said != "" {
				header["Vary"] = tc.said
			}
			body := "picture"
			if status == http.StatusNotModified {
				body = ""
			}
			w := proxied(answering(t, status, header, body), tc.path)
			vary := strings.Join(w.Header().Values("Vary"), " | ")
			if w.Code != status || w.Header().Get("Cache-Control") != tc.want || vary != tc.vary {
				t.Errorf("%s, %d %q, Vary %q: %d Cache-Control %q, Vary %q; want %q, %q", tc.path, status, tc.cache, tc.said,
					w.Code, w.Header().Get("Cache-Control"), vary, tc.want, tc.vary)
			}
		}
	}
}
