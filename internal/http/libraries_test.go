package http

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// How a route holds a person limited to some libraries to them: each of these
// is proved by a test over every route that names it, and a route that names
// none says why it needs none.
const (
	byTitle   = "the title gate"         // TestEveryRouteOfOneTitleIs404ForATitleOfAnotherLibrary
	byList    = "a list held to them"    // TestEveryListIsAsOfACatalogWithoutTheOtherLibraries
	byCast    = "the cast session's own" // TestACastIsHeldToTheSendersLibraries
	byOpening = "the opening"            // TestAPlaySessionIsHeldToTheLibraries
	byEvents  = "the notes' filter"      // TestTheLiveNotesNameNoTitleOfAnotherLibrary
	byManager = "katalog-manager's own"  // TestLC15ACollectionsPicturesAreAskedForAsThePerson
	byNaming  = "the catalog's naming"   // Test14C11ATitleThePersonMayNotSeeIsNotNamed
)

// libraryRoute is how one route is held to the libraries (held, one of the
// above), or why it is not (open). asks are what the proof of a list asks of
// it, in place of its own path.
type libraryRoute struct {
	held, open string
	asks       []string
}

const (
	noTitle     = "answers nothing of a title"
	ownRow      = "takes a number of the person's own row, and answers nothing of its title"
	adminsAlone = "for an admin, whom no library limits, and who sees what others play"
	portraits   = "a portrait is of a person, not of a title, and is served to everyone, as under a cap"
	noQuestion  = "a preflight is answered alike for every path, before a title is looked at"
	portals     = "portal-api's answer, passed on: nothing of the catalog's"
)

// libraryRoutes is every route chino-api serves but those of one title held by
// the gate and those of a cast session's title, which are recognised by their
// path (libraryRouteOf). A route that is neither, and has no line here, fails
// TestEveryRouteIsHeldToTheLibrariesOrSaysWhyNot.
var libraryRoutes = map[string]libraryRoute{
	"GET /api/healthz":      {open: noTitle},
	"GET /api/openapi.yaml": {open: noTitle},
	"GET /api/config":       {open: noTitle},
	"GET /metrics":          {open: "counts of requests by route: " + noTitle},
	"GET /.well-known/zaentrum-capability-v2.json": {open: "names routes for zae: " + noTitle},

	"GET /api/v1/me":             {open: noTitle},
	"DELETE /api/v1/me":          {open: noTitle},
	"GET /api/v1/me/settings":    {open: noTitle},
	"PATCH /api/v1/me/settings":  {open: noTitle},
	"PUT /api/v1/me/lock":        {open: noTitle},
	"POST /api/v1/me/lock/check": {open: noTitle},
	"POST /api/v1/me/stream-token": {
		open: "mints the pass that carries the libraries (TestTheStreamPassCarriesTheLibraries)"},
	"DELETE /api/v1/me/cast-sessions": {open: noTitle},
	"POST /api/v1/me/devices/connect": {held: byNaming},
	"POST /api/v1/me/devices/{ref}/ask": {
		open: "carries what one device of the person's asks of another, which opens a title as any player does, and " + noTitle},
	"POST /api/v1/me/devices/asks/{askId}": {open: noTitle},

	"POST /api/v1/play/sessions": {held: byOpening},
	"POST /api/v1/play/sessions/{sessionId}/beat": {
		open: "says what the person's own player plays, and answers nothing of a title"},
	"DELETE /api/v1/play/sessions/{sessionId}": {open: noTitle},
	"POST /api/v1/play/sessions/{sessionId}/take": {
		open: "moves the person's own stream of a title to a session whose opening was held to it, and answers a place and a state alone"},

	"GET /api/v1/items":  {held: byList, asks: []string{"/items?limit=50", "/items?q=a&limit=50", "/items?type=series", "/items?type=movie&genre=zz-genre"}},
	"GET /api/v1/search": {held: byList, asks: []string{"/search?q=a", "/search?q=a&types=episode&people=0"}},
	"GET /api/v1/genres": {held: byList},

	"GET /api/v1/collections": {held: byList},
	"GET /api/v1/collections/{id}": {held: byList,
		asks: []string{"/collections/c-mixed", "/collections/c-films", "/collections/c-one", "/collections/c-kids", "/collections/no-such"}},
	"GET /api/v1/collections/{id}/poster":       {held: byManager},
	"GET /api/v1/collections/{id}/backdrop":     {held: byManager},
	"OPTIONS /api/v1/collections/{id}/poster":   {open: noQuestion},
	"OPTIONS /api/v1/collections/{id}/backdrop": {open: noQuestion},

	"GET /api/v1/people": {held: byList, asks: []string{"/people?q=a"}},
	"GET /api/v1/people/{id}": {held: byList,
		asks: []string{"/people/k-person", "/people/zz-person", "/people/no-such-person"}},
	"POST /api/v1/me/available":            {held: byList},
	"GET /api/v1/me/continue-watching":     {held: byList},
	"GET /api/v1/me/watched":               {held: byList},
	"GET /api/v1/me/viewings/months":       {held: byList, asks: []string{"/me/viewings/months?tz=UTC", "/me/viewings/months?tz=UTC&kind=movies"}},
	"GET /api/v1/me/viewings":              {held: byList, asks: []string{"/me/viewings?tz=UTC&month={month}", "/me/viewings?tz=UTC&month={month}&kind=shows"}},
	"GET /api/v1/me/viewings/most-watched": {held: byList, asks: []string{"/me/viewings/most-watched?tz=UTC", "/me/viewings/most-watched?tz=UTC&kind=shows"}},
	"GET /api/v1/me/watchlists":            {held: byList, asks: []string{"/me/watchlists", "/me/watchlists?include=counts"}},
	"GET /api/v1/me/watchlists/memberships": {held: byList,
		asks: []string{"/me/watchlists/memberships?ids=zz-film,k-film,zz-ep,k-ep"}},
	"GET /api/v1/me/watchlists/{listId}": {held: byList, asks: []string{"/me/watchlists/{listId}", "/me/watchlists/{listId}?kind=movie"}},
	"GET /api/v1/me/watchlist":           {held: byList},
	"GET /api/v1/me/likes":               {held: byList},
	"GET /api/v1/play/packaged-ids":      {held: byList},
	"GET /api/v1/play/zap-feed":          {held: byList, asks: []string{"/play/zap-feed?limit=8"}},

	"PATCH /api/v1/me/viewings/{viewingId}":  {open: ownRow},
	"DELETE /api/v1/me/viewings/{viewingId}": {open: ownRow},
	"POST /api/v1/me/watchlists":             {open: noTitle},
	"PATCH /api/v1/me/watchlists/{listId}":   {open: noTitle},
	"DELETE /api/v1/me/watchlists/{listId}":  {open: noTitle},

	"GET /api/v1/subtitles/languages":                {open: "the instance's languages, the same for everyone: " + noTitle},
	"GET /api/v1/extensions":                         {open: portals},
	"GET /api/v1/notices":                            {open: portals},
	"POST /api/v1/notices/read-all":                  {open: portals},
	"POST /api/v1/notices/{noticeId}/read":           {open: portals},
	"DELETE /api/v1/notices/{noticeId}":              {open: portals},
	"POST /api/v1/feedback":                          {open: "takes what the person writes, and " + noTitle},
	"POST /api/v1/play/events":                       {open: "takes what the player says, and " + noTitle},
	"GET /api/v1/events":                             {held: byEvents},
	"GET /api/v1/people/{id}/profile":                {open: portraits},
	"OPTIONS /api/v1/people/{id}/profile":            {open: noQuestion},
	"OPTIONS /api/v1/play/packaged-ids":              {open: noQuestion},
	"OPTIONS /api/v1/play/zap-feed":                  {open: noQuestion},
	"POST /api/v1/cast/session":                      {held: byCast},
	"GET /api/v1/cast/session":                       {open: "names the title the session was opened for, by its id alone"},
	"DELETE /api/v1/cast/session":                    {open: noTitle},
	"POST /api/v1/cast/play/events":                  {open: "takes what the player says, and " + noTitle},
	"GET /api/v1/admin/play/sessions":                {open: adminsAlone},
	"GET /api/v1/admin/accounts/gone":                {open: adminsAlone},
	"DELETE /api/v1/admin/accounts/{sub}/gone":       {open: adminsAlone},
	"GET /api/v1/admin/accounts/{sub}/lock":          {open: adminsAlone},
	"DELETE /api/v1/admin/accounts/{sub}/lock":       {open: adminsAlone},
	"DELETE /api/v1/admin/accounts/{sub}/data":       {open: adminsAlone},
	"DELETE /api/v1/admin/accounts/{sub}/deleted":    {open: adminsAlone},
	"DELETE /api/v1/admin/play/sessions/{sessionId}": {open: adminsAlone},
}

