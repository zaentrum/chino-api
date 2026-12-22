package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// A VobSub subtitle's two files for a signed-in app (#57): its index at the
// url every subtitle has, its pictures at pictures_url.

// vobPictures is the address of the pictures of title's VobSub subtitle.
func vobPictures(title string) string { return "/api/v1/play/subs/vob-" + title + ".sub" }

// The list names both files of a VobSub subtitle, the pictures in a field of
// their own; every other field of it, and every subtitle of another form, is
// listed as before. Both addresses it names are served.
func TestAVobSubSubtitleIsListedWithBothItsFiles(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	person := bearerWith(t, cw.is, "kid-1", nil)
	w := do(h, "GET", "/api/v1/items/"+castFilm+"/subtitles", person)
	var list struct {
		Subtitles []json.RawMessage `json:"subtitles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); w.Code != http.StatusOK || err != nil {
		t.Fatalf("the list: %d %s", w.Code, w.Body)
	}
	got := make([]string, len(list.Subtitles))
	for i, s := range list.Subtitles {
		got[i] = string(s)
	}
	if want := []string{
		`{"id":"sub-` + castFilm + `","lang":"en","format":"webvtt","url":"/api/v1/play/subs/sub-` + castFilm +
			`.vtt","styled":{"url":"/api/v1/play/subs/sub-` + castFilm + `.ass","format":"ass"}}`,
		`{"id":"pgs-` + castFilm + `","lang":"de","format":"pgs","url":"/api/v1/play/subs/pgs-` + castFilm + `.vtt"}`,
		`{"id":"vob-` + castFilm + `","lang":"fr","format":"vobsub","url":"/api/v1/play/subs/vob-` + castFilm +
			`.vtt","pictures_url":"` + vobPictures(castFilm) + `"}`,
	}; !slices.Equal(got, want) {
		t.Errorf("the list:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	cw.up.take()
	for _, path := range []string{"/api/v1/play/subs/vob-" + castFilm + ".vtt", vobPictures(castFilm)} {
		if w := do(h, "GET", path, person); w.Code != http.StatusOK || len(cw.up.take()) != 1 {
			t.Errorf("%s: %d %q", path, w.Code, w.Body)
		}
	}
}

// The pictures are passed as chino-stream serves them, a range of them too,
// with the pass the app sent; and are kept by the person's own browser alone,
// though chino-stream lets every cache keep them.
func TestAVobSubSubtitlesPicturesAreProxied(t *testing.T) {
	pictures := bitmapBytes(1 << 20)
	stream := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/play/subs/v1.sub" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(pictures))
	})
	h := streamRouter(t, stream.URL)
	tok := streamToken(t)
	at := "/api/v1/play/subs/v1.sub?stream=" + tok
	w := do(h, "GET", at, nil)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pictures) || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("the pictures: %d %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	if c := w.Header().Get("Cache-Control"); !strings.Contains(c, "private") || strings.Contains(c, "public") {
		t.Errorf("the pictures are kept by %q, want the browser alone", c)
	}
	if got := stream.take(); !slices.Equal(got, []string{"GET /api/play/subs/v1.sub?stream=" + tok}) {
		t.Errorf("chino-stream got %q", got)
	}
	w = do(h, "GET", at, http.Header{"Range": {"bytes=2048-4095"}})
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), pictures[2048:4096]) {
		t.Errorf("a range of them: %d, %d bytes", w.Code, w.Body.Len())
	}
}

// The pictures are served to whoever may play the title and to nobody else:
// not without a credential, and to a person limited by age or to some
// libraries, by their bearer or their pass, only where their limits allow the
// title. What is refused goes nowhere upstream.
func TestAVobSubSubtitlesPicturesAreHeldToThePersonsLimits(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	twelve := 12
	pass, _, err := signer.MintPass("kid-1", auth.Rights{MaxRating: &twelve}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	kid := bearerWith(t, cw.is, "kid-1", 12)
	cw.up.take()
	for _, c := range []struct {
		what, path string
		header     http.Header
		want       int
	}{
		{"no credential", vobPictures(castFilm), nil, http.StatusUnauthorized},
		{"a forged pass", vobPictures(castFilm) + "?stream=" + pass + "x", nil, http.StatusUnauthorized},
		{"a capped bearer, a title above the cap", vobPictures(castAdult), kid, http.StatusNotFound},
		{"a capped pass, a title above the cap", vobPictures(castAdult) + "?stream=" + pass, nil, http.StatusNotFound},
		{"a capped pass, no subtitle's id", "/api/v1/play/subs/vob-none.sub?stream=" + pass, nil, http.StatusNotFound},
		{"a capped bearer, a title it allows", vobPictures(castFilm), kid, http.StatusOK},
		{"a capped pass, a title it allows", vobPictures(castFilm) + "?stream=" + pass, nil, http.StatusOK},
	} {
		w := do(h, "GET", c.path, c.header)
		asked := len(cw.up.take())
		if w.Code != c.want || (asked == 1) != (c.want == http.StatusOK) {
			t.Errorf("%s: %d %q, %d requests upstream; want %d", c.what, w.Code, w.Body, asked, c.want)
		}
	}

	is := newIssuer(t)
	sw := newShelfWorld(t, is, testStore(t), everyTitle, false)
	kids := limitedTo(t, is, "limited", []string{"kids"})
	for title, want := range map[string]int{"k-film": http.StatusOK, "zz-film": http.StatusNotFound} {
		sw.stream.take()
		w := do(sw.h, "GET", vobPictures(title), kids)
		if asked := len(sw.stream.take()); w.Code != want || (asked == 1) != (want == http.StatusOK) {
			t.Errorf("a person of the library kids, %s: %d %q, %d requests upstream; want %d", title, w.Code, w.Body, asked, want)
		}
	}
}
