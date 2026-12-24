package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v2"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// asked is a request an upstream of the collections' tests got.
type asked struct {
	path, authorization, ifNoneMatch string
	query                            url.Values
}

// upstreamOf is an upstream that answers with answer and keeps what it got.
type upstreamOf struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []asked
}

func newUpstreamOf(t *testing.T, answer http.HandlerFunc) *upstreamOf {
	t.Helper()
	u := &upstreamOf{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.reqs = append(u.reqs, asked{r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("If-None-Match"), r.URL.Query()})
		u.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

// take is what the upstream got since the last take.
func (u *upstreamOf) take() []asked {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.reqs
	u.reqs = nil
	return out
}

// one is the one request the upstream got since the last take.
func (u *upstreamOf) one(t *testing.T) asked {
	t.Helper()
	got := u.take()
	if len(got) != 1 {
		t.Fatalf("%d requests upstream, want one: %+v", len(got), got)
	}
	return got[0]
}

// collectionsRouter is chino-api with katalog-api at katalogURL and
// katalog-manager at managerURL, keeping what it keeps in st (may be nil).
func collectionsRouter(t *testing.T, is *issuer, st *store.Store, katalogURL, managerURL string) http.Handler {
	t.Helper()
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: katalogURL, ArtworkBaseURL: managerURL, KatalogManagerURL: managerURL,
		StreamBaseURL: "http://chino-stream.invalid", StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// saysHeld is katalog-api saying that an answer is held to the libraries the
// request names, as it does on every route of its own, a 404 too.
func saysHeld(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("libraries") {
		w.Header().Set("X-Katalog-Held-To", "libraries")
	}
}

// jsonBody answers body as JSON.
func jsonBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

// The page and the collection katalog-api answers in these tests.
const (
	aPage = `{"collections":[
		{"id":"c-1","name":"Amber","count":3,"has_poster":true,"has_backdrop":false},
		{"id":"c-2","name":"Birch","count":2,"has_poster":false,"has_backdrop":true}],
		"total":7,"limit":2,"offset":4}`
	aCollection = `{"id":"c-1","name":"Amber","description":"Two films and a show","count":3,
		"has_poster":true,"has_backdrop":true,"items":[
		{"id":"f-2","type":"movie","title":"Second Lantern","year":2004,"duration_ms":60000},
		{"id":"f-1","type":"movie","title":"First Lantern","year":2001,"min_age":6},
		{"id":"s-1","type":"series","title":"Lantern Nights"}]}`
)

// collectionsKatalog answers aPage and aCollection, and 404 for another id.
func collectionsKatalog(t *testing.T) *upstreamOf {
	return newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		saysHeld(w, r)
		switch r.URL.EscapedPath() {
		case "/api/v1/collections":
			jsonBody(w, aPage)
		case "/api/v1/collections/c-1":
			jsonBody(w, aCollection)
		case "/api/v1/visible":
			jsonBody(w, `{"ids":["`+r.URL.Query().Get("ids")+`"]}`)
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	})
}

// The collections are asked of katalog-api as every list is: with the
// person's bearer and their rating cap and libraries, never the ones the
// request names, and with the page the request asks for.
func TestLC15TheCollectionsAreAskedForAsThePerson(t *testing.T) {
	is := newIssuer(t)
	kat := collectionsKatalog(t)
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	people := map[string]struct {
		claims         map[string]any
		cap, libraries []string
	}{
		"no limits": {nil, nil, nil},
		"a cap":     {map[string]any{auth.MaxRatingClaim: 12}, []string{"12"}, nil},
		"libraries": {map[string]any{auth.LibrariesClaim: []string{"kids", "music"}}, nil, []string{"kids,music"}},
		"both":      {map[string]any{auth.MaxRatingClaim: 6, auth.LibrariesClaim: []string{"kids"}}, []string{"6"}, []string{"kids"}},
		"no number": {map[string]any{auth.MaxRatingClaim: "twelve"}, []string{"0"}, nil},
		"no list":   {map[string]any{auth.LibrariesClaim: "films"}, nil, []string{""}},
	}
	for name, p := range people {
		bearer := "Bearer " + is.tokenWith(t, "kid-1", "chino", p.claims)
		for _, path := range []string{"/api/v1/collections", "/api/v1/collections/c-1"} {
			w := do(h, "GET", path+"?max_rating=99&libraries=films&sort=year&q=x", http.Header{"Authorization": {bearer}})
			if w.Code != http.StatusOK {
				t.Fatalf("%s, %s: %d %q", name, path, w.Code, w.Body)
			}
			got := kat.one(t)
			if got.path != "/api/v1/"+strings.TrimPrefix(path, "/api/v1/") || got.authorization != bearer {
				t.Errorf("%s, %s: asked %s with %q", name, path, got.path, got.authorization)
			}
			want := url.Values{}
			if p.cap != nil {
				want["max_rating"] = p.cap
			}
			if p.libraries != nil {
				want["libraries"] = p.libraries
			}
			if got.query.Encode() != want.Encode() {
				t.Errorf("%s, %s: asked %q, want %q", name, path, got.query.Encode(), want.Encode())
			}
		}
	}
	// Without a sign-in nothing is asked, and a stream token is none.
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	pass, _, err := signer.MintPass("kid-1", auth.Rights{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/collections", "/api/v1/collections/c-1",
		"/api/v1/collections?stream=" + pass, "/api/v1/collections/c-1?stream=" + pass} {
		if w := do(h, "GET", path, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a bearer: %d, want 401", path, w.Code)
		}
	}
	if got := kat.take(); len(got) != 0 {
		t.Errorf("asked without a sign-in: %+v", got)
	}
}

// The page is katalog-api's: its collections in its order, its counts, total,
// limit and offset, each collection with the address of each picture it has.
// The request's limit and offset go to katalog-api, which bounds them.
func TestLC15APageOfCollectionsIsKatalogsWithItsPictures(t *testing.T) {
	is := newIssuer(t)
	kat := collectionsKatalog(t)
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	person := bearerWith(t, is, "person-1", nil)
	for query, want := range map[string]string{
		"":                       "",
		"?limit=2&offset=4":      "limit=2&offset=4",
		"?limit=500":             "limit=500",
		"?limit=-1&offset=-3":    "limit=-1&offset=-3",
		"?limit=many&offset=1.5": "",
		"?limit=0&offset=0":      "",
	} {
		w := do(h, "GET", "/api/v1/collections"+query, person)
		if got := kat.one(t).query.Encode(); got != want {
			t.Errorf("%q: asked %q, want %q", query, got, want)
		}
		const answered = `{"collections":[` +
			`{"id":"c-1","name":"Amber","count":3,"has_poster":true,"has_backdrop":false,"poster_url":"/api/v1/collections/c-1/poster"},` +
			`{"id":"c-2","name":"Birch","count":2,"has_poster":false,"has_backdrop":true,"backdrop_url":"/api/v1/collections/c-2/backdrop"}],` +
			`"total":7,"limit":2,"offset":4}` + "\n"
		if w.Code != http.StatusOK || w.Body.String() != answered || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%q: %d %s", query, w.Code, w.Body)
		}
	}
}

// A collection is katalog-api's: its titles in its order, each with what a
// list's title carries. One the person is not given, and an id of none, are
// 404 alike.
func TestLC15ACollectionIsItsTitlesAsAListHasThem(t *testing.T) {
	is := newIssuer(t)
	kat := collectionsKatalog(t)
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	person := bearerWith(t, is, "person-1", nil)

	w := do(h, "GET", "/api/v1/collections/c-1", person)
	title := func(id, rest string) string {
		return `{"id":"` + id + `",` + rest + `"poster_url":"/api/v1/items/` + id + `/poster","backdrop_url":"/api/v1/items/` + id + `/backdrop"`
	}
	want := `{"id":"c-1","name":"Amber","description":"Two films and a show","count":3,"has_poster":true,"has_backdrop":true,` +
		`"poster_url":"/api/v1/collections/c-1/poster","backdrop_url":"/api/v1/collections/c-1/backdrop","items":[` +
		title("f-2", `"type":"movie","title":"Second Lantern","year":2004,"duration_ms":60000,`) + `},` +
		title("f-1", `"type":"movie","title":"First Lantern","year":2001,`) + `,"min_age":6},` +
		title("s-1", `"type":"series","title":"Lantern Nights",`) + `}]}` + "\n"
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Errorf("the collection: %d\n got %s\nwant %s", w.Code, w.Body, want)
	}
	for _, id := range []string{"c-hidden", "no-such", "x%3Flimit=1", "a%2Fb"} {
		w := do(h, "GET", "/api/v1/collections/"+id, person)
		if w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("%s: %d %q, want 404", id, w.Code, w.Body)
		}
	}
	// An id stays one part of the path asked for, whatever it holds.
	for _, got := range kat.take() {
		if rest, ok := strings.CutPrefix(got.path, "/api/v1/collections/"); !ok || strings.ContainsAny(rest, "/?") || got.query.Has("limit") {
			t.Errorf("asked %s ? %s", got.path, got.query.Encode())
		}
	}
	// No id is no collection, and is not the list's path.
	w = do(h, "GET", "/api/v1/collections/", person)
	if w.Code != http.StatusNotFound || len(kat.take()) != 0 {
		t.Errorf("no id: %d %q", w.Code, w.Body)
	}
}