// everyRoute is every route the router h serves, "METHOD /pattern".
func everyRoute(t *testing.T, h http.Handler) []string {
	t.Helper()
	var out []string
	err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out = append(out, method+" "+route)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// Every route is one the tests below prove is held to a person's libraries,
// or says why it is not: a route added without a decision fails here. A route
// of one title is one of titleRoutes, which the proof of the gate walks, and
// one of a cast session's title one of castRoutesOfATitle.
func TestEveryRouteIsHeldToTheLibrariesOrSaysWhyNot(t *testing.T) {
	is := newIssuer(t)
	h, _, _, _ := ratedRouter(t, is)
	ofATitle, ofACast := map[string]bool{}, map[string]bool{}
	for _, rt := range titleRoutes(t, h) {
		ofATitle[rt[0]+" "+rt[1]] = true
	}
	for _, rt := range castRoutesOfATitle(t, h) {
		ofACast[rt[0]+" "+rt[1]] = true
	}
	served := map[string]bool{}
	for _, route := range everyRoute(t, h) {
		served[route] = true
		line, there := libraryRoutes[route]
		inTitle := ofATitle[route] || ofACast[route] ||
			strings.HasPrefix(route, "OPTIONS ") && ofATitle["GET "+strings.TrimPrefix(route, "OPTIONS ")]
		switch {
		case inTitle && there:
			t.Errorf("%s is a route of one title, and has a line of its own", route)
		case !inTitle && !there:
			t.Errorf("%s has no line in libraryRoutes: say how it is held to a person's libraries, or why it is not", route)
		case there && (line.held == "") == (line.open == ""):
			t.Errorf("%s: held %q, open %q: want one of them", route, line.held, line.open)
		}
	}
	for route := range libraryRoutes {
		if !served[route] {
			t.Errorf("%s has a line in libraryRoutes and is not served", route)
		}
	}
}

// heldToLibraries is katalog-api's part in the tests: it says in w that an
// answer to r is held to the libraries r names, and reports whether a title
// of a library is one r may be served.
func heldToLibraries(w http.ResponseWriter, r *http.Request) (inTheirs func(library string) bool) {
	named, limited := r.URL.Query()["libraries"]
	if !limited {
		return func(string) bool { return true }
	}
	w.Header().Set("X-Katalog-Held-To", "libraries")
	return func(library string) bool { return slices.Contains(strings.Split(named[0], ","), library) }
}

// shelf is a title of the libraries' tests: its type, library, series, genre
// and the one person in it. Every title of the library films is zz-…, so that
// an answer that names one is found by it.
type shelf struct{ typ, library, parent, genre, person string }

// kidsTitles are the titles of the library kids, everyTitle those and the
// ones of films.
var (
	kidsTitles = map[string]shelf{
		"k-film": {"movie", "kids", "", "k-genre", "k-person"},
		"k-show": {"series", "kids", "", "k-genre", "k-person"},
		"k-ep":   {"episode", "kids", "k-show", "", ""},
	}
	everyTitle = map[string]shelf{
		"k-film": kidsTitles["k-film"], "k-show": kidsTitles["k-show"], "k-ep": kidsTitles["k-ep"],
		"zz-film": {"movie", "films", "", "zz-genre", "zz-person"},
		"zz-both": {"movie", "films", "", "k-genre", "k-person"},
		"zz-show": {"series", "films", "", "zz-genre", "zz-person"},
		"zz-ep":   {"episode", "films", "zz-show", "", ""},
	}
)

// shelfCollections are the catalog's collections, by name, each with its
// titles in order. A person is given one they may be served two titles of.
var shelfCollections = []struct {
	id     string
	titles []string
}{
	{"c-films", []string{"zz-film", "zz-both"}},
	{"c-kids", []string{"k-show", "k-film"}},
	{"c-mixed", []string{"zz-film", "k-film", "k-show"}},
	{"c-one", []string{"k-film", "zz-film"}},
}

// shelfKatalog is a katalog-api of titles, which holds a request to the
// libraries it names as katalog-api does; where old, one from before the
// libraries, which serves every title and says nothing.
func shelfKatalog(t *testing.T, titles map[string]shelf, old bool) *recorder {
	ids := make([]string, 0, len(titles))
	for id := range titles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		inTheirs := func(string) bool { return true }
		if !old {
			inTheirs = heldToLibraries(w, r)
		}
		may := func(id string) bool { s, there := titles[id]; return there && inTheirs(s.library) }
		some := func(want func(id string, s shelf) bool) (out []string) {
			for _, id := range ids {
				if may(id) && want(id, titles[id]) {
					out = append(out, id)
				}
			}
			return out
		}
		item := func(id string) map[string]any {
			s := titles[id]
			return map[string]any{"id": id, "type": s.typ, "title": "Title " + id, "parent_id": s.parent,
				"season_number": 1, "episode_number": 1, "duration_ms": 3600000}
		}
		items := func(ids []string) []any {
			out := []any{}
			for _, id := range ids {
				out = append(out, item(id))
			}
			return out
		}
		people := func() []any {
			names, out := map[string]bool{}, []any{}
			for _, id := range some(func(_ string, s shelf) bool { return s.person != "" }) {
				if p := titles[id].person; !names[p] {
					names[p] = true
					out = append(out, map[string]any{"id": p, "name": "Name " + p})
				}
			}
			return out
		}
		answer := func(v map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		q := r.URL.Query()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
		all := func(string, shelf) bool { return true }
		ofType := func(typ string) func(string, shelf) bool {
			return func(_ string, s shelf) bool {
				return s.typ == typ && (!q.Has("genre") || s.genre == q.Get("genre"))
			}
		}
		// the titles of a collection the person may be served
		ofCollection := func(of []string) (out []string) {
			for _, id := range of {
				if may(id) {
					out = append(out, id)
				}
			}
			return out
		}
		switch {
		case r.URL.Path == "/healthz":
			answer(map[string]any{"status": "ok"})
		case len(parts) == 1 && parts[0] == "collections":
			out := []any{}
			for _, c := range shelfCollections {
				if n := len(ofCollection(c.titles)); n >= 2 {
					out = append(out, map[string]any{"id": c.id, "name": c.id, "count": n})
				}
			}
			answer(map[string]any{"collections": out, "total": len(out), "limit": 50, "offset": 0})
		case parts[0] == "collections":
			for _, c := range shelfCollections {
				if c.id != parts[1] {
					continue
				}
				if of := ofCollection(c.titles); len(of) >= 2 {
					answer(map[string]any{"id": c.id, "name": c.id, "count": len(of), "items": items(of)})
					return
				}
			}
			http.NotFound(w, r)
		case parts[0] == "visible":
			out := []string{}
			for _, id := range strings.Split(q.Get("ids"), ",") {
				if may(id) {
					out = append(out, id)
				}
			}
			answer(map[string]any{"ids": out})
		case len(parts) == 3 && (parts[0] == "subtitles" || parts[0] == "fonts"):
			// No person asks this, and no library is named.
			_, id, _ := strings.Cut(parts[1], "-")
			if _, there := titles[id]; !there {
				http.NotFound(w, r)
				return
			}
			answer(map[string]any{"itemId": id, "path": "/x", "format": "ttf"})
		case len(parts) >= 2 && (parts[0] == "items" || parts[0] == "series") && !may(parts[1]):
			http.NotFound(w, r)
		case len(parts) == 3 && parts[0] == "series":
			answer(map[string]any{"items": items(some(func(_ string, s shelf) bool { return s.parent == parts[1] }))})
		case len(parts) == 3 && parts[2] == "similar":
			answer(map[string]any{"items": items(some(func(id string, s shelf) bool { return id != parts[1] && s.typ != "episode" }))})
		case len(parts) == 3:
			answer(map[string]any{"items": []any{}})
		case len(parts) == 2 && parts[0] == "items":
			answer(item(parts[1]))
		case len(parts) == 2 && parts[0] == "people":
			films := some(func(_ string, s shelf) bool { return s.person == parts[1] })
			if len(films) == 0 {
				http.NotFound(w, r)
				return
			}
			answer(map[string]any{"id": parts[1], "name": "Name " + parts[1], "items": items(films)})
		case parts[0] == "people":
			answer(map[string]any{"people": people()})
		case parts[0] == "genres":
			names := []string{}
			for _, id := range some(all) {
				if g := titles[id].genre; g != "" && !slices.Contains(names, g) {
					names = append(names, g)
				}
			}
			answer(map[string]any{"genres": names})
		case parts[0] == "search":
			want := all
			if q.Has("types") {
				want = ofType(q.Get("types"))
			}
			answer(map[string]any{"items": items(some(want)), "people": people()})
		case parts[0] == "movies", parts[0] == "series", parts[0] == "episodes":
			found := some(ofType(strings.TrimSuffix(strings.Replace(parts[0], "series", "seriess", 1), "s")))
			answer(map[string]any{"items": items(found), "total": len(found)})
		case parts[0] == "albums":
			answer(map[string]any{"items": []any{}, "total": 0})
		case parts[0] == "items":
			found := some(all)
			answer(map[string]any{"items": items(found), "total": len(found)})
		default:
			http.NotFound(w, r)
		}
	})
}

