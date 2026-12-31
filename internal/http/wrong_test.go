package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
	"github.com/zaentrum/chino-api/internal/wrongcounts"
)

// Change 6.C32: a person says that a title is the wrong one, and the catalog gets
// how many do.

// wrongTitle is a title of the fake catalog, with the last number it was told.
type wrongTitle struct {
	typ, parent, library string
	age                  int
	revision             int
	answered             string
	at                   *time.Time

	count   int
	countOf store.WrongMatch
	seq     int64
	toldAt  time.Time
}

// The catalog's own: how long a number counts after it was told, and the highest
// seq it takes.
const (
	wrongCounts  = 24 * time.Hour
	wrongMostSeq = int64(1) << 53
)

// wrongCatalog is a katalog-api and a katalog-manager of one catalog, which do
// with a title's match, its answers and the numbers what theirs do.
type wrongCatalog struct {
	t       *testing.T
	kat, km *httptest.Server
	signer  *auth.WrongSigner

	mu     sync.Mutex
	titles map[string]*wrongTitle
	says   bool // katalog-api says which match a title has
	broken bool // katalog-api fails
	refuse int  // what katalog-manager answers in place of its own, 0: its own
	hang   chan struct{}
	got    []string // what katalog-manager was sent, headers and all
}

func newWrongCatalog(t *testing.T) *wrongCatalog {
	t.Helper()
	signer, err := auth.NewWrongSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	c := &wrongCatalog{t: t, signer: signer, says: true, titles: map[string]*wrongTitle{}}
	c.kat = httptest.NewServer(http.HandlerFunc(c.katalogAPI))
	c.km = httptest.NewServer(http.HandlerFunc(c.katalogManager))
	t.Cleanup(func() {
		c.set(func() {
			if c.hang != nil {
				close(c.hang)
				c.hang = nil
			}
		})
		c.kat.Close()
		c.km.Close()
	})
	return c
}

