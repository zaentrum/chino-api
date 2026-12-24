package http

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zaentrum/chino-api/internal/store"
)

// A download's session (#63): its pass is for its own title alone, and an
// account has store.MaxDownloadSessions of them alive at most.

// anyTitle are the routes a download's pass opens for every title: pictures,
// which an episode's download takes from its series.
var anyTitle = []string{
	"/api/v1/collections/{id}/backdrop",
	"/api/v1/collections/{id}/poster",
	"/api/v1/items/{id}/backdrop",
	"/api/v1/items/{id}/poster",
	"/api/v1/people/{id}/profile",
}

// noTitles are the media routes of no one title.
var noTitles = []string{"/api/v1/play/packaged-ids", "/api/v1/play/zap-feed"}

// otherTitle fails t unless w is 403 download_other_title, kept by no cache.
func otherTitle(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	refusedWith(t, what, w, http.StatusForbidden, "download_other_title")
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: kept by %q", what, w.Header().Get("Cache-Control"))
	}
}

// Every media route answers a download's pass for the title its session was
// opened for: the title, its extras, its subtitles and fonts, its trickplay.
// For any other title, and on a route of none, it is 403 and nothing goes
// upstream; pictures alone are served of every title. A route added to the
// group is held until it is said to be a picture's.
func TestADownloadsPassOpensItsOwnTitleAlone(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	for name, person := range map[string]http.Header{"no limits": bearerWith(t, cw.is, "parent-1", nil), "a cap": bearerWith(t, cw.is, "kid-1", 12)} {
		_, pass := opensPlay(t, h, person, "download", castFilm, playPhone)
		held := 0
		for _, route := range mediaRoutes(t, h) {
			ask := func(title string) *httptest.ResponseRecorder {
				cw.up.take()
				return do(h, route[0], pathOf(route[1], title)+"?stream="+pass, nil)
			}
			if slices.Contains(noTitles, route[1]) {
				otherTitle(t, name+", "+route[1], ask(""))
				if n := len(cw.up.take()); n != 0 {
					t.Errorf("%s, %s: went upstream", name, route[1])
				}
				continue
			}
			w := ask(castFilm)
			// The fake chino-stream answers some of them with a failure.
			if got := cw.up.take(); slices.Contains([]int{401, 403, 404, 410}, w.Code) || len(got) != 1 || got[0].stream != pass {
				t.Errorf("%s, %s of its own title: %d %q, %d requests upstream", name, route[1], w.Code, w.Body, len(got))
			}
			w = ask(castOther)
			got := cw.up.take()
			if slices.Contains(anyTitle, route[1]) {
				if w.Code != http.StatusOK || len(got) != 1 {
					t.Errorf("%s, %s of another title: %d %q, want the picture", name, route[1], w.Code, w.Body)
				}
				continue
			}
			held++
			otherTitle(t, name+", "+route[1]+" of another title", w)
			if len(got) != 0 {
				t.Errorf("%s, %s of another title went upstream", name, route[1])
			}
			if w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Errorf("%s, %s: a player of another origin can't read why", name, route[1])
			}
		}
		if held < 35 {
			t.Errorf("%s: %d routes held to the title, want 35 and more", name, held)
		}
	}
}

// What names no title of the catalog's, or its own title spelt otherwise, is
// another title too, on a route of a title and of a subtitle; and the answer
// is the same for a title there is, one there is not and one above the
// person's cap.
func TestADownloadsPassSaysNothingOfAnotherTitle(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	_, pass := opensPlay(t, h, bearerWith(t, cw.is, "kid-1", 12), "download", castFilm, playPhone)
	var first string
	for _, path := range []string{
		"/api/v1/items/" + castOther + "/play/master.m3u8", "/api/v1/items/" + castAdult + "/play/master.m3u8",
		"/api/v1/items/0f000000-0000-4000-8000-00000000ffff/play/master.m3u8", "/api/v1/items/film/play/master.m3u8",
		"/api/v1/items/" + strings.ToUpper(castFilm) + "/play/master.m3u8", "/api/v1/items/" + castFilm + "%20/play/master.m3u8",
		"/api/v1/play/subs/sub-" + castOther + ".vtt", "/api/v1/play/subs/sub-" + castAdult + ".vtt", "/api/v1/play/subs/none.vtt",
		"/api/v1/play/fonts/none.ttf",
	} {
		w := do(h, "GET", path+"?stream="+pass, nil)
		otherTitle(t, path, w)
		if first == "" {
			first = w.Body.String()
		}
		if w.Body.String() != first {
			t.Errorf("%s: %q, want what every other title is answered, %q", path, w.Body, first)
		}
	}
}