// shelfWorld is a chino-api of the catalog titles: its router, and what its
// katalog-api and its chino-stream and katalog-manager got.
type shelfWorld struct {
	h                        http.Handler
	katalog, stream, manager *recorder
}

func newShelfWorld(t *testing.T, is *issuer, st *store.Store, titles map[string]shelf, old bool) shelfWorld {
	t.Helper()
	ids := []string{}
	for id := range titles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	cards := []any{}
	for _, id := range ids {
		cards = append(cards, map[string]any{"id": id, "title": "Title " + id})
	}
	sw := shelfWorld{katalog: shelfKatalog(t, titles, old)}
	sw.stream = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/play/zap-feed":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": cards, "warmed": 1})
		case "/api/play/packaged-ids":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": ids})
		default:
			_, _ = io.WriteString(w, "media bytes")
		}
	})
	sw.manager = newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "picture bytes") })
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: sw.katalog.URL, StreamBaseURL: sw.stream.URL, ArtworkBaseURL: sw.manager.URL,
		KatalogManagerURL: sw.manager.URL, StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	sw.h = h
	return sw
}

// limitedTo is a bearer of is for sub whose libraries claim is claim.
func limitedTo(t *testing.T, is *issuer, sub string, claim any) http.Header {
	t.Helper()
	return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, sub, "chino", map[string]any{auth.LibrariesClaim: claim})}}
}