// An answer of the catalog's for one collection that is none, {}, is no
// collection: 404, as for one there is not, and not an empty one.
func TestLC15AnAnswerThatIsNoCollectionIs404(t *testing.T) {
	is := newIssuer(t)
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		saysHeld(w, r)
		jsonBody(w, `{}`)
	})
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	for name, person := range map[string]http.Header{
		"no limits": bearerWith(t, is, "person-1", nil),
		"libraries": limitedTo(t, is, "kid-1", []string{"kids"}),
	} {
		w := do(h, "GET", "/api/v1/collections/c-1", person)
		if w.Code != http.StatusNotFound || w.Body.String() != "not found\n" ||
			!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%s: %d %q %q, want 404 not found", name, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
		kat.one(t)
	}
}

// A title of a collection says when the person watched it.
func TestLC15ACollectionsTitlesSayWhenTheyWereWatched(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	kat := collectionsKatalog(t)
	h := collectionsRouter(t, is, st, kat.URL, "http://katalog-manager.invalid")
	if err := st.MarkWatched(context.Background(), "person-1", "f-1"); err != nil {
		t.Fatal(err)
	}
	w := do(h, "GET", "/api/v1/collections/c-1", bearerWith(t, is, "person-1", nil))
	items, _ := answer(t, w)["items"].([]any)
	watched := map[string]bool{}
	for _, it := range items {
		m := it.(map[string]any)
		watched[m["id"].(string)] = m["watched_at"] != nil
	}
	if w.Code != http.StatusOK || !watched["f-1"] || watched["f-2"] || watched["s-1"] || len(watched) != 3 {
		t.Errorf("%d, watched %v, want f-1 alone: %s", w.Code, watched, w.Body)
	}
	// Another person's are not theirs.
	w = do(h, "GET", "/api/v1/collections/c-1", bearerWith(t, is, "person-2", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "watched_at") {
		t.Errorf("another person: %s", w.Body)
	}
}

// A film the person was shown in a collection is one they were shown in a
// list: it is marked watched while katalog-api does not answer (6.C28).
func TestLC15AFilmSeenInACollectionIsMarkedWhileTheCatalogIsDown(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	var down atomic.Bool
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		if down.Load() || r.URL.EscapedPath() != "/api/v1/collections/c-1" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		jsonBody(w, aCollection)
	})
	h := collectionsRouter(t, is, st, kat.URL, "http://katalog-manager.invalid")
	person := bearerWith(t, is, "person-1", nil)

	if w := do(h, "GET", "/api/v1/collections/c-1", person); w.Code != http.StatusOK {
		t.Fatalf("the collection: %d %s", w.Code, w.Body)
	}
	down.Store(true)
	if w := do(h, "POST", "/api/v1/me/items/f-2/watched", person); w.Code != http.StatusNoContent {
		t.Errorf("the mark: %d %q, want 204", w.Code, w.Body)
	}
}