// chino-stream, asked past chino-api with a download's pass, holds it to its
// title too: the pass carries the mark of a cast session's, which its
// verifier reads. A player's pass has none.
func TestADownloadsPassCarriesItsTitlesMark(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", 12)
	id, pass := opensPlay(t, h, kid, "download", castFilm, playPhone)
	if u := userPartOf(t, pass); u != "kid-1;sid="+id+";item="+castFilm+";max_rating=12" {
		t.Errorf("the pass is of %q", u)
	}
	if p, err := streamVerifyPass(streamKey(), pass); err != nil || !p.mayServe(castFilm) || p.mayServe(castOther) {
		t.Errorf("chino-stream's verifier reads %+v %v", p, err)
	}
	for path, code := range map[string]int{
		"/api/play/" + castFilm + "/master.m3u8":   http.StatusOK,
		"/api/play/subs/sub-" + castFilm + ".vtt":  http.StatusOK,
		"/api/play/" + castOther + "/master.m3u8":  http.StatusForbidden,
		"/api/play/subs/sub-" + castOther + ".vtt": http.StatusForbidden,
	} {
		resp, err := http.Get(cw.up.URL + path + "?stream=" + pass)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != code {
			t.Errorf("chino-stream asked %s: %d %q, want %d", path, resp.StatusCode, body, code)
		}
	}
	for _, kind := range []string{"play", "zap"} {
		id, pass := opensPlay(t, h, kid, kind, castFilm, playPhone)
		if u := userPartOf(t, pass); u != "kid-1;sid="+id+";max_rating=12" {
			t.Errorf("the pass of %s is of %q", kind, u)
		}
	}
}

// A player goes on to the next title with the pass it has, before the beat
// that names it: the next episode, the next card of zap, an extra. No app
// that plays with a session is refused.
func TestAPlayersPassStillPlaysTheNextTitle(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	person := bearerWith(t, cw.is, "parent-1", nil)
	for _, kind := range []string{"play", "zap"} {
		_, pass := opensPlay(t, h, person, kind, castE1, playPhone)
		for _, path := range []string{
			"/api/v1/items/" + castE2 + "/play/master.m3u8",
			"/api/v1/items/" + castOther + "/play/master.m3u8", "/api/v1/items/" + castOther + "/play/v0/seg-00001.m4s",
			"/api/v1/items/" + castOther + "/play/trickplay/thumbnails.vtt", "/api/v1/items/" + castOther + "/poster",
			"/api/v1/items/" + castOther + "/extras/" + castExtra + "/play/master.m3u8",
			"/api/v1/play/subs/sub-" + castOther + ".vtt", "/api/v1/play/fonts/font-" + castOther + ".ttf",
			"/api/v1/play/packaged-ids", "/api/v1/play/zap-feed",
		} {
			cw.up.take()
			w := do(h, "GET", path+"?stream="+pass, nil)
			if w.Code != http.StatusOK && !strings.HasSuffix(path, "/thumbnails.vtt") || len(cw.up.take()) != 1 {
				t.Errorf("%s, %s: %d %q, want it asked upstream", kind, path, w.Code, w.Body)
			}
		}
	}
}