// set changes the catalog.
func (c *wrongCatalog) set(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

// put adds a title of the library kids that a child of 6 may see.
func (c *wrongCatalog) put(id, typ, parent string) *wrongTitle {
	w := &wrongTitle{typ: typ, parent: parent, library: "kids", age: 6, revision: 1}
	c.set(func() { c.titles[id] = w })
	return w
}

// matchOf is the title's match and last answer, an episode's match its series';
// c.mu is held.
func (c *wrongCatalog) matchOf(id string) store.WrongMatch {
	w := c.titles[id]
	if p := c.titles[w.parent]; p != nil {
		return store.WrongMatch{Of: w.parent, Revision: p.revision, At: w.at}
	}
	return store.WrongMatch{Of: id, Revision: w.revision, At: w.at}
}

func (c *wrongCatalog) katalogAPI(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/healthz" {
		features := map[string]bool{"browse_filters": true}
		if c.says {
			features["match"] = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "features": features})
		return
	}
	if c.broken {
		http.Error(w, "broken: "+r.URL.Path, http.StatusInternalServerError)
		return
	}
	inTheirs := heldToLibraries(w, r)
	allowed := func(id string) bool {
		it := c.titles[id]
		if it == nil || !inTheirs(it.library) {
			return false
		}
		v, capped := r.URL.Query()["max_rating"]
		if !capped {
			return true
		}
		n, err := strconv.Atoi(v[0])
		return err == nil && it.age <= n
	}
	item := func(id string) map[string]any {
		it := c.titles[id]
		out := map[string]any{"id": id, "type": it.typ, "title": "Title " + id, "season_number": 1, "episode_number": 1}
		if it.parent != "" {
			out["parent_id"] = it.parent
		}
		if c.says && (it.typ == "movie" || it.typ == "series" || it.typ == "episode") {
			is := c.matchOf(id)
			match := map[string]any{"of": is.Of, "revision": is.Revision, "answered": nil, "at": is.At}
			if it.answered != "" {
				match["answered"] = it.answered
			}
			out["match"] = match
		}
		return out
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	switch {
	case parts[0] == "visible":
		out := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if allowed(id) {
				out = append(out, id)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
	case len(parts) == 2 && parts[0] == "items" && allowed(parts[1]):
		_ = json.NewEncoder(w).Encode(item(parts[1]))
	case len(parts) == 3 && parts[0] == "series" && parts[2] == "episodes" && allowed(parts[1]):
		var ids []string
		for id, it := range c.titles {
			if it.parent == parts[1] {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		out := []any{}
		for _, id := range ids {
			out = append(out, item(id))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": out})
	default:
		http.NotFound(w, r)
	}
}

func (c *wrongCatalog) katalogManager(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	hang := c.hang
	c.mu.Unlock()
	if hang != nil {
		<-hang
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, fmt.Sprint(r.Method, " ", r.URL, " ", r.Header, " ", string(body)))
	answer := func(code int, v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if c.refuse == http.StatusNotFound { // one that has no such route
		http.NotFound(w, r)
		return
	}
	if c.refuse != 0 {
		answer(c.refuse, map[string]any{"code": "OFF"})
		return
	}
	// The signature is the one this request has, made at the time it says.
	said := r.Header.Get("Zaentrum-Wrong-Signature")
	var at int64
	_, _ = fmt.Sscanf(said, "v1 %d ", &at)
	again := r.Clone(r.Context())
	c.signer.Sign(again, body, time.Unix(at, 0))
	if said == "" || again.Header.Get("Zaentrum-Wrong-Signature") != said || time.Since(time.Unix(at, 0)).Abs() > 5*time.Minute {
		answer(http.StatusUnauthorized, map[string]any{"code": "NOT_SIGNED"})
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/library/wrong" {
		answer(http.StatusOK, map[string]any{"takes": true})
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/library/items/"), "/wrong")
	it := c.titles[id]
	var n struct {
		Count    int
		Of       *string
		Revision int
		At       *time.Time
		Seq      int64
	}
	if err := json.Unmarshal(body, &n); err != nil || n.Of == nil || n.Seq > wrongMostSeq {
		answer(http.StatusBadRequest, map[string]any{"code": "BAD_REQUEST"})
		return
	}
	if it == nil {
		answer(http.StatusNotFound, map[string]any{"code": "NOT_FOUND"})
		return
	}
	of, is := store.WrongMatch{Of: *n.Of, Revision: n.Revision, At: n.At}, c.matchOf(id)
	switch {
	case !of.Same(is):
		answer(http.StatusConflict, map[string]any{"code": "MATCH_CHANGED", "of": is.Of, "revision": is.Revision, "at": is.At})
	case time.Since(it.toldAt) < wrongCounts && (n.Seq < it.seq || n.Seq == it.seq && (n.Count != it.count || !of.Same(it.countOf))):
		answer(http.StatusConflict, map[string]any{"code": "NUMBER_OLDER", "seq": it.seq})
	default:
		it.count, it.countOf, it.seq, it.toldAt = n.Count, of, n.Seq, time.Now()
		w.WriteHeader(http.StatusNoContent)
	}
}

// viewers is how many say it of the title, by the catalog.
func (c *wrongCatalog) viewers(_ *testing.T, id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	it := c.titles[id]
	if it == nil || !it.countOf.Same(c.matchOf(id)) || time.Since(it.toldAt) >= wrongCounts {
		return 0
	}
	return it.count
}

// aDayOn has a day pass since every number was told.
func (c *wrongCatalog) aDayOn(_ *testing.T) {
	c.set(func() {
		for _, it := range c.titles {
			it.toldAt = it.toldAt.Add(-wrongCounts)
		}
	})
}

// move puts the episode under another series.
func (c *wrongCatalog) move(_ *testing.T, id, series string) {
	c.set(func() { c.titles[id].parent = series })
}

// copied is the catalog's database as it is now: called, it is put back to that.
func (c *wrongCatalog) copied(_ *testing.T) func() {
	take := func(from map[string]*wrongTitle) map[string]*wrongTitle {
		out := map[string]*wrongTitle{}
		for id, it := range from {
			is := *it
			out[id] = &is
		}
		return out
	}
	var was map[string]*wrongTitle
	c.set(func() { was = take(c.titles) })
	return func() { c.set(func() { c.titles = take(was) }) }
}

// answer has an admin answer the title's match: checked or corrected.
func (c *wrongCatalog) answer(_ *testing.T, id, answered string) {
	c.set(func() {
		now := time.Now().UTC().Truncate(time.Microsecond)
		c.titles[id].answered, c.titles[id].at = answered, &now
	})
}

// match gives the title another match.
func (c *wrongCatalog) match(_ *testing.T, id string) {
	c.set(func() { c.titles[id].revision++ })
}

// remove takes the title out, a series with its episodes.
func (c *wrongCatalog) remove(_ *testing.T, id string) {
	c.set(func() {
		delete(c.titles, id)
		for ep, it := range c.titles {
			if it.parent == id {
				delete(c.titles, ep)
			}
		}
	})
}

// numbers are the numbers katalog-manager was sent since the last call.
func (c *wrongCatalog) numbers() (out []string) {
	c.set(func() {
		for _, r := range c.got {
			if strings.HasPrefix(r, "PUT ") {
				out = append(out, r)
			}
		}
		c.got = nil
	})
	return out
}

// wrongWorld is chino-api's database, its issuer and the fake catalog.
type wrongWorld struct {
	*wrongCatalog
	st  *store.Store
	dsn string
	is  *issuer
}

func newWrongWorld(t *testing.T) *wrongWorld {
	t.Helper()
	st, dsn := testStoreAt(t)
	ww := &wrongWorld{wrongCatalog: newWrongCatalog(t), st: st, dsn: dsn, is: newIssuer(t)}
	ww.put("film", "movie", "")
	ww.put("grown", "movie", "").age = 16
	ww.put("other", "movie", "").library = "films"
	ww.put("show", "series", "")
	ww.put("ep1", "episode", "show")
	ww.put("ep2", "episode", "show")
	return ww
}

func (ww *wrongWorld) config() config.Config { return ww.configTo(ww.kat.URL, ww.km.URL) }

func (ww *wrongWorld) configTo(katalogAPI, katalogManager string) config.Config {
	return config.Config{OIDCIssuer: ww.is.URL, OIDCAudience: "chino", OIDCEnabled: true, KatalogBaseURL: katalogAPI,
		StreamBaseURL: "http://chino-stream.invalid", ArtworkBaseURL: katalogManager, KatalogManagerURL: katalogManager,
		PortalBaseURL: "http://portal-api.invalid", StreamSigningKey: signingKey}
}

// server is a chino-api of cfg and st that offers it.
func (ww *wrongWorld) server(t *testing.T) http.Handler {
	t.Helper()
	h, err := NewRouter(ww.config(), ww.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	offersWrong(t, h, true)
	return h
}

// offersWrong waits until h says want of features.wrongTitle, which it says once
// both services answered it.
func offersWrong(t *testing.T, h http.Handler, want bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		got, there := featuresOf(t, do(h, "GET", "/api/config", nil))["wrongTitle"]
		if got == want && there {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("features.wrongTitle is %v (there: %v), want %v", got, there, want)
		}
	}
}

// tell tells the numbers that are due, as an instance does.
func (ww *wrongWorld) tell(t *testing.T) {
	t.Helper()
	s, err := wrongcounts.New(ww.st, signingKey, ww.km.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Tell(context.Background()) {
		t.Fatal("the catalog did not answer")
	}
}

func (ww *wrongWorld) cw() *castWorld { return &castWorld{dsn: ww.dsn} }

// says has the person of header say it (PUT) or take it back (DELETE), and is the
// answer.
func says(h http.Handler, header http.Header, method, id string) string {
	w := do(h, method, "/api/v1/items/"+id+"/wrong", header)
	return fmt.Sprint(w.Code, " ", strings.TrimSpace(w.Body.String()))
}

// wrongOf is what the title's detail says of the person's word: absent, null or a
// state.
func wrongOf(t *testing.T, h http.Handler, header http.Header, id string) string {
	t.Helper()
	w := do(h, "GET", "/api/v1/items/"+id, header)
	var is map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &is); w.Code != http.StatusOK || err != nil {
		t.Fatalf("%s: %d %s", id, w.Code, w.Body)
	}
	if is["wrong"] == nil {
		return "absent"
	}
	return strings.Trim(string(is["wrong"]), `"`)
}

// 6.C32: who may say it and take it back: a person, a child and one held to some
// libraries among them, of what they may see alone. No pass, no cast session, no
// addon and no service; what is refused leaves nothing.
func Test6C32WhoMaySayIt(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	token := func(sub string, claims map[string]any) http.Header {
		return http.Header{"Authorization": {"Bearer " + ww.is.tokenWith(t, sub, "chino", claims)}}
	}
	roles := func(names ...string) map[string]any {
		return map[string]any{"realm_access": map[string]any{"roles": names}}
	}
	person := token("person", nil)
	_, stream := passUser(t, h, person)
	// Of a pass or a session's own title.
	const film = castFilm
	ww.put(film, "movie", "")
	_, play := opensPlay(t, h, person, "play", film, playPhone)
	castPass := mintCastPass(t, h, person, film)
	cast := castOf(t, h, person, film)
	limited := map[string]any{auth.LibrariesClaim: []string{"kids"}}
	const reported, taken = `200 {"state":"reported"}`, `200 {"state":null}`
	gone := says(h, person, "PUT", "none")
	if !strings.HasPrefix(gone, "404 ") {
		t.Fatalf("a title that is none: %s", gone)
	}
	for _, c := range []struct {
		who, id, query string
		header         http.Header
		want           string // of both, where they are the same
	}{
		{"a person", film, "", person, ""},
		{"an admin", film, "", token("admin", roles("zaentrum-admin")), ""},
		{"a child", film, "", bearerWith(t, ww.is, "child", 6), ""},
		{"a child of a title for the grown", "grown", "", bearerWith(t, ww.is, "child", 6), gone},
		{"one of some libraries", film, "", token("limited", limited), ""},
		{"one of some libraries of a title of another", "other", "", token("limited", limited), gone},
		{"nobody", film, "", nil, "401"},
		{"a person's bearer in the address, as on every route", film, "?token=" + ww.is.token(t, "person", "chino"), nil, ""},
		{"an addon's bearer in the address", film, "?token=" + ww.is.tokenWith(t, "addon", "chino", roles("zaentrum-addon")), nil, "403"},
		{"a stream pass", film, "?stream=" + stream, nil, "401"},
		{"a stream pass in the header", film, "", http.Header{"Authorization": {"Stream " + stream}}, "401"},
		{"a stream pass as the bearer", film, "", http.Header{"Authorization": {"Bearer " + stream}}, "401"},
		{"a play session's pass", film, "?stream=" + play, nil, "401"},
		{"a play session's pass in the header", film, "", http.Header{"Authorization": {"Stream " + play}}, "401"},
		{"a cast pass", film, "", castHeader(castPass), "401"},
		{"a cast session", film, "", castHeader(cast), "401"},
		{"an addon", film, "", token("addon", roles("zaentrum-addon")), "403"},
		{"an addon that is an admin", film, "", token("addon", roles("zaentrum-addon", "zaentrum-admin")), "403"},
		{"a service", film, "", token("service", map[string]any{"preferred_username": "service-account-acquire"}), "403"},
	} {
		for method, well := range map[string]string{"PUT": reported, "DELETE": taken} {
			want := c.want
			if want == "" {
				want = well
			}
			w := do(h, method, "/api/v1/items/"+c.id+"/wrong"+c.query, c.header)
			got := fmt.Sprint(w.Code, " ", strings.TrimSpace(w.Body.String()))
			if want == "401" && w.Code == http.StatusUnauthorized {
				continue
			}
			if want == "403" {
				refusedWith(t, method+" by "+c.who, w, http.StatusForbidden, "person_only")
				continue
			}
			if got != want {
				t.Errorf("%s by %s: %s, want %s", method, c.who, got, want)
			}
		}
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_words WHERE user_id NOT IN ('person', 'admin', 'child', 'limited') OR item_id <> $1`, film); n != 0 {
		t.Errorf("%d words of those who may not", n)
	}
}

// 6.C32: a season, an album and a track are no title one can say it of, and
// answer as none does.
func Test6C32OnlyMoviesSeriesAndEpisodes(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	person := bearerWith(t, ww.is, "person", nil)
	none := says(h, person, "PUT", "none")
	for _, typ := range []string{"season", "album", "track"} {
		ww.put("a-"+typ, typ, "")
		for _, method := range []string{"PUT", "DELETE"} {
			if got := says(h, person, method, "a-"+typ); got != none {
				t.Errorf("%s of a %s: %s, want %s", method, typ, got, none)
			}
		}
	}
	for _, id := range []string{"film", "show", "ep1"} {
		if got := says(h, person, "PUT", id); got != `200 {"state":"reported"}` {
			t.Errorf("%s: %s", id, got)
		}
	}
}

// 6.C32: what became of a person's word: reported, checked once an admin answered
// that the match is right, corrected once it is another or was described by hand;
// null for who said nothing, whatever was answered. An episode's answers are its
// own, and its match its series'.
func Test6C32WhatBecameOfAWord(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	one, two := bearerWith(t, ww.is, "one", nil), bearerWith(t, ww.is, "two", nil)
	is := func(when, id, want string) {
		t.Helper()
		if got := wrongOf(t, h, one, id); got != want {
			t.Errorf("%s: %s is %s, want %s", when, id, got, want)
		}
		if got := wrongOf(t, h, two, id); got != "null" {
			t.Errorf("%s: %s is %s to who said nothing", when, id, got)
		}
	}
	say := func(id string) {
		t.Helper()
		if got := says(h, one, "PUT", id); got != `200 {"state":"reported"}` {
			t.Fatalf("%s: %s", id, got)
		}
	}
	is("at first", "film", "null")
	say("film")
	is("said", "film", "reported")
	say("film")
	ww.answer(t, "film", "checked")
	is("answered", "film", "checked")
	say("film")
	is("said again", "film", "reported")
	ww.answer(t, "film", "corrected")
	is("described by hand", "film", "corrected")
	say("film")
	ww.match(t, "film")
	is("matched anew", "film", "corrected")
	ww.answer(t, "film", "checked")
	is("answered of the new match", "film", "corrected")
	if got := says(h, one, "DELETE", "film"); got != `200 {"state":null}` {
		t.Errorf("taken back: %s", got)
	}
	is("taken back", "film", "null")

	say("ep1")
	say("ep2")
	say("show")
	ww.answer(t, "show", "checked")
	ww.answer(t, "ep2", "checked")
	episodes := func(header http.Header) (out []string) {
		w := do(h, "GET", "/api/v1/series/show/episodes", header)
		var body struct {
			Seasons []struct {
				Episodes []struct {
					ID    string
					Wrong json.RawMessage
				}
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		for _, s := range body.Seasons {
			for _, e := range s.Episodes {
				out = append(out, e.ID+" "+string(e.Wrong))
			}
		}
		return out
	}
	is("answered", "show", "checked")
	if got := episodes(one); !slices.Equal(got, []string{`ep1 "reported"`, `ep2 "checked"`}) {
		t.Errorf("the episodes: %s", got)
	}
	if got := episodes(two); !slices.Equal(got, []string{`ep1 null`, `ep2 null`}) {
		t.Errorf("the episodes to who said nothing: %s", got)
	}
	ww.match(t, "show")
	if got := episodes(one); !slices.Equal(got, []string{`ep1 "corrected"`, `ep2 "corrected"`}) {
		t.Errorf("the series matched anew: %s", got)
	}
	is("the series matched anew", "ep1", "corrected")
}

// 6.C32: it is offered only where all that it needs is there, and where it is not
// nobody's word is taken, no answer has the field and nothing is sent. What was
// said before can be taken back.
func Test6C32WhereItIsOffered(t *testing.T) {
	old := func(ww *wrongWorld, code int) { ww.set(func() { ww.refuse = code }) }
	for what, c := range map[string]struct {
		catalog func(*wrongWorld)
		config  func(*config.Config)
		noStore bool
		put     string
	}{
		"a catalog of before the numbers":       {catalog: func(ww *wrongWorld) { old(ww, http.StatusNotFound) }},
		"a catalog without the key":             {catalog: func(ww *wrongWorld) { old(ww, http.StatusServiceUnavailable) }},
		"a catalog with another key":            {catalog: func(ww *wrongWorld) { old(ww, http.StatusUnauthorized) }},
		"a katalog-api that says no match":      {catalog: func(ww *wrongWorld) { ww.set(func() { ww.says = false }) }},
		"no key here":                           {config: func(c *config.Config) { c.StreamSigningKey = "" }},
		"no address of the catalog that serves": {config: func(c *config.Config) { c.KatalogManagerURL = "http://127.0.0.1:1" }},
		"no database":                           {noStore: true},
	} {
		t.Run(what, func(t *testing.T) {
			ww := newWrongWorld(t)
			person := bearerWith(t, ww.is, "person", nil)
			if err := ww.st.SayWrong(context.Background(), "person", "film", store.WrongMatch{Of: "film", Revision: 1}); err != nil {
				t.Fatal(err)
			}
			cfg, st := ww.config(), ww.st
			if c.catalog != nil {
				c.catalog(ww)
			}
			if c.config != nil {
				c.config(&cfg)
			}
			if c.noStore {
				st = nil
			}
			h, err := NewRouter(cfg, st, eventsse.NewBroker())
			if err != nil {
				t.Fatal(err)
			}
			offersWrong(t, h, false)
			// Both have been asked by then, and it stays so.
			if c.catalog != nil {
				asked := 0
				for end := time.Now().Add(10 * time.Second); asked == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					ww.set(func() { asked = len(ww.got) })
				}
			}
			offersWrong(t, h, false)
			refusedWith(t, "PUT", do(h, "PUT", "/api/v1/items/film/wrong", person), http.StatusServiceUnavailable, "wrong_title_off")
			if got := wrongOf(t, h, person, "film"); got != "absent" {
				t.Errorf("the title's detail says %s", got)
			}
			if sent := ww.numbers(); len(sent) != 0 {
				t.Errorf("sent %s", sent)
			}
			if c.noStore {
				refusedWith(t, "DELETE", do(h, "DELETE", "/api/v1/items/film/wrong", person), http.StatusServiceUnavailable, "wrong_title_off")
				return
			}
			if got := says(h, person, "DELETE", "film"); got != `200 {"state":null}` {
				t.Errorf("taken back: %s", got)
			}
			if n := ww.cw().count(t, `SELECT count(*) FROM wrong_words`); n != 0 {
				t.Errorf("%d words after it was taken back", n)
			}
		})
	}
}

// 6.C32: without sign-in nobody can say it, and it is not offered.
func Test6C32NotWithoutSignIn(t *testing.T) {
	ww := newWrongWorld(t)
	cfg := ww.config()
	cfg.OIDCEnabled = false
	h, err := NewRouter(cfg, ww.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	offersWrong(t, h, false)
	for _, method := range []string{"PUT", "DELETE"} {
		if got := says(h, nil, method, "film"); !strings.HasPrefix(got, "401") {
			t.Errorf("%s: %s", method, got)
		}
	}
}

// 6.C32: the 21st within 10 minutes is refused with when the next is taken, one
// taken back among the 20.
func Test6C32TheTwentyFirstIsRefused(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	person := bearerWith(t, ww.is, "person", nil)
	for i := range 20 {
		if got := says(h, person, []string{"PUT", "DELETE"}[i%2], "film"); !strings.HasPrefix(got, "200") {
			t.Fatalf("the %d.: %s", i+1, got)
		}
	}
	for _, method := range []string{"PUT", "DELETE"} {
		w := do(h, method, "/api/v1/items/film/wrong", person)
		refusedWith(t, "the 21st "+method, w, http.StatusTooManyRequests, "too_many")
		after, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if err != nil || after < 540 || after > 600 {
			t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
		}
		values, _ := answerOf(t, w)["values"].(map[string]any)
		if values["retryAfterSeconds"] != float64(after) {
			t.Errorf("values %v, want %d", values, after)
		}
	}
	if got := says(h, bearerWith(t, ww.is, "another", nil), "PUT", "film"); !strings.HasPrefix(got, "200") {
		t.Errorf("another person: %s", got)
	}
}

// 6.C32: a change goes to the catalog at once, a number and no account, signed and
// without a bearer; and a catalog that does not answer keeps nobody waiting: the
// number goes once it does.
func Test6C32TheCatalogIsToldTheNumberAlone(t *testing.T) {
	ww := newWrongWorld(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h, err := StartRouter(ctx, ww.config(), ww.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	offersWrong(t, h, true)
	reaches := func(want int) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ww.viewers(t, "film") != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d say it by the catalog, want %d", ww.viewers(t, "film"), want)
			}
		}
	}
	who := []string{"account-number-one", "account-number-two"}
	for i, sub := range who {
		if got := says(h, bearerWith(t, ww.is, sub, nil), "PUT", "film"); !strings.HasPrefix(got, "200") {
			t.Fatal(got)
		}
		reaches(i + 1)
	}
	says(h, bearerWith(t, ww.is, who[0], nil), "DELETE", "film")
	reaches(1)
	sent := ww.numbers()
	if len(sent) < 3 {
		t.Errorf("sent %d numbers", len(sent))
	}
	for _, r := range sent {
		if strings.Contains(r, "account-number") || strings.Contains(r, "Bearer") || strings.Contains(r, "Authorization") {
			t.Errorf("the catalog was sent %s", r)
		}
	}

	hang := make(chan struct{})
	ww.set(func() { ww.hang = hang })
	began := time.Now()
	for _, method := range []string{"PUT", "DELETE", "PUT"} {
		if got := says(h, bearerWith(t, ww.is, who[0], nil), method, "film"); !strings.HasPrefix(got, "200") {
			t.Error(got)
		}
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("three words took %s while the catalog did not answer", took)
	}
	ww.set(func() { ww.hang = nil })
	close(hang)
	stop()
	time.Sleep(20 * time.Millisecond)
	ww.cw().exec(t, `UPDATE wrong_titles SET next_at = now()`)
	ww.tell(t)
	reaches(2)
}

// 6.C32: a number sent again, byte for byte, changes nothing, after a later one
// neither.
func Test6C32ANumberSentAgainChangesNothing(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	one := bearerWith(t, ww.is, "one", nil)
	type sent struct {
		header http.Header
		body   []byte
	}
	var mu sync.Mutex
	var all []sent
	through := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		all = append(all, sent{r.Header.Clone(), body})
		mu.Unlock()
		forward(w, r, ww.km.URL, body)
	}))
	defer through.Close()
	s, err := wrongcounts.New(ww.st, signingKey, through.URL)
	if err != nil {
		t.Fatal(err)
	}
	says(h, one, "PUT", "film")
	s.Tell(context.Background())
	says(h, bearerWith(t, ww.is, "two", nil), "PUT", "film")
	s.Tell(context.Background())
	if len(all) != 2 || ww.viewers(t, "film") != 2 {
		t.Fatalf("%d sent, %d say it", len(all), ww.viewers(t, "film"))
	}
	for i, want := range []int{http.StatusConflict, http.StatusNoContent} {
		r, err := http.NewRequest(http.MethodPut, ww.km.URL+"/api/library/items/film/wrong", strings.NewReader(string(all[i].body)))
		if err != nil {
			t.Fatal(err)
		}
		r.Header = all[i].header
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want || ww.viewers(t, "film") != 2 {
			t.Errorf("the %d. sent again: %d, and %d say it", i+1, resp.StatusCode, ww.viewers(t, "film"))
		}
	}
}

// 6.C32: a word whose match was read just before it changed is kept after one of
// the new match. The catalog refuses the number of the old match, and is told the
// one of the new; the words of the old have ended.
func Test6C32ALateWordOfTheOldMatch(t *testing.T) {
	ww := newWrongWorld(t)
	ctx := context.Background()
	was := store.WrongMatch{Of: "film", Revision: 1}
	ww.match(t, "film")
	for _, w := range []struct {
		who string
		of  store.WrongMatch
	}{{"early", was}, {"new", store.WrongMatch{Of: "film", Revision: 2}}, {"late", was}} {
		if err := ww.st.SayWrong(ctx, w.who, "film", w.of); err != nil {
			t.Fatal(err)
		}
	}
	ww.tell(t)
	if got := ww.viewers(t, "film"); got != 1 {
		t.Errorf("%d say it of the new match by the catalog, want 1", got)
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_words WHERE (ended_at IS NULL) = (user_id = 'new')`); n != 3 {
		t.Errorf("%d of the 3 words are ended or open as they should be", n)
	}
}

// hourly is an hourly round, whole.
func (ww *wrongWorld) hourly(t *testing.T) {
	t.Helper()
	ww.cw().exec(t, `UPDATE wrong_titles SET sent = seq - 1, next_at = now()`)
	ww.tell(t)
}

// 6.C32: an episode that comes to another series has another match, though of the
// same revision: who said it sees it corrected, and nobody says it until they do
// again.
func Test6C32AnEpisodeUnderAnotherSeries(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	ww.put("show2", "series", "")
	one := bearerWith(t, ww.is, "one", nil)
	is := func(when, state string, count int) {
		t.Helper()
		if got := wrongOf(t, h, one, "ep1"); got != state {
			t.Errorf("%s: %s, want %s", when, got, state)
		}
		if got := ww.viewers(t, "ep1"); got != count {
			t.Errorf("%s: %d say it, want %d", when, got, count)
		}
	}
	says(h, one, "PUT", "ep1")
	ww.tell(t)
	is("said", "reported", 1)
	ww.move(t, "ep1", "show2")
	is("under another series", "corrected", 0)
	ww.hourly(t)
	is("after the hourly round", "corrected", 0)
	says(h, one, "PUT", "ep1")
	ww.tell(t)
	is("said again", "reported", 1)
	ww.move(t, "ep1", "show")
	says(h, one, "PUT", "ep1") // before any number told that the match is another
	ww.tell(t)
	is("back and said again at once", "reported", 1)
}

// 6.C32: one of the two databases is put back to an earlier state. A number of a
// title people say it of is right again after the hourly round, whichever side has
// the later one, and one that chino-api knows nothing of ends within a day.
func Test6C32ADatabaseIsPutBack(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	is := func(when, id string, want int) {
		t.Helper()
		if got := ww.viewers(t, id); got != want {
			t.Errorf("%s: %d say it of %s, want %d", when, got, id, want)
		}
	}
	for i := range 4 {
		says(h, bearerWith(t, ww.is, fmt.Sprint("p", i), nil), "PUT", "film")
		ww.tell(t)
	}
	one := bearerWith(t, ww.is, "one", nil)
	says(h, one, "PUT", "show")
	ww.tell(t)
	whileSaid := ww.copied(t)
	says(h, one, "DELETE", "show")
	says(h, one, "PUT", "film")
	ww.tell(t)
	is("before", "show", 0)
	is("before", "film", 5)

	whileSaid()
	is("the catalog put back", "show", 1)
	ww.hourly(t)
	is("the catalog put back, an hour on", "film", 5)
	ww.aDayOn(t)
	ww.hourly(t)
	is("the catalog put back, a day on", "show", 0)
	is("the catalog put back, a day on", "film", 5)

	ww.cw().exec(t, `UPDATE wrong_titles SET seq = 2, sent = 2`)
	ww.cw().exec(t, `ALTER TABLE wrong_words DISABLE TRIGGER USER`)
	ww.cw().exec(t, `DELETE FROM wrong_words WHERE user_id <> 'p0'`)
	ww.cw().exec(t, `ALTER TABLE wrong_words ENABLE TRIGGER USER`)
	ww.hourly(t)
	is("chino-api put back to the first word", "film", 1)
	ww.cw().exec(t, `TRUNCATE wrong_words, wrong_titles`)
	ww.hourly(t)
	is("chino-api put back to before any", "film", 1)
	ww.aDayOn(t)
	is("chino-api put back to before any, a day on", "film", 0)
}

// 6.C32: a number of an order no title comes to holds up its title alone, for a
// day at most.
func Test6C32AnOrderNoTitleComesTo(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	one := bearerWith(t, ww.is, "one", nil)
	ww.set(func() {
		f := ww.titles["film"]
		f.count, f.countOf, f.seq, f.toldAt = 999, store.WrongMatch{Of: "film", Revision: 1}, wrongMostSeq, time.Now()
	})
	says(h, one, "PUT", "film")
	says(h, one, "PUT", "show")
	ww.tell(t)
	if got := ww.viewers(t, "show"); got != 1 {
		t.Errorf("%d say it of the next title, want 1", got)
	}
	if sent := ww.numbers(); len(sent) != 2 {
		t.Errorf("%d numbers were sent of two titles", len(sent))
	}
	ww.aDayOn(t)
	ww.hourly(t)
	if got := ww.viewers(t, "film"); got != 1 {
		t.Errorf("a day on %d say it, want 1", got)
	}
}

// 6.C32: a catalog of before the numbers answers 404 to any title: that says
// nothing of the title, whose words stay, and that it takes none, at once. Once it
// takes them it has the number.
func Test6C32AnOlderCatalogKeepsTheWords(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	for _, who := range []string{"one", "two"} {
		says(h, bearerWith(t, ww.is, who, nil), "PUT", "film")
	}
	s, err := wrongcounts.New(ww.st, signingKey, ww.km.URL)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !s.Takes(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the catalog takes no numbers")
		}
	}
	ww.set(func() { ww.refuse = http.StatusNotFound })
	if s.Tell(context.Background()) {
		t.Error("the pass went on")
	}
	if s.Takes() {
		t.Error("it still counts as one that takes numbers")
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_words WHERE item_id = 'film' AND ended_at IS NULL`); n != 2 {
		t.Errorf("%d of the 2 words are kept", n)
	}
	ww.set(func() { ww.refuse = 0 })
	ww.hourly(t)
	if got := ww.viewers(t, "film"); got != 2 {
		t.Errorf("%d say it, want 2", got)
	}
}

// 6.C32: a redirect is not followed: the signed number goes to no other address.
func Test6C32ARedirectIsNotFollowed(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	says(h, bearerWith(t, ww.is, "one", nil), "PUT", "film")
	ww.numbers()
	aside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ww.km.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer aside.Close()
	s, err := wrongcounts.New(ww.st, signingKey, aside.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.Tell(context.Background())
	if sent := ww.numbers(); len(sent) != 0 {
		t.Errorf("sent on: %s", sent)
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_titles WHERE seq > sent`); n != 1 {
		t.Error("the number counts as told")
	}
}

// 6.C32: also without the key, where no number is told and a word can be taken
// back, the presses go after their 10 minutes and the ended words after 30 days.
func Test6C32WithoutTheKeyItIsSweptToo(t *testing.T) {
	ww := newWrongWorld(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	for _, who := range []string{"ended", "stands"} {
		if err := ww.st.SayWrong(ctx, who, "film", store.WrongMatch{Of: "film", Revision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	ww.cw().exec(t, `UPDATE wrong_words SET ended_at = now() - interval '31 days' WHERE user_id = 'ended'`)
	ww.cw().exec(t, `UPDATE wrong_presses SET at = ARRAY[now() - interval '11 minutes']`)
	cfg := ww.config()
	cfg.StreamSigningKey = ""
	if _, err := StartRouter(ctx, cfg, ww.st, eventsse.NewBroker()); err != nil {
		t.Fatal(err)
	}
	kept := func() (presses, words int) {
		return ww.cw().count(t, `SELECT count(*) FROM wrong_presses`), ww.cw().count(t, `SELECT count(*) FROM wrong_words`)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		presses, words := kept()
		if presses == 0 && words == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d presses and %d words are kept, want none and the one that stands", presses, words)
		}
	}
}

// forward sends r with body to the server at base and passes its answer on.
func forward(w http.ResponseWriter, r *http.Request, base string, body []byte) {
	out, err := http.NewRequestWithContext(r.Context(), r.Method, base+r.URL.RequestURI(), strings.NewReader(string(body)))
	if err != nil {
		http.Error(w, "no request", http.StatusBadGateway)
		return
	}
	out.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(out)
	if err != nil {
		http.Error(w, "no answer", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// 6.C32: no line of what chino-api writes says who said it of which title: the
// request log has neither the title nor where it was asked from, however the
// address is written, and a failure names neither; the platform's counters have
// the route alone.
func Test6C32NoLineJoinsAnAccountAndATitle(t *testing.T) {
	ww := newWrongWorld(t)
	logged := logs(t)
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = wr // NewRouter hands its request logger os.Stdout
	h, err := NewRouter(ww.config(), ww.st, eventsse.NewBroker())
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	offersWrong(t, h, true)
	person := bearerWith(t, ww.is, "account-number-one", nil)
	const secret = "a-title-of-its-own"
	ww.put(secret, "movie", "")
	path := "/api/v1/items/" + secret + "/wrong"
	codes := map[int]bool{}
	ask := func(method, path string) {
		r := httptest.NewRequest(method, path, nil)
		r.Header = person.Clone()
		r.Header.Set("X-Forwarded-For", "203.0.113.77")
		r.RemoteAddr = "203.0.113.78:5555"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		codes[w.Code] = true
	}
	for _, p := range []string{path, path + "?x=1", path + "/", "http://chino.example" + path} {
		ask("PUT", p)
		ask("DELETE", p)
	}
	ask("GET", path)
	ask("PUT", "/api/v1/items/"+secret+"x/wrong")
	ww.set(func() { ww.broken = true })
	ask("PUT", path)
	ww.set(func() { ww.broken = false })
	for range 20 {
		ask("PUT", path)
	}
	for _, url := range []string{ww.km.URL, "http://127.0.0.1:1"} {
		ww.cw().exec(t, `UPDATE wrong_titles SET next_at = now(), seq = seq + 1`)
		ww.set(func() { ww.refuse = http.StatusInternalServerError })
		s, err := wrongcounts.New(ww.st, signingKey, url)
		if err != nil {
			t.Fatal(err)
		}
		s.Tell(context.Background())
	}
	for _, code := range []int{200, 404, 429, 502} {
		if !codes[code] {
			t.Errorf("no request was answered %d: %v", code, codes)
		}
	}
	counters := do(h, "GET", "/metrics", nil).Body.String()
	_ = wr.Close()
	requests, _ := io.ReadAll(rd)
	if !strings.Contains(string(requests), "/wrong") || !strings.Contains(logged.String(), "wrong counts") {
		t.Fatalf("the logs lack what they should hold:\n%s\n%s", requests, logged)
	}
	for what, text := range map[string]string{"the request log": string(requests), "the log": logged.String(), "the counters": counters} {
		for _, no := range []string{secret, "account-number-one", "203.0.113."} {
			if strings.Contains(text, no) {
				t.Errorf("%s holds %s:\n%s", what, no, text)
			}
		}
	}
}

// 6.C32: a title that is gone takes its words along once the catalog says so, and
// a person's own deletion takes theirs, with the lower number told.
func Test6C32WordsGoWithTheTitleAndTheAccount(t *testing.T) {
	ww := newWrongWorld(t)
	h := ww.server(t)
	for _, sub := range []string{"one", "two"} {
		for _, id := range []string{"film", "show"} {
			says(h, bearerWith(t, ww.is, sub, nil), "PUT", id)
		}
	}
	ww.tell(t)
	d, err := ww.st.DeleteUserData(context.Background(), "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	ww.remove(t, "show")
	ww.cw().exec(t, `UPDATE wrong_titles SET sent = seq - 1, next_at = now()`) // as the hourly round
	ww.tell(t)
	if got := ww.viewers(t, "film"); got != 1 {
		t.Errorf("%d say it after one account went", got)
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_words WHERE user_id = 'one' OR item_id = 'show'`); n != 0 {
		t.Errorf("%d words of the account or the title that went", n)
	}
	if n := ww.cw().count(t, `SELECT count(*) FROM wrong_titles`); n != 1 {
		t.Errorf("%d titles are kept, want the one", n)
	}
}
