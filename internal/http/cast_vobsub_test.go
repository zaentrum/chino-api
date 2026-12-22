package http

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// The addresses of a cast session's VobSub subtitle of title: its index, at
// the address every subtitle has, and its pictures.
func castVobSubIndex(title string) string { return "/api/v1/cast/play/subs/vob-" + title + ".vtt" }
func castVobSubAt(title string) string    { return "/api/v1/cast/play/subs/vob-" + title + ".sub" }

// A VobSub subtitle plays through a cast session: the session's list names
// both its files, the index and the pictures are each passed as they come, of
// their types and of any size, and chino-stream is asked for each by the id
// with the session's pass in the header. The sender's own list names both at
// the sender's own addresses.
func TestACastSessionPlaysAVobSubSubtitle(t *testing.T) {
	cw := newCastWorld(t)
	sw := &castSwitch{}
	sw.set(typed("text/plain", func(*http.Request) []byte { return nil })) // what the mint asks chino-stream
	origin := newCastOrigin(t, sw.answer)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	origin.take()

	w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/subtitles", castHeader(session))
	list, _ := answerOf(t, w)["subtitles"].([]any)
	var pictures []string
	for _, e := range list {
		s, _ := e.(map[string]any)
		if p, has := s["pictures_url"]; has {
			pictures = append(pictures, s["id"].(string))
			if s["url"] != castVobSubIndex(castFilm) || p != castVobSubAt(castFilm) || s["format"] != "vobsub" {
				t.Errorf("the VobSub subtitle: %v", s)
			}
		}
	}
	if len(pictures) != 1 || pictures[0] != "vob-"+castFilm {
		t.Errorf("the subtitles with a second address: %v, want the VobSub one alone: %s", pictures, w.Body)
	}
	if w := do(h, "GET", "/api/v1/items/"+castFilm+"/subtitles", sender); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"pictures_url":"/api/v1/play/subs/vob-`+castFilm+`.sub"`) || strings.Contains(w.Body.String(), "/api/v1/cast/") {
		t.Errorf("the sender's own list: %d %s", w.Code, w.Body)
	}

	big := bitmapBytes(3*maxHeld + 17)
	for _, c := range []struct{ path, upstream, typ string }{
		{castVobSubIndex(castFilm), "/api/play/subs/vob-" + castFilm + ".vtt", "application/x-vobsub"},
		{castVobSubAt(castFilm), "/api/play/subs/vob-" + castFilm + ".sub", "application/octet-stream"},
	} {
		sw.set(typed(c.typ, func(*http.Request) []byte { return big }))
		header := castHeader(session)
		header.Set("Range", "bytes=0-99")
		w := do(h, "GET", c.path+"?stream=tv-own&token=tv-own", header)
		got := origin.take()
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != c.typ || !bytes.Equal(w.Body.Bytes(), big) ||
			w.Header().Get("Cache-Control") != "private" {
			t.Errorf("%s: %d %q, %d bytes; want the file as it came, %s", c.path, w.Code, w.Header(), w.Body.Len(), c.typ)
		}
		passOf(t, c.path, got)
		if got[0].URL.Path != c.upstream || got[0].URL.RawQuery != "" || got[0].Header.Get("Range") != "" {
			t.Errorf("%s went upstream as %s?%s, range %q; want %s", c.path, got[0].URL.Path, got[0].URL.RawQuery, got[0].Header.Get("Range"), c.upstream)
		}
	}

	// The pictures are a file's bytes alone: an answer of another type is
	// held and cleaned of the pass, as a text's.
	sw.set(typed("application/vnd.apple.mpegurl", playlistBody))
	w = do(h, "GET", castVobSubAt(castFilm), castHeader(session))
	if pass := passOf(t, "another type", origin.take()); w.Code != http.StatusOK || w.Body.String() != castCleanPlaylist || holdsPass(w.Body.String(), pass) {
		t.Errorf("the pictures answered as a playlist: %d %q, want it cleaned", w.Code, w.Body)
	}
}

// The second file is held as the first: a session of another title, a
// subtitle the session's list does not name and one that has no second file
// open nothing, and nothing goes upstream.
func TestACastSessionsVobSubPicturesAreHeldToItsTitleAndItsList(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	film := castOf(t, h, sender, castFilm)
	other := castOf(t, h, sender, castOther)
	cw.up.take()

	refusedWith(t, "another title's pass", do(h, "GET", castVobSubAt(castFilm), castHeader(other)), http.StatusForbidden, "cast_other_title")
	refusedWith(t, "another title's file", do(h, "GET", castVobSubAt(castOther), castHeader(film)), http.StatusForbidden, "cast_other_title")
	refusedWith(t, "no session", do(h, "GET", castVobSubAt(castFilm), nil), http.StatusUnauthorized, "cast_session_missing")
	for _, id := range []string{"vob-nothing", "vob-" + castFilm + "0", "vob-" + castFilm + "%2Fitems%2F" + castOther} {
		refusedWith(t, "an unknown file "+id, do(h, "GET", "/api/v1/cast/play/subs/"+id+".sub", castHeader(film)), http.StatusForbidden, "cast_other_title")
	}
	for _, id := range []string{"sub-" + castFilm, "pgs-" + castFilm} {
		if w := do(h, "GET", "/api/v1/cast/play/subs/"+id+".sub", castHeader(film)); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("a second file of %s: %d %q, want 404 not found", id, w.Code, w.Body)
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("went upstream: %v", got)
	}
}
