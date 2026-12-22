package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// The openings of one device whose writes cross (people.md, A play session):
// the title is looked up in the catalog before the session is written, so an
// opening can be written after one that was asked for later.

// heldCatalog stands before the cast tests' catalog and holds the first
// lookup of one title until the test lets it go: an opening that takes longer
// than the next one.
type heldCatalog struct {
	*httptest.Server
	held, release chan struct{}
}

func newHeldCatalog(t *testing.T, cw *castWorld, title string) *heldCatalog {
	t.Helper()
	to, err := url.Parse(cw.kat.URL)
	if err != nil {
		t.Fatal(err)
	}
	pass := httputil.NewSingleHostReverseProxy(to)
	c := &heldCatalog{held: make(chan struct{}), release: make(chan struct{})}
	var taken atomic.Bool
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/items/"+title && taken.CompareAndSwap(false, true) {
			close(c.held)
			<-c.release
		}
		pass.ServeHTTP(w, r)
	}))
	t.Cleanup(c.Close)
	return c
}

// opens sends an opening of kind for title on device to h, and answers once
// the catalog holds its lookup: the channel is what it is answered in the
// end. A moment passes after it, as one does between two openings of a
// player, so that no hiccup of the database's connection reorders them.
func (c *heldCatalog) opens(t *testing.T, h http.Handler, header http.Header, kind, title, device string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		answered <- send(h, http.MethodPost, playSessionsRoute, header, playJSON(kind, title, device, nil))
	}()
	select {
	case <-c.held:
	case w := <-answered:
		t.Fatalf("the opening to be held was answered at once: %d %q", w.Code, w.Body)
	}
	time.Sleep(250 * time.Millisecond)
	return answered
}

// letGo lets the held lookup answer.
func (c *heldCatalog) letGo() { close(c.release) }