// A file of several episodes is downloaded with the id of its holder, as its
// subtitles and fonts are the holder's: the holder's pass opens all of it. The opening
// for an episode the holder covers is refused with the holder's id, and opens
// and ends nothing; a player's opening for it is not, nor a download of an
// extra of its own.
func TestADownloadOfAFileOfSeveralEpisodesIsOpenedForItsHolder(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", 12)
	id, pass := opensPlay(t, h, kid, "download", castE1, playPhone)
	for _, path := range []string{"/api/v1/items/" + castE1 + "/play/master.m3u8", "/api/v1/items/" + castE1 + "/play/v0/seg-00001.m4s",
		"/api/v1/play/subs/sub-" + castE1 + ".vtt", "/api/v1/play/subs/sub-" + castE1 + ".ass", "/api/v1/play/subs/vob-" + castE1 + ".sub", "/api/v1/play/fonts/font-" + castE1 + ".ttf"} {
		if w := do(h, "GET", path+"?stream="+pass, nil); w.Code != http.StatusOK {
			t.Errorf("%s with the holder's pass: %d %q", path, w.Code, w.Body)
		}
	}
	w := send(h, http.MethodPost, playSessionsRoute, kid, playJSON("download", castE2, playPhone, nil))
	refusedWith(t, "a download of the covered episode", w, http.StatusConflict, "episode_covered")
	if values, _ := answerOf(t, w)["values"].(map[string]any); values["coveredBy"] != castE1 {
		t.Errorf("the refusal names %v, want the holder", values)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE ended_at IS NULL AND id = $1`, id); n != 1 {
		t.Error("the refused opening ended the download under way")
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 1 {
		t.Errorf("%d sessions after the refusal, want the holder's alone", n)
	}
	opensPlay(t, h, kid, "play", castE2, playPhone)
	w = send(h, http.MethodPost, playSessionsRoute, kid, playJSON("download", castE2, playPhone, map[string]any{"extraId": castExtra}))
	if w.Code != http.StatusCreated {
		t.Errorf("a download of the covered episode's extra: %d %q", w.Code, w.Body)
	}
}

// A download's own title is held to the person's cap with its pass, its
// subtitles and fonts among it: rated above the cap after the opening, it is
// 404 on all of them.
func TestADownloadsOwnTitleIsHeldToTheCap(t *testing.T) {
	cw := newCastWorld(t)
	_, pass := opensPlay(t, cw.router(t), bearerWith(t, cw.is, "kid-1", 12), "download", castFilm, playPhone)
	paths := []string{"/api/v1/items/" + castFilm + "/play/master.m3u8", "/api/v1/play/subs/sub-" + castFilm + ".vtt",
		"/api/v1/play/subs/sub-" + castFilm + ".ass", "/api/v1/play/subs/vob-" + castFilm + ".sub",
		"/api/v1/play/fonts/font-" + castFilm + ".ttf"}
	for age, code := range map[int]int{12: http.StatusOK, 18: http.StatusNotFound} {
		cw.kat.rate(castFilm, age)
		// A chino-api that has kept no answer of the catalog's.
		h := cw.router(t)
		for _, path := range paths {
			cw.up.take()
			w := do(h, "GET", path+"?stream="+pass, nil)
			if n := len(cw.up.take()); w.Code != code || (n == 1) != (code == http.StatusOK) {
				t.Errorf("%s, the title rated %d: %d %q, %d requests upstream, want %d", path, age, w.Code, w.Body, n, code)
			}
		}
	}
}

// A download's session keeps the title it was opened for: a beat that names
// another leaves it, so that an admin reads what the pass is for.
func TestADownloadsBeatNamesNoOtherTitle(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	id, pass := opensPlay(t, h, kid, "download", castFilm, playPhone)
	w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{"state":"playing","itemId":"`+castOther+`","extraId":"`+castExtra+`","height":1080}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("the beat: %d %q", w.Code, w.Body)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND item_id = $2 AND extra_id IS NULL AND height = 1080`, id, castFilm); n != 1 {
		t.Error("the download's session names another title than its own")
	}
	otherTitle(t, "the title the beat named", do(h, "GET", "/api/v1/items/"+castOther+"/play/master.m3u8?stream="+pass, nil))
}

// A download that ended is told so before anything of its title, on a play
// route of its own and of another; the pass of the one after it on the same
// phone opens the next title of the queue, and the subtitles of the one
// before still come with that one's.
func TestAQueueOfDownloadsTakesASessionATitle(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	_, first := opensPlay(t, h, kid, "download", castE1, playPhone)
	_, second := opensPlay(t, h, kid, "download", castFilm, playPhone)
	master := func(title, pass string) *httptest.ResponseRecorder {
		return do(h, "GET", "/api/v1/items/"+title+"/play/master.m3u8?stream="+pass, nil)
	}
	endedBy(t, "the title before, its session over", master(castE1, first), "self")
	endedBy(t, "another title with that pass", master(castFilm, first), "self")
	if w := master(castFilm, second); w.Code != http.StatusOK {
		t.Errorf("the next title: %d %q", w.Code, w.Body)
	}
	otherTitle(t, "the title before, with the next one's pass", master(castE1, second))
	if w := do(h, "GET", "/api/v1/play/subs/sub-"+castE1+".vtt?stream="+first, nil); w.Code != http.StatusOK {
		t.Errorf("the subtitles of the title before: %d %q", w.Code, w.Body)
	}
}

// tooManyDownloads fails t unless w is 409 too_many_downloads, and answers its
// sessions.
func tooManyDownloads(t *testing.T, what string, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	refusedWith(t, what, w, http.StatusConflict, "too_many_downloads")
	var body map[string]json.RawMessage
	var sessions []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || json.Unmarshal(body["sessions"], &sessions) != nil ||
		string(body["maxDownloads"]) != "5" || body["maxStreams"] != nil || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: %q %q (%v)", what, w.Header().Get("Cache-Control"), w.Body, err)
	}
	return sessions
}