// Behind a katalog-api from before the collections, which has the libraries
// and answers its routes 404: there is no collection, the page says the limit
// and offset katalog-api would, and a title is in none. No title fails for it.
func TestLC15BehindAKatalogWithoutCollectionsThereAreNone(t *testing.T) {
	is := newIssuer(t)
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		saysHeld(w, r)
		switch r.URL.Path {
		case "/api/v1/items/f-1": // it knows no include=collections, and ignores it
			jsonBody(w, `{"id":"f-1","type":"movie","title":"First Lantern"}`)
		case "/api/v1/visible":
			jsonBody(w, `{"ids":["f-1"]}`)
		default:
			http.Error(w, "404 page not found", http.StatusNotFound)
		}
	})
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	for name, person := range map[string]http.Header{
		"no limits": bearerWith(t, is, "person-1", nil),
		"libraries": limitedTo(t, is, "kid-1", []string{"kids"}),
	} {
		for query, page := range map[string]string{
			"":                    `"limit":50,"offset":0`,
			"?limit=20&offset=40": `"limit":20,"offset":40`,
			"?limit=200":          `"limit":200,"offset":0`,
			"?limit=201&offset=1": `"limit":50,"offset":1`,
			"?limit=-5&offset=-5": `"limit":50,"offset":0`,
		} {
			w := do(h, "GET", "/api/v1/collections"+query, person)
			if want := `{"collections":[],"total":0,` + page + "}\n"; w.Code != http.StatusOK || w.Body.String() != want {
				t.Errorf("%s, %q: %d %s, want %s", name, query, w.Code, w.Body, want)
			}
		}
		if w := do(h, "GET", "/api/v1/collections/c-1", person); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("%s, one: %d %q", name, w.Code, w.Body)
		}
		w := do(h, "GET", "/api/v1/items/f-1", person)
		if w.Code != http.StatusOK || answer(t, w)["title"] != "First Lantern" || strings.Contains(w.Body.String(), "collections") {
			t.Errorf("%s, the title: %d %s", name, w.Code, w.Body)
		}
	}
}

