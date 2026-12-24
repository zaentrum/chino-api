package http

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// A cast is for one title: nothing of it opens the collections, neither the
// page of them, nor one, nor a picture of one. Not the cast pass, not the
// session it is traded for, and not the pass the session's requests go
// upstream with, each brought every way a credential comes. Nothing is asked
// of the catalog or of the catalog manager for any.
func TestLC15ACastOpensNoCollection(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	titles := newCastCatalog(t).Config.Handler
	kat := newUpstreamOf(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/collections") {
			titles.ServeHTTP(w, r)
			return
		}
		saysHeld(w, r)
		if r.URL.Path == "/api/v1/collections" {
			jsonBody(w, aPage)
			return
		}
		jsonBody(w, aCollection)
	})
	manager := newUpstreamOf(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "picture")
	})
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: kat.URL, StreamBaseURL: newCastUpstream(t).URL, ArtworkBaseURL: manager.URL,
		StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	person := bearerWith(t, is, "person-1", nil)
	session := castOf(t, h, person, castFilm)
	untraded := mintCastPass(t, h, person, castFilm)
	// The pass the session's request goes upstream with, as the catalog
	// manager gets it for the title's own poster.
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/poster", castHeader(session)); w.Code != http.StatusOK {
		t.Fatalf("the cast title's poster: %d %q", w.Code, w.Body)
	}
	upstream := manager.one(t).query.Get("stream")
	if upstream == "" {
		t.Fatal("the catalog manager got no pass")
	}
	routes := []string{"/api/v1/collections", "/api/v1/collections/c-1",
		"/api/v1/collections/c-1/poster", "/api/v1/collections/c-1/backdrop"}
	// The sender's own sign-in opens each: the fakes answer them.
	for _, path := range routes {
		if w := do(h, "GET", path, person.Clone()); w.Code != http.StatusOK {
			t.Fatalf("%s with the sender's sign-in: %d %q", path, w.Code, w.Body)
		}
	}
	kat.take()
	manager.take()
	for what, value := range map[string]string{"the cast pass": untraded, "the cast session": session, "the upstream pass": upstream} {
		for _, path := range routes {
			for how, c := range map[string]struct{ query, authorization string }{
				"as Cast":    {"", "Cast " + value},
				"as Bearer":  {"", "Bearer " + value},
				"as Stream":  {"", "Stream " + value},
				"in ?stream": {"?stream=" + url.QueryEscape(value), ""},
				"in ?token":  {"?token=" + url.QueryEscape(value), ""},
			} {
				header := http.Header{}
				if c.authorization != "" {
					header.Set("Authorization", c.authorization)
				}
				if w := do(h, "GET", path+c.query, header); w.Code != http.StatusUnauthorized {
					t.Errorf("%s with %s %s: %d %q, want 401", path, what, how, w.Code, w.Body)
				}
			}
		}
	}
	// Nor is there a collection route among a cast session's own.
	for _, path := range routes {
		cast := "/api/v1/cast/" + strings.TrimPrefix(path, "/api/v1/")
		if w := do(h, "GET", cast, castHeader(session)); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %q, want 404", cast, w.Code, w.Body)
		}
	}
	if got, pictures := kat.take(), manager.take(); len(got) != 0 || len(pictures) != 0 {
		t.Errorf("asked for a cast: the catalog %+v, the catalog manager %+v", got, pictures)
	}
}