// Every route of one title answers a person limited to some libraries the
// same for a title of another library as for an id of none, in status, body
// and headers, and asks nothing upstream but what the person may see: with
// the bearer, with a stream pass, whatever libraries the request itself
// names, and for a claim that is broken or names none, which sees nothing.
func TestEveryRouteOfOneTitleIs404ForATitleOfAnotherLibrary(t *testing.T) {
	is := newIssuer(t)
	sw := newShelfWorld(t, is, nil, everyTitle, false)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	pass, _, err := signer.MintPass("kid-1", auth.Rights{Libraries: []string{"kids"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	upstream := func() (others []string) {
		for _, r := range slices.Concat(sw.stream.take(), sw.manager.take(), sw.katalog.take()) {
			if !strings.Contains(r, "/api/v1/visible?") && !strings.Contains(r, "/asset") {
				others = append(others, r)
			}
		}
		return others
	}
	type person struct {
		name, title, query string
		header             http.Header
	}
	people := []person{
		{"a person of kids", "zz-film", "", limitedTo(t, is, "kid-1", []string{"kids"})},
		{"a person of kids who names films", "zz-film", "?libraries=films&libraries=", limitedTo(t, is, "kid-1", []string{"kids"})},
		{"a person of kids", "zz-ep", "", limitedTo(t, is, "kid-1", []string{"kids"})},
		{"a person of no library", "k-film", "", limitedTo(t, is, "kid-2", []string{})},
		{"a person whose claim is no list", "k-film", "", limitedTo(t, is, "kid-3", "kids")},
		{"a person whose claim holds what is no id", "k-film", "", limitedTo(t, is, "kid-4", []any{"kids", 7})},
		{"a person of a library removed", "k-film", "", limitedTo(t, is, "kid-5", []string{"gone"})},
	}
	routes := titleRoutes(t, sw.h)
	if len(routes) < 40 {
		t.Fatalf("%d routes of one title, want every one of them (40 and more)", len(routes))
	}
	streamRoutes := 0
	for _, rt := range routes {
		method, route := rt[0], rt[1]
		asking := people
		if w := do(sw.h, method, pathOf(route, "zz-film")+"?stream="+pass, nil); w.Code != http.StatusUnauthorized {
			asking = append(slices.Clone(people), person{"a stream pass of kids", "zz-film", "?stream=" + pass, nil})
			streamRoutes++
		}
		upstream()
		for _, p := range asking {
			path := pathOf(route, p.title) + p.query
			other := do(sw.h, method, path, p.header)
			none := do(sw.h, method, pathOf(route, "no-such-title")+p.query, p.header)
			if strings.HasSuffix(route, "/cast-pass") {
				// Its ids are refused by their shape first:
				// TestACastIsHeldToTheSendersLibraries.
				refusedWith(t, method+" "+path, other, http.StatusBadRequest, "cast_item_invalid")
			} else if other.Code != http.StatusNotFound || other.Body.String() != none.Body.String() || none.Code != other.Code {
				t.Errorf("%s %s, %s: %d %q; an id of no title: %d %q; want one 404", method, path, p.name,
					other.Code, other.Body, none.Code, none.Body)
			}
			if a, b := headersOf(other), headersOf(none); a != b {
				t.Errorf("%s %s, %s: headers %s; an id of no title: %s", method, path, p.name, a, b)
			}
			if got := upstream(); len(got) != 0 {
				t.Errorf("%s %s, %s: went upstream %q", method, path, p.name, got)
			}
		}
		// A title of the person's library goes through, and nothing of a
		// library the request names with it.
		for _, p := range []person{people[0], people[1]} {
			path := pathOf(route, "k-film") + p.query
			w := do(sw.h, method, path, p.header)
			reqs := upstream()
			if w.Code == http.StatusNotFound && w.Body.String() == "not found\n" && len(reqs) == 0 {
				t.Errorf("%s %s, %s: held back", method, path, p.name)
			}
			for _, r := range reqs {
				if strings.Contains(r, "films") {
					t.Errorf("%s %s: the request's own libraries went upstream: %s", method, path, r)
				}
			}
		}
	}
	if streamRoutes < 20 {
		t.Errorf("%d routes of one title took the stream pass, want the media routes (20 and more)", streamRoutes)
	}
}

// headersOf is w's headers as one line.
func headersOf(w *httptest.ResponseRecorder) string {
	b, _ := json.Marshal(w.Header())
	return string(b)
}

// fillLists gives user a watchlist and a second list, likes and positions of
// the titles, and user's -history a viewing of each.
func fillLists(t *testing.T, st *store.Store, user string, titles map[string]shelf) {
	t.Helper()
	ctx := context.Background()
	def, err := st.EnsureDefaultList(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateWatchlist(ctx, user, "Saved for later")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for id := range titles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		for _, err := range []error{
			st.AddWatchlistItem(ctx, user, def, id),
			st.AddWatchlistItem(ctx, user, other.ID, id),
			st.SetFlag(ctx, store.LikesTable, user, id, true),
			st.SaveProgress(ctx, user, []string{id}, 120, 3600),
			st.MarkWatched(ctx, user+"-history", id),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// changing are what two persons' answers differ in for no reason of the
// catalog's: the ids of their lists, the numbers of their rows, times.
var changing = regexp.MustCompile(`(dflt|wl)_[0-9a-f]+|\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)|"viewing_id":\d+`)

// askList is the answer of a list's route to user, by ask (a path under
// /api/v1, or none for the route's own).
func askList(t *testing.T, h http.Handler, st *store.Store, header func(user string) http.Header, user, route, ask string) *httptest.ResponseRecorder {
	t.Helper()
	method, path, _ := strings.Cut(route, " ")
	if ask != "" {
		path = "/api/v1" + ask
	}
	if strings.Contains(path, "{listId}") {
		def, err := st.EnsureDefaultList(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		path = strings.Replace(path, "{listId}", def, 1)
	}
	path = strings.Replace(path, "{month}", time.Now().UTC().Format("2006-01"), 1)
	if strings.HasPrefix(path, "/api/v1/me/view") || strings.HasPrefix(path, "/api/v1/me/watched") {
		user += "-history"
	}
	body := ""
	if route == "POST /api/v1/me/available" {
		body = `{"ids":["zz-film","k-film","zz-ep","k-ep","gone"]}`
	}
	return send(h, method, path, header(user), body)
}

// Every list answers a person limited to some libraries as the list of a
// catalog that holds no other library answers a person without limits: the
// same status and the same body, its counts and totals too. What the request
// itself says of libraries changes nothing, a person of no library is
// answered as by an empty catalog, and one without the claim gets every
// title.
func TestEveryListIsAsOfACatalogWithoutTheOtherLibraries(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	whole := newShelfWorld(t, is, st, everyTitle, false)
	kidsOnly := newShelfWorld(t, is, st, kidsTitles, false)
	empty := newShelfWorld(t, is, st, nil, false)
	fillLists(t, st, "limited", everyTitle)
	fillLists(t, st, "whole", everyTitle)
	fillLists(t, st, "kids-only", kidsTitles)
	fillLists(t, st, "empty", nil)

	claim := func(libraries any) func(string) http.Header {
		return func(user string) http.Header { return limitedTo(t, is, user, libraries) }
	}
	free := func(user string) http.Header { return bearerWith(t, is, user, nil) }
	same := func(w *httptest.ResponseRecorder) string {
		return w.Result().Status + " " + changing.ReplaceAllString(strings.TrimSpace(w.Body.String()), "…")
	}

	proved := 0
	for route, line := range libraryRoutes {
		if line.held != byList {
			continue
		}
		asks := line.asks
		if asks == nil {
			asks = []string{""}
		}
		named := false
		for _, ask := range asks {
			proved++
			want := same(askList(t, kidsOnly.h, st, free, "kids-only", route, ask))
			if got := same(askList(t, whole.h, st, claim([]string{"kids"}), "limited", route, ask)); got != want {
				t.Errorf("%s %s, a person of kids:\n got %s\nwant %s", route, ask, got, want)
			}
			sep := "?"
			if strings.Contains(ask, "?") {
				sep = "&"
			}
			own := ask
			if own == "" {
				_, own, _ = strings.Cut(route, " /api/v1")
			}
			own += sep + "libraries=films&libraries=kids,films&librarie%73="
			if got := same(askList(t, whole.h, st, claim([]string{"kids"}), "limited", route, own)); got != want {
				t.Errorf("%s %s, a person of kids who names films:\n got %s\nwant %s", route, own, got, want)
			}
			nothing := same(askList(t, empty.h, st, free, "empty", route, ask))
			for name, c := range map[string]any{"no library": []string{}, "a claim that is no list": "films", "a library removed": []string{"gone"}} {
				if got := same(askList(t, whole.h, st, claim(c), "limited", route, ask)); got != nothing {
					t.Errorf("%s %s, a person of %s:\n got %s\nwant %s", route, ask, name, got, nothing)
				}
			}
			every := same(askList(t, whole.h, st, free, "whole", route, ask))
			named = named || every != want
		}
		if !named {
			t.Errorf("%s: a person without the claim is answered the same: the asks prove nothing", route)
		}
	}
	if proved < 20 {
		t.Errorf("%d asks of lists, want 20 and more", proved)
	}
	for _, r := range slices.Concat(whole.stream.take(), whole.manager.take()) {
		if strings.Contains(r, "librar") {
			t.Errorf("the request's own libraries went upstream: %s", r)
		}
	}
}

// The history's counts are of what the person may be served now, asked of
// katalog-api apart from the titles' kinds, which are kept for an hour: a
// title that was the person's when its kind was asked is not counted for that.
func TestTheHistoryAsksWhatAPersonMayBeServed(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	sw := newShelfWorld(t, is, st, everyTitle, false)
	fillLists(t, st, "limited", everyTitle)
	for path, libraries := range map[string][]string{ // each other ones, so that nothing is kept for them
		"/months?tz=UTC": {"kids"},
		"?tz=UTC&month=" + time.Now().UTC().Format("2006-01"): {"kids", "music"},
	} {
		w := do(sw.h, "GET", "/api/v1/me/viewings"+path, limitedTo(t, is, "limited-history", libraries))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":3`) {
			t.Errorf("%s: %d %s, want 3 viewings", path, w.Code, w.Body)
		}
		asked := slices.ContainsFunc(sw.katalog.take(), func(r string) bool { return strings.Contains(r, "/api/v1/visible?") })
		if !asked {
			t.Errorf("%s did not ask what the person may be served", path)
		}
	}
}

// Behind a katalog-api from before the libraries, which would answer with
// every title, a person limited to some is served none: no list names a title
// or answers as if there were none where it can't say, no route of a title
// goes upstream. A person without the claim is served as before.
func TestBehindAnOlderKatalogALimitedPersonSeesNothing(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	sw := newShelfWorld(t, is, st, everyTitle, true)
	fillLists(t, st, "limited", everyTitle)
	limited := func(user string) http.Header { return limitedTo(t, is, user, []string{"kids"}) }
	free := func(user string) http.Header { return bearerWith(t, is, user, nil) }
	for route, line := range libraryRoutes {
		if line.held != byList {
			continue
		}
		for _, ask := range append([]string{}, append(line.asks, "")[:max(len(line.asks), 1)]...) {
			w := askList(t, sw.h, st, limited, "limited", route, ask)
			if strings.Contains(w.Body.String(), "zz-") || strings.Contains(w.Body.String(), "k-") {
				t.Errorf("%s %s names titles: %d %s", route, ask, w.Code, w.Body)
			}
			if w.Code != http.StatusBadGateway {
				t.Errorf("%s %s: %d %s, want 502", route, ask, w.Code, w.Body)
			}
		}
	}
	sw.stream.take()
	for _, rt := range titleRoutes(t, sw.h) {
		if strings.HasSuffix(rt[1], "/cast-pass") {
			continue // refused by the id's shape
		}
		if w := do(sw.h, rt[0], pathOf(rt[1], "k-film"), limited("limited")); w.Code != http.StatusBadGateway {
			t.Errorf("%s %s: %d %q, want 502", rt[0], rt[1], w.Code, w.Body)
		}
	}
	if got := slices.Concat(sw.stream.take(), sw.manager.take()); len(got) != 0 {
		t.Errorf("went upstream: %q", got)
	}
	if w := do(sw.h, "GET", "/api/v1/items", free("limited")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "zz-film") {
		t.Errorf("a person without the claim: %d %s", w.Code, w.Body)
	}
	if w := do(sw.h, "GET", "/api/v1/items/zz-film/play/master.m3u8", free("limited")); w.Code != http.StatusOK {
		t.Errorf("a person without the claim plays: %d %s", w.Code, w.Body)
	}
}

// The stream pass a person mints carries the libraries of the bearer, and
// holds its requests to them.
func TestTheStreamPassCarriesTheLibraries(t *testing.T) {
	is := newIssuer(t)
	sw := newShelfWorld(t, is, nil, everyTitle, false)
	for _, tc := range []struct {
		name  string
		claim any
		kids  int
		films int
	}{
		{"kids", []string{"kids"}, http.StatusOK, http.StatusNotFound},
		{"both", []string{"kids", "films"}, http.StatusOK, http.StatusOK},
		{"none", []string{}, http.StatusNotFound, http.StatusNotFound},
		{"no list", 7, http.StatusNotFound, http.StatusNotFound},
	} {
		w := do(sw.h, "POST", "/api/v1/me/stream-token", limitedTo(t, is, "kid-1", tc.claim))
		var body struct {
			Token string `json:"stream_token"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body)
		}
		for title, want := range map[string]int{"k-film": tc.kids, "zz-film": tc.films} {
			for _, leaf := range []string{"/play/master.m3u8", "/poster"} {
				path := "/api/v1/items/" + title + leaf + "?libraries=kids,films&stream=" + url.QueryEscape(body.Token)
				if w := do(sw.h, "GET", path, nil); w.Code != want {
					t.Errorf("a pass of %s, %s%s: %d, want %d", tc.name, title, leaf, w.Code, want)
				}
			}
		}
	}
}

// A person with both rights is held to both on one request: a play request for
// a title of their libraries goes to chino-stream with their highest quality,
// once, and with neither a height nor libraries the request itself names,
// whatever else it holds kept; for a title of another library none goes, with
// the bearer as with the stream pass it mints.
func TestAPlayRequestIsHeldToTheLibrariesAndTheHighestQuality(t *testing.T) {
	is := newIssuer(t)
	sw := newShelfWorld(t, is, nil, everyTitle, false)
	both := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino",
		map[string]any{auth.LibrariesClaim: []string{"kids"}, auth.MaxHeightClaim: 720})}}
	_, pass := passUser(t, sw.h, both)
	pass = url.QueryEscape(pass)
	const own = "max_height=2160&libraries=films&caps=avc&max%5Fheight=2160&librarie%73=films,kids&q=v0"
	asked := 0
	for _, rt := range titleRoutes(t, sw.h) {
		method, route := rt[0], rt[1]
		if !strings.Contains(route, "/play/") || strings.Contains(route, "/extras/") {
			continue
		}
		asked++
		for _, p := range []struct {
			name, query, want string
			header            http.Header
		}{
			{"the bearer", own, "max_height=720&caps=avc&q=v0", both},
			{"the pass", "stream=" + pass + "&" + own, "max_height=720&stream=" + pass + "&caps=avc&q=v0", nil},
		} {
			sw.stream.take()
			if w := do(sw.h, method, pathOf(route, "zz-film")+"?"+p.query, p.header); w.Code != http.StatusNotFound {
				t.Errorf("%s %s, %s, a title of another library: %d", method, route, p.name, w.Code)
			}
			if got := sw.stream.take(); len(got) != 0 {
				t.Errorf("%s %s, %s, a title of another library: chino-stream was asked %q", method, route, p.name, got)
			}
			w := do(sw.h, method, pathOf(route, "k-film")+"?"+p.query, p.header)
			got := sw.stream.take()
			if w.Code != http.StatusOK || len(got) != 1 || !strings.HasSuffix(got[0], "?"+p.want) {
				t.Errorf("%s %s, %s: %d, chino-stream was asked %q, want one ending in ?%s", method, route, p.name, w.Code, got, p.want)
			}
		}
	}
	if asked < 15 {
		t.Errorf("%d play routes of a title, want every one of them (15 and more)", asked)
	}
}

// A play session is opened, and a download with it, for a title of the
// person's libraries alone; one of another library is refused as one there is
// not. The session's pass opens titles of these alone, and a title moved to
// another library while it plays is served no more once chino-api asks anew
// (here another replica).
func TestAPlaySessionIsHeldToTheLibraries(t *testing.T) {
	cw := newCastWorld(t)
	cw.kat.shelve(castOther, "films")
	h := cw.router(t)
	kid := limitedTo(t, cw.is, "kid-1", []string{"kids"})
	for _, kind := range []string{"play", "zap", "download"} {
		other := send(h, "POST", playSessionsRoute, kid, playJSON(kind, castOther, playPhone, nil))
		none := send(h, "POST", playSessionsRoute, kid, playJSON(kind, castNone, playPhone, nil))
		refusedWith(t, "a "+kind+" of another library's title", other, http.StatusNotFound, "title_not_found")
		if other.Body.String() != none.Body.String() || headersOf(other) != headersOf(none) {
			t.Errorf("a %s of another library's title: %s %s; of no title: %s %s", kind, other.Body, headersOf(other), none.Body, headersOf(none))
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 0 {
		t.Errorf("%d sessions opened for titles of another library", n)
	}

	_, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	master := func(h http.Handler, id string) int {
		return do(h, "GET", "/api/v1/items/"+id+"/play/master.m3u8?stream="+pass, nil).Code
	}
	if got := master(h, castFilm); got != http.StatusOK {
		t.Errorf("the session's title: %d", got)
	}
	cw.up.take()
	if got := master(h, castOther); got != http.StatusNotFound || len(cw.up.take()) != 0 {
		t.Errorf("a title of another library with the session's pass: %d", got)
	}
	cw.kat.shelve(castFilm, "films")
	if got := master(cw.router(t), castFilm); got != http.StatusNotFound || len(cw.up.take()) != 0 {
		t.Errorf("the title moved to another library: %d", got)
	}
}

// A cast pass is made for a title of the sender's libraries alone, a title
// moved to another library is refused at the trade, and every route of the
// session answers 404 once its title is in another, with nothing upstream.
func TestACastIsHeldToTheSendersLibraries(t *testing.T) {
	cw := newCastWorld(t)
	cw.kat.shelve(castOther, "films")
	h := cw.router(t)
	kid := limitedTo(t, cw.is, "kid-1", []string{"kids"})
	for _, id := range []string{castOther, castNone} {
		if w := send(h, "POST", "/api/v1/me/items/"+id+"/cast-pass", kid, ""); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("a cast pass for %s: %d %q, want 404 not found", id, w.Code, w.Body)
		}
	}
	session := castOf(t, h, kid, castFilm)
	pass := mintCastPass(t, h, kid, castFilm)
	cw.up.take()
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
		t.Errorf("the session's title: %d %q", w.Code, w.Body)
	}

	cw.kat.shelve(castFilm, "films")
	h = cw.router(t) // another replica: this one has kept what it was told
	refusedWith(t, "the trade of a title moved to another library", tradeCastPass(h, pass), http.StatusForbidden, "title_not_allowed")
	cw.up.take()
	routes := castRoutesOfATitle(t, h)
	if len(routes) < 30 {
		t.Fatalf("%d cast routes of a title, want every one of them (30 and more)", len(routes))
	}
	for _, rt := range routes {
		path := castPathOf(rt[1], castFilm)
		if w := do(h, rt[0], path, castHeader(session)); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("%s %s of a title of another library: %d %q, want 404 not found", rt[0], path, w.Code, w.Body)
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("went upstream: %v", got)
	}
}

// The live notes name to a person limited to some libraries the titles of
// these alone, with the bearer and with a stream pass, and one of no library
// none; everyone else gets every note.
func TestTheLiveNotesNameNoTitleOfAnotherLibrary(t *testing.T) {
	is := newIssuer(t)
	kat := shelfKatalog(t, everyTitle, false)
	broker := eventsse.NewBroker()
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: kat.URL, StreamSigningKey: signingKey}, nil, broker)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	pass, _, err := signer.MintPass("kid-1", auth.Rights{Libraries: []string{"kids"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const film, kids, bare = `{"type":"catalog.updated","itemId":"zz-film","phase":"packaged"}`,
		`{"type":"catalog.updated","itemId":"k-film","phase":"packaged"}`, `{"type":"catalog.updated"}`
	const removed = `{"type":"catalog.updated","itemId":"gone","phase":"removed"}`
	for _, tc := range []struct {
		name, query string
		header      http.Header
		want        []string
	}{
		{"a person of kids", "", limitedTo(t, is, "kid-1", []string{"kids"}), []string{bare, kids}},
		{"a stream pass of kids", "?libraries=films&stream=" + url.QueryEscape(pass), nil, []string{bare, kids}},
		{"a person of no library", "", limitedTo(t, is, "kid-2", []string{}), []string{bare, bare}},
		{"a person without the claim", "", bearerWith(t, is, "adult-1", nil), []string{film, removed, kids}},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/events"+tc.query, nil)
		for k, v := range tc.header {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(resp.Body)
		// Connected, and subscribed a moment later: the notes are sent until
		// the first comes, each round of them in its order.
		var got []string
		heard, done := make(chan string), make(chan struct{})
		go func() {
			defer close(heard)
			for lines.Scan() {
				if data, is := strings.CutPrefix(lines.Text(), "data: "); is {
					select {
					case heard <- data:
					case <-done:
						return
					}
				}
			}
		}()
		round := func() {
			broker.Publish(eventsse.Note{ItemID: "zz-film", Phase: "packaged"})
			broker.Publish(eventsse.Note{ItemID: "gone", Phase: "removed"})
			broker.Publish(eventsse.Note{ItemID: "k-film", Phase: "packaged"})
			if len(tc.want) == 2 && tc.want[1] == bare {
				broker.Publish(eventsse.Note{ItemID: "zz-ep", Phase: "removed"})
			}
		}
		round()
		again := time.NewTicker(200 * time.Millisecond)
		for len(got) < len(tc.want) {
			select {
			case data, open := <-heard:
				if !open {
					t.Fatalf("%s: the stream ended after %q", tc.name, got)
				}
				got = append(got, data)
			case <-again.C:
				if len(got) == 0 {
					round()
				}
			}
		}
		again.Stop()
		close(done)
		cancel()
		_ = resp.Body.Close()
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}