// A katalog-api from before the libraries would answer a person limited to
// some with every collection, and does not say it held its answer to theirs:
// nothing of it is served to them.
func TestLC15BehindAKatalogBeforeTheLibrariesALimitedPersonSeesNoCollection(t *testing.T) {
	is := newIssuer(t)
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/collections" {
			jsonBody(w, aPage)
			return
		}
		jsonBody(w, aCollection)
	})
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	person := limitedTo(t, is, "kid-1", []string{"kids"})
	for _, path := range []string{"/api/v1/collections", "/api/v1/collections/c-1"} {
		w := do(h, "GET", path, person)
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "Lantern") || strings.Contains(w.Body.String(), "Amber") {
			t.Errorf("%s: %d %s, want 502", path, w.Code, w.Body)
		}
		if w = do(h, "GET", path, bearerWith(t, is, "person-1", nil)); w.Code != http.StatusOK {
			t.Errorf("%s, no limits: %d %s", path, w.Code, w.Body)
		}
	}
}

// A katalog-api that fails or does not answer is 502, as for the other reads:
// the page as a list's code, one collection as a title's line. Nothing of
// what failed reaches the person.
func TestLC15AKatalogThatFailsIs502(t *testing.T) {
	is := newIssuer(t)
	const secret = "relation-of-katalog-db.internal"
	status := http.StatusInternalServerError
	body := secret
	kat := newUpstreamOf(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	person := bearerWith(t, is, "person-1", nil)
	check := func(what, url string) {
		t.Helper()
		h := collectionsRouter(t, is, nil, url, "http://katalog-manager.invalid")
		w := do(h, "GET", "/api/v1/collections", person)
		const code = `{"detail":"the catalog could not be read","error":"catalog unavailable","product":"chino"}` + "\n"
		if w.Code != http.StatusBadGateway || w.Body.String() != code {
			t.Errorf("%s, the page: %d %q", what, w.Code, w.Body)
		}
		w = do(h, "GET", "/api/v1/collections/c-1", person)
		if w.Code != http.StatusBadGateway || w.Body.String() != "catalog unavailable\n" {
			t.Errorf("%s, one: %d %q", what, w.Code, w.Body)
		}
	}
	for _, s := range []int{500, 503, 401, 400, 302} {
		status = s
		check(http.StatusText(s), kat.URL)
	}
	status, body = http.StatusOK, "<html>"+secret
	check("no JSON", kat.URL)
	check("gone", gone.URL)
}

// A title's detail says the collections it is in, as katalog-api sends them,
// and none where it sends none. Only the title's own route asks for them.
func TestLC15ATitlesDetailSaysItsCollections(t *testing.T) {
	is := newIssuer(t)
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		saysHeld(w, r)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/items/")
		collections := ""
		if id == "f-1" && strings.Contains(r.URL.Query().Get("include"), "collections") {
			collections = `,"collections":[{"id":"c-1","name":"Amber","count":3,"position":2},{"id":"c-2","name":"Birch","count":2,"position":1}]`
		}
		jsonBody(w, `{"id":"`+id+`","type":"movie","title":"First Lantern"`+collections+`}`)
	})
	h := collectionsRouter(t, is, nil, kat.URL, "http://katalog-manager.invalid")
	person := bearerWith(t, is, "person-1", nil)

	w := do(h, "GET", "/api/v1/items/f-1", person)
	const want = `"collections":[{"id":"c-1","name":"Amber","count":3,"position":2},{"id":"c-2","name":"Birch","count":2,"position":1}]`
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
		t.Errorf("the title: %d %s", w.Code, w.Body)
	}
	if got := kat.one(t).query.Get("include"); got != "genres,cast,subtitles,trailers,extras,segments,collections" {
		t.Errorf("the title asked include=%q", got)
	}
	if w = do(h, "GET", "/api/v1/items/f-2", person); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "collections") {
		t.Errorf("a title in none: %d %s", w.Code, w.Body)
	}
	kat.take()
	if w = do(h, "GET", "/api/v1/items/f-1/subtitles", person); w.Code != http.StatusOK {
		t.Errorf("the subtitles: %d %s", w.Code, w.Body)
	}
	if got := kat.one(t).query.Get("include"); strings.Contains(got, "collections") {
		t.Errorf("the subtitles list asks for collections: include=%q", got)
	}
}