// An account has five downloads alive at once, each on a device of its own.
// The sixth is refused with the five, newest first, and opens and ends
// nothing; a device that has one opens its next all the same, a player is not
// counted and not refused, and another account has its own five. One that is
// ended frees its place.
func TestAnAccountHasFiveDownloadsAtOnce(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	opensPlay(t, h, kid, "play", castFilm, deviceN(100))
	var ids []string
	for n := range store.MaxDownloadSessions {
		id, _ := opensPlay(t, h, kid, "download", castFilm, deviceN(n))
		ids = append([]string{id}, ids...)
	}
	sessions := tooManyDownloads(t, "a sixth", opensOn(h, kid, "download", deviceN(50)))
	if got := idsOf(sessions); !slices.Equal(got, ids) {
		t.Fatalf("the downloads %v, want %v", got, ids)
	}
	if s := sessions[0]; s["title"] != "Title "+castFilm || s["startedAt"] == nil || len(s) != 4 {
		t.Errorf("a download as it is listed: %v", s)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE ended_at IS NULL`); n != 6 {
		t.Errorf("%d sessions alive after the refusal, want 6", n)
	}
	next, _ := opensPlay(t, h, kid, "download", castOther, deviceN(4))
	opensPlay(t, h, kid, "play", castFilm, deviceN(50))
	opensPlay(t, h, bearerWith(t, cw.is, "parent-1", nil), "download", castFilm, deviceN(50))
	tooManyDownloads(t, "a sixth, after a device opened its next", opensOn(h, kid, "download", deviceN(50)))

	if w := do(h, http.MethodDelete, playSessionsRoute+"/"+next, kid); w.Code != http.StatusNoContent {
		t.Fatalf("the end: %d %q", w.Code, w.Body)
	}
	opensPlay(t, h, kid, "download", castFilm, deviceN(50))

	// One that nobody closed frees its place as it runs out, 6 hours on.
	tooManyDownloads(t, "a sixth again", opensOn(h, kid, "download", deviceN(51)))
	cw.exec(t, `UPDATE play_sessions SET expires_at = now() - interval '1 second' WHERE id = $1`, ids[4])
	opensPlay(t, h, kid, "download", castFilm, deviceN(51))
}

// openapi.yaml documents both refusals of a download's session, the one of
// another title on every play route it has.
func TestOpenAPIDocumentsADownloadsRefusals(t *testing.T) {
	doc := string(openapi)
	open := yamlBlock(yamlBlock(doc, "  /v1/play/sessions:"), "    post:")
	for _, want := range []string{"too_many_downloads", "download_other_title", "5 alive on other devices", "episode_covered", "PlayEpisodeCovered", "coveredBy", "/v1/events"} {
		if !strings.Contains(open, want) {
			t.Errorf("the opening in openapi.yaml lacks %s", want)
		}
	}
	routes := 0
	for line := range strings.Lines(doc) {
		path := strings.TrimSuffix(strings.TrimSpace(line), ":")
		if !strings.HasPrefix(line, "  /v1/play/subs/") && !strings.HasPrefix(line, "  /v1/play/fonts/") &&
			!(strings.HasPrefix(line, "  /v1/items/{id}/") && strings.Contains(path, "/play/")) {
			continue
		}
		routes++
		if !strings.Contains(yamlBlock(doc, "  "+path+":"), `"403": { $ref: "#/components/responses/DownloadOtherTitle" }`) {
			t.Errorf("%s in openapi.yaml lacks the refusal of another title", path)
		}
	}
	if routes < 18 {
		t.Errorf("%d routes of a title's in openapi.yaml, want 18 and more", routes)
	}
}

// Of openings at once on two servers no more than five are taken.
func TestDownloadsAtOnceStayWithinTheLimit(t *testing.T) {
	cw := newCastWorld(t)
	servers := []http.Handler{cw.router(t), cw.router(t)}
	kid := bearerWith(t, cw.is, "kid-1", nil)
	codes := make([]int, 12)
	var all sync.WaitGroup
	for n := range codes {
		all.Add(1)
		go func() {
			defer all.Done()
			codes[n] = opensOn(servers[n%2], kid, "download", deviceN(n)).Code
		}()
	}
	all.Wait()
	taken := 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			taken++
		case http.StatusConflict:
		default:
			t.Errorf("an opening: %d", code)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE ended_at IS NULL`); taken != store.MaxDownloadSessions || n != taken {
		t.Errorf("%d openings taken, %d alive, want %d", taken, n, store.MaxDownloadSessions)
	}
}
