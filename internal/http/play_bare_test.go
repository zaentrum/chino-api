package http

import (
	"net/http"
	"testing"
)

// The bare play path of a title is no route, signed in or in a cast session:
// chino-stream serves only what is below it.
func TestTheBarePlayPathIsNoRoute(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	cw.up.take()
	for path, header := range map[string]http.Header{
		"/api/v1/items/" + castFilm + "/play":      sender,
		"/api/v1/cast/items/" + castFilm + "/play": castHeader(session),
	} {
		if w := do(h, "GET", path, header); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found\n" {
			t.Errorf("%s: %d %q, want no route", path, w.Code, w.Body)
		}
		if got := cw.up.take(); len(got) != 0 {
			t.Errorf("%s went upstream: %v", path, got)
		}
	}
}