// A collection's pictures are asked of katalog-manager with the request's own
// credential, which is who it answers: the bearer, the stream pass with the
// rights it carries, the bearer in the URL. Libraries a request names are not
// passed on. What katalog-manager answers 404, a picture the person is not
// given as one there is not, is 404.
func TestLC15ACollectionsPicturesAreAskedForAsThePerson(t *testing.T) {
	is := newIssuer(t)
	manager := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/artwork/collection/c-1/") {
			http.Error(w, "404 page of katalog-manager.internal", http.StatusNotFound)
			return
		}
		if r.Header.Get("If-None-Match") == `"seen"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "picture of "+strings.TrimPrefix(r.URL.Path, "/api/artwork/collection/"))
	})
	h := collectionsRouter(t, is, nil, "http://katalog-api.invalid", manager.URL)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	age := 12
	pass, _, err := signer.MintPass("kid-1", auth.Rights{Libraries: []string{"kids"}, MaxRating: &age}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bearer := limitedTo(t, is, "kid-1", []string{"kids"})
	token := strings.TrimPrefix(bearer.Get("Authorization"), "Bearer ")
	for _, kind := range []string{"poster", "backdrop"} {
		path := "/api/v1/collections/c-1/" + kind
		for _, c := range []struct {
			name, query, authorization, upstream string
			header                               http.Header
		}{
			{"a bearer", "", bearer.Get("Authorization"), "", bearer},
			{"a stream pass", "?stream=" + pass, "", "stream=" + pass, nil},
			{"a bearer in the URL", "?token=" + token, bearer.Get("Authorization"), "token=" + token, nil},
			{"a request that names libraries", "?libraries=films&stream=" + pass, "", "stream=" + pass, nil},
		} {
			w := do(h, "GET", path+c.query, c.header.Clone())
			if w.Code != http.StatusOK || w.Body.String() != "picture of c-1/"+kind || w.Header().Get("Content-Type") != "image/png" ||
				w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Errorf("%s with %s: %d %q %v", path, c.name, w.Code, w.Body, w.Header())
			}
			got := manager.one(t)
			if got.path != "/api/artwork/collection/c-1/"+kind || got.authorization != c.authorization || got.query.Encode() != c.upstream {
				t.Errorf("%s with %s: katalog-manager got %s %q ?%s", path, c.name, got.path, got.authorization, got.query.Encode())
			}
		}
		w := do(h, "GET", path+"?stream="+pass, http.Header{"If-None-Match": {`"seen"`}})
		if w.Code != http.StatusNotModified || manager.one(t).ifNoneMatch != `"seen"` {
			t.Errorf("%s, revalidated: %d %q", path, w.Code, w.Body)
		}
		w = do(h, "GET", "/api/v1/collections/c-hidden/"+kind+"?stream="+pass, nil)
		if w.Code != http.StatusNotFound || w.Body.String() != "Not Found\n" {
			t.Errorf("a %s the person is not given: %d %q, want 404", kind, w.Code, w.Body)
		}
		manager.take()
		if w = do(h, "GET", path, nil); w.Code != http.StatusUnauthorized || len(manager.take()) != 0 {
			t.Errorf("%s without a credential: %d %q", path, w.Code, w.Body)
		}
		for _, id := range []string{"a%2Fb", "a%3Fb", "%2E%2E", ""} {
			w = do(h, "GET", "/api/v1/collections/"+id+"/"+kind+"?stream="+pass, nil)
			if w.Code != http.StatusNotFound || len(manager.take()) != 0 {
				t.Errorf("the %s of %q: %d %q, want 404 and nothing asked", kind, id, w.Code, w.Body)
			}
		}
	}
}

// No cache several people share keeps a collection's picture: whatever
// katalog-manager says, it is for the caller alone, and varies by the bearer.
func TestLC15NoSharedCacheKeepsACollectionsPicture(t *testing.T) {
	is := newIssuer(t)
	said := ""
	manager := newUpstreamOf(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", said)
		_, _ = io.WriteString(w, "picture")
	})
	h := collectionsRouter(t, is, nil, "http://katalog-api.invalid", manager.URL)
	person := bearerWith(t, is, "person-1", nil)
	for upstream, want := range map[string]string{
		"private, max-age=604800": "private, max-age=604800",
		"public, max-age=604800":  "private, max-age=604800",
	} {
		said = upstream
		for _, kind := range []string{"poster", "backdrop"} {
			w := do(h, "GET", "/api/v1/collections/c-1/"+kind, person.Clone())
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != want || !variesByAuthorization(w.Header()) {
				t.Errorf("%s of %q: %d Cache-Control %q Vary %q", kind, upstream, w.Code, w.Header().Get("Cache-Control"), w.Header().Values("Vary"))
			}
		}
	}
}

// variesByAuthorization reports whether h's Vary names Authorization.
func variesByAuthorization(h http.Header) bool {
	return strings.Contains(strings.Join(h.Values("Vary"), ","), "Authorization")
}

// A collection's pictures take a pass as a title's do: a download's opens
// them whatever title it is for, and a play session's opens them without
// asking whether the session is alive, one that ran out being a 401.
func TestLC15ACollectionsPicturesTakeAPassAsATitlesDo(t *testing.T) {
	is := newIssuer(t)
	manager := newUpstreamOf(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "picture") })
	h := collectionsRouter(t, is, nil, "http://katalog-api.invalid", manager.URL)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	session := strings.Repeat("a", 32)
	download, err := signer.MintDownload("kid-1", session, castFilm, auth.Rights{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	playing, err := signer.MintSession("kid-1", session, auth.Rights{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ranOut, err := signer.MintSession("kid-1", session, auth.Rights{}, time.Now().Add(-5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"poster", "backdrop"} {
		path := "/api/v1/collections/c-1/" + kind + "?stream="
		for what, pass := range map[string]string{"a download's": download, "a play session's": playing} {
			if w := do(h, "GET", path+pass, nil); w.Code != http.StatusOK || manager.one(t).query.Get("stream") != pass {
				t.Errorf("%s with %s pass: %d %q", kind, what, w.Code, w.Body)
			}
		}
		if w := do(h, "GET", path+ranOut, nil); w.Code != http.StatusUnauthorized || len(manager.take()) != 0 {
			t.Errorf("%s with a pass that ran out: %d %q, want 401", kind, w.Code, w.Body)
		}
	}
}

// The API description names every collection route served, and the title's
// collections.
func TestLC15TheAPIDescriptionNamesTheCollectionRoutes(t *testing.T) {
	var doc struct {
		Paths      map[string]any `yaml:"paths"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(openapi, &doc); err != nil {
		t.Fatal(err)
	}
	h := collectionsRouter(t, newIssuer(t), nil, "http://katalog-api.invalid", "http://katalog-manager.invalid")
	served := 0
	for _, route := range everyRoute(t, h) {
		method, path, _ := strings.Cut(route, " ")
		if method == http.MethodOptions || !strings.Contains(path, "/collections") {
			continue
		}
		served++
		if doc.Paths[strings.TrimPrefix(path, "/api")] == nil {
			t.Errorf("openapi.yaml has no path for %s", route)
		}
	}
	if served != 4 {
		t.Errorf("%d collection routes, want 4", served)
	}
	if doc.Components.Schemas["Item"].Properties["collections"] == nil {
		t.Error("openapi.yaml: an Item has no collections")
	}
}