// replicaOn is a chino-api of the store st with the catalog at catalogURL.
func (cw *castWorld) replicaOn(t *testing.T, st *store.Store, catalogURL string) http.Handler {
	t.Helper()
	h, err := NewRouter(config.Config{OIDCIssuer: cw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: catalogURL, StreamBaseURL: cw.up.URL, ArtworkBaseURL: cw.up.URL,
		StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// replicas are n chino-apis on cw's database, each with connections of its
// own, with the catalog at catalogURL: the first and the last of them, which
// are one where n is 1.
func (cw *castWorld) replicas(t *testing.T, n int, catalogURL string) (first, last http.Handler) {
	t.Helper()
	first = cw.replicaOn(t, cw.st, catalogURL)
	if n == 1 {
		return first, first
	}
	other, err := store.New(context.Background(), cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	return first, cw.replicaOn(t, other, catalogURL)
}

// alive fails t unless a beat of the session id is answered 204.
func alive(t *testing.T, what string, h http.Handler, header http.Header, id string) {
	t.Helper()
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", header, `{"state":"playing"}`); w.Code != http.StatusNoContent {
		t.Errorf("%s: its beat is answered %d %q, want 204", what, w.Code, w.Body)
	}
}

// openedID is the id of the session w opened.
func openedID(t *testing.T, what string, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("%s: %d %q, want 201", what, w.Code, w.Body)
	}
	id, _ := answer(t, w)["id"].(string)
	return id
}

// Two openings of one device whose writes cross leave the one asked for last
// alive, on one replica and on two. The late one is answered as ended by the
// person themselves, with no session and no pass, and nothing is kept of it.
func TestALateOpeningEndsNoLaterOne(t *testing.T) {
	for name, servers := range map[string]int{"one server": 1, "two servers": 2} {
		t.Run(name, func(t *testing.T) {
			cw := newCastWorld(t)
			catalog := newHeldCatalog(t, cw, castFilm)
			first, second := cw.replicas(t, servers, catalog.URL)
			kid := bearerWith(t, cw.is, "kid-1", nil)

			late := catalog.opens(t, first, kid, "play", castFilm, playPhone)
			// The viewer picks another title, or the app asks again.
			id, _ := opensPlay(t, second, kid, "zap", castOther, playPhone)
			catalog.letGo()

			w := <-late
			endedBy(t, "the late opening", w, "self")
			if strings.Contains(w.Body.String(), `"stream"`) || strings.Contains(w.Body.String(), `"id"`) {
				t.Errorf("the late opening is given a session: %q", w.Body)
			}
			alive(t, "the one asked for last", first, kid, id)
			if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 1 {
				t.Errorf("%d sessions kept, want the one asked for last alone", n)
			}
		})
	}
}

// A late opening counts toward no limit and is not in the admin's list, also
// where the one asked for after it has ended meanwhile; and where the person
// is at their limit by then, it is answered as ended, not refused for it.
func TestALateOpeningCountsForNothing(t *testing.T) {
	for name, fullBefore := range map[string]bool{"a place is free": false, "the limit is reached": true} {
		t.Run(name, func(t *testing.T) {
			cw := newCastWorld(t)
			catalog := newHeldCatalog(t, cw, castFilm)
			h, _ := cw.replicas(t, 1, catalog.URL)
			kid, admin := limited(t, cw.is, "kid-1", 1, nil), adminNamed(t, cw.is)

			late := catalog.opens(t, h, kid, "play", castFilm, playPhone)
			id, _ := opensPlay(t, h, kid, "play", castOther, playPhone)
			// The viewer leaves that one again.
			if w := send(h, http.MethodDelete, playSessionsRoute+"/"+id, kid, ""); w.Code != http.StatusNoContent {
				t.Fatalf("the end: %d %q", w.Code, w.Body)
			}
			var tv string
			if fullBefore {
				tv, _ = opensPlay(t, h, kid, "play", castOther, playTV)
			}
			catalog.letGo()
			endedBy(t, "the late opening", <-late, "self")

			listed := playingNow(t, do(h, http.MethodGet, adminStreamsRoute, admin))
			if !fullBefore {
				if len(listed) != 0 {
					t.Errorf("the admin's list: %v, want none", listed)
				}
				openedID(t, "another device's opening after it", opensOn(h, kid, "play", playTV))
			} else if len(listed) != 1 || listed[0]["id"] != tv {
				t.Errorf("the admin's list: %v, want the TV's alone", listed)
			}
		})
	}
}

// Openings in order are as before: each ends the one before it on the device,
// on whichever replica; and one that replaces another device's, after its
// stream was stopped, opens.
func TestOpeningsInOrderEndTheOneBefore(t *testing.T) {
	cw := newCastWorld(t)
	first, second := cw.replicas(t, 2, cw.kat.URL)
	kid := limited(t, cw.is, "kid-1", 1, nil)
	before := ""
	for i, h := range []http.Handler{first, second, first, second} {
		id := openedID(t, "an opening in order", opensOn(h, kid, "play", playPhone))
		alive(t, "the newest", h, kid, id)
		if i > 0 {
			endedBy(t, "the one before it", send(h, http.MethodPost, playSessionsRoute+"/"+before+"/beat", kid, `{}`), "self")
		}
		before = id
	}
	// Stop and play here.
	if got := idsOf(tooMany(t, "the TV at the limit", opensOn(first, kid, "play", playTV), 1)); len(got) != 1 || got[0] != before {
		t.Fatalf("the streams %v, want the phone's", got)
	}
	if w := send(first, http.MethodDelete, playSessionsRoute+"/"+before, kid, ""); w.Code != http.StatusNoContent {
		t.Fatalf("the stop: %d %q", w.Code, w.Body)
	}
	alive(t, "the one that replaces it", second, kid, openedID(t, "after the stop", opensOn(second, kid, "play", playTV)))
}

// What a late player's opening is not held to: another account's opening on
// the device, the download's beside it, a cast from the phone, and another
// device's, each asked for after it.
func TestALateOpeningIsLateOnlyBesideItsOwn(t *testing.T) {
	cw := newCastWorld(t)
	catalog := newHeldCatalog(t, cw, castFilm)
	h, _ := cw.replicas(t, 1, catalog.URL)
	kid, parent := bearerWith(t, cw.is, "kid-1", nil), bearerWith(t, cw.is, "parent-1", nil)

	late := catalog.opens(t, h, kid, "play", castFilm, playPhone)
	parents, _ := opensPlay(t, h, parent, "play", castOther, playPhone)
	download, _ := opensPlay(t, h, kid, "download", castOther, playPhone)
	cast, _ := opensPlay(t, h, kid, "play", castOther, playPhone+"/cast")
	tv, _ := opensPlay(t, h, kid, "play", castOther, playTV)
	catalog.letGo()

	alive(t, "the late one", h, kid, openedID(t, "the late opening", <-late))
	alive(t, "the other account's", h, parent, parents)
	alive(t, "the download", h, kid, download)
	alive(t, "the cast", h, kid, cast)
	alive(t, "the TV's", h, kid, tv)
}

// A download's opening is written as before, in the order of the writes.
func TestALateDownloadIsWrittenAsBefore(t *testing.T) {
	cw := newCastWorld(t)
	catalog := newHeldCatalog(t, cw, castFilm)
	h, _ := cw.replicas(t, 1, catalog.URL)
	kid := bearerWith(t, cw.is, "kid-1", nil)

	late := catalog.opens(t, h, kid, "download", castFilm, playPhone)
	id, _ := opensPlay(t, h, kid, "download", castOther, playPhone)
	catalog.letGo()

	alive(t, "the late download", h, kid, openedID(t, "the late download", <-late))
	endedBy(t, "the one written before it", send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{}`), "self")
}

// A client that has gone before its session is written gets none written: the
// write waits its turn here, and the client goes meanwhile.
func TestAnOpeningOfAClientThatWentIsNotWritten(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	// The turn of the person's openings, held (store's playLock).
	turn, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = turn.Rollback(ctx) }()
	if _, err := turn.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('play:' || $1, 0))`, "kid-gone"); err != nil {
		t.Fatal(err)
	}

	client, leave := context.WithCancel(ctx)
	defer leave()
	req, err := http.NewRequestWithContext(client, http.MethodPost, srv.URL+playSessionsRoute,
		strings.NewReader(playJSON("play", castFilm, playPhone, nil)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = bearerWith(t, cw.is, "kid-gone", nil)
	go func() {
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	waiting := func() (n int) {
		if err := turn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pg_backend_pid() = ANY(pg_blocking_pids(pid))`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for limit := time.Now().Add(10 * time.Second); waiting() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the opening never waited for its turn")
		}
	}
	leave()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the opening goes on for a client that went")
	}
	if err := turn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 0 {
		t.Errorf("%d sessions written for a client that went", n)
	}
}
