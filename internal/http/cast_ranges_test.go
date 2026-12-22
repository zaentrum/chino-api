package http

import (
	"net/http"
	"testing"
)

// A cast route which takes no Range upstream answers with the whole file, so
// it says no Accept-Ranges, whatever upstream says of its own; a route of
// media bytes, which passes the TV's Range on, keeps upstream's.
func TestACastRouteWhichSendsTheWholeFileSaysNoAcceptRanges(t *testing.T) {
	cw := newCastWorld(t)
	sw := &castSwitch{}
	sw.set(typed("text/plain", func(*http.Request) []byte { return nil })) // what the mint asks chino-stream
	origin := newCastOrigin(t, sw.answer)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)

	for _, c := range []struct{ name, path, typ, ranges string }{
		{"a VobSub subtitle's pictures", castVobSubAt(castFilm), "application/octet-stream", ""},
		{"a VobSub subtitle's index", castVobSubIndex(castFilm), "application/x-vobsub", ""},
		{"a PGS subtitle", "/api/v1/cast/play/subs/pgs-" + castFilm + ".vtt", "application/pgs", ""},
		{"a font", "/api/v1/cast/play/fonts/font-" + castFilm + ".ttf", "font/ttf", ""},
		{"a poster", "/api/v1/cast/items/" + castFilm + "/poster", "image/jpeg", ""},
		{"a text", "/api/v1/cast/play/subs/sub-" + castFilm + ".ass", "text/x-ssa", ""},
		{"a segment", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-1.m4s", "video/iso.segment", "bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sw.set(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", c.typ)
				w.Header().Set("Accept-Ranges", "bytes")
				_, _ = w.Write(bitmapBytes(4096))
			})
			header := castHeader(session)
			header.Set("Range", "bytes=0-99")
			w := do(h, "GET", c.path, header)
			if got := w.Header().Get("Accept-Ranges"); w.Code != http.StatusOK || w.Body.Len() != 4096 || got != c.ranges {
				t.Errorf("%d, %d bytes, Accept-Ranges %q; want 200, the whole file, %q", w.Code, w.Body.Len(), got, c.ranges)
			}
		})
	}
}
