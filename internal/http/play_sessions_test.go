package http

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// The play sessions over their routes (P.C7), against a real database, a
// catalog that holds a person to their cap, and a chino-stream that checks a
// pass with a copy of chino-stream's own verifier (castWorld).

const (
	playSessionsRoute = "/api/v1/play/sessions"
	playPhone         = "0123456789abcdef0123456789abcdef"
	playTV            = "fedcba9876543210fedcba9876543210"
)

// playJSON is an opening's body of kind for the title item on device, with
// the fields of over in place of its own.
func playJSON(kind, item, device string, over map[string]any) string {
	fields := map[string]any{"kind": kind, "itemId": item, "extraId": nil,
		"device": map[string]any{"id": device, "name": "Living Room TV", "kind": "tv"}, "client": "app 1.0"}
	for k, v := range over {
		fields[k] = v
	}
	b, _ := json.Marshal(fields)
	return string(b)
}

// opensPlay is the id and the pass of a session the person of header opens.
func opensPlay(t *testing.T, h http.Handler, header http.Header, kind, item, device string) (id, pass string) {
	t.Helper()
	w := send(h, http.MethodPost, playSessionsRoute, header, playJSON(kind, item, device, nil))
	if w.Code != http.StatusCreated {
		t.Fatalf("a %s session of %s: %d %q", kind, item, w.Code, w.Body)
	}
	got := answer(t, w)
	id, _ = got["id"].(string)
	pass, _ = got["stream"].(string)
	return id, pass
}

// mediaRoutes are the routes that take a stream pass for a title, a picture
// or a subtitle: those a preflight is answered on (corsGroup), and the
// prewarm.
func mediaRoutes(t *testing.T, h http.Handler) (out [][2]string) {
	t.Helper()
	if err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodOptions {
			out = append(out, [2]string{http.MethodGet, route})
		} else if strings.HasSuffix(route, "/prewarm") && !strings.HasPrefix(route, "/api/v1/cast/") {
			out = append(out, [2]string{method, route})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(out) < 40 {
		t.Fatalf("%d media routes, want every one of them (40 and more)", len(out))
	}
	return out
}

// playedAnyway are the media routes a pass opens whether its session is
// alive or not: pictures, subtitles, fonts and the lists zap is dealt from.
var playedAnyway = []string{
	"/api/v1/items/{id}/backdrop",
	"/api/v1/items/{id}/play/subtitles/{streamIndex:[0-9]+}.vtt",
	"/api/v1/items/{id}/poster",
	"/api/v1/people/{id}/profile",
	"/api/v1/play/fonts/{id}.bin",
	"/api/v1/play/fonts/{id}.otf",
	"/api/v1/play/fonts/{id}.ttc",
	"/api/v1/play/fonts/{id}.ttf",
	"/api/v1/play/fonts/{id}.woff",
	"/api/v1/play/fonts/{id}.woff2",
	"/api/v1/play/packaged-ids",
	"/api/v1/play/subs/{id}.ass",
	"/api/v1/play/subs/{id}.vtt",
	"/api/v1/play/zap-feed",
}

// endedBy fails t unless w is 410 session_ended by by, kept by no cache.
func endedBy(t *testing.T, what string, w *httptest.ResponseRecorder, by string) {
	t.Helper()
	if w.Code != http.StatusGone {
		t.Errorf("%s: %d %q, want 410 by %s", what, w.Code, w.Body, by)
		return
	}
	got := answer(t, w)
	if got["error"] != "session_ended" || got["by"] != by || got["detail"] == "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: %q %q, want session_ended by %s", what, w.Header().Get("Cache-Control"), w.Body, by)
	}
}

// userPartOf is the user part of a pass: what its services read it by.
func userPartOf(t *testing.T, pass string) string {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(strings.Split(pass, ".")[0])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "|")[0]
}

// A person opens a session for a title and gets its pass: the account's id,
// ;sid= and the session's id, then the marks of their rights, the cap last;
// good for the session's 6 hours. The database keeps what it was opened
// with, with the name of the bearer, and no pass.
func TestPC7ASessionIsOpenedWithAPass(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := http.Header{"Authorization": {"Bearer " + cw.is.tokenWith(t, "kid-1", "chino",
		map[string]any{"name": "Mia\x00", "max_rating": 12, "max_height": 1080, "libraries": []string{"kids"}})}}
	w := send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", castFilm, strings.ToUpper(playPhone), map[string]any{
		"extraId": castExtra, "client": strings.Repeat("c", 500)}))
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the opening: %d %q %q", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	got := answer(t, w)
	id, _ := got["id"].(string)
	pass, _ := got["stream"].(string)
	exp, err := time.Parse(time.RFC3339, got["expiresAt"].(string))
	if !auth.PlaySessionID(id) || got["beatSeconds"] != 30.0 || got["maxHeight"] != 1080.0 || len(got) != 5 || err != nil ||
		exp.Before(time.Now().Add(6*time.Hour-time.Minute)) || exp.After(time.Now().Add(6*time.Hour+time.Minute)) {
		t.Errorf("the opening's answer: %v", got)
	}
	if u := userPartOf(t, pass); u != "kid-1;sid="+id+";libraries=kids;max_height=1080;max_rating=12" {
		t.Errorf("the pass is of %q", u)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND user_id = 'kid-1' AND user_name = 'Mia' AND kind = 'play'
		AND item_id = $2 AND extra_id = $3 AND device_id = $4 AND device_name = 'Living Room TV' AND device_kind = 'tv'
		AND client = repeat('c', 128) AND max_height = 1080 AND ended_at IS NULL`, id, castFilm, castExtra, playPhone); n != 1 {
		t.Error("the session does not keep what it was opened with")
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions s WHERE strpos(row_to_json(s)::text, $1) > 0`, strings.Split(pass, ".")[1]); n != 0 {
		t.Error("the database keeps the pass")
	}
	// Without rights: no marks, and maxHeight null.
	w = send(h, http.MethodPost, playSessionsRoute, bearerWith(t, cw.is, "parent-1", nil), playJSON("zap", castAdult, playTV+"/cast", nil))
	got = answer(t, w)
	if v, named := got["maxHeight"]; w.Code != http.StatusCreated || !named || v != nil ||
		userPartOf(t, got["stream"].(string)) != "parent-1;sid="+got["id"].(string) {
		t.Errorf("a person without rights: %d %v", w.Code, got)
	}
}

// Every play route is served for a session's pass while the session is
// alive, chino-stream taking the pass as it is; once it ended, on whichever
// replica, every one answers 410 by whom, and nothing is asked of the
// catalog or of chino-stream. Pictures, subtitles, fonts and zap's lists are
// served all the same. A route added to the group is a play route until it
// is said to be none.
func TestPC7ASessionsPassPlaysOnlyWhileTheSessionIsAlive(t *testing.T) {
	cw := newCastWorld(t)
	h, other := cw.router(t), cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", 12)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	routes := mediaRoutes(t, h)

	ask := func(on http.Handler, route [2]string) *httptest.ResponseRecorder {
		return do(on, route[0], pathOf(route[1], castFilm)+"?stream="+pass+"&caps=h264", nil)
	}
	for _, route := range routes {
		cw.up.take()
		w := ask(other, route)
		got := cw.up.take()
		if len(got) != 1 || w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusGone {
			t.Errorf("%s, the session alive: %d %q, %d requests upstream, want it served", route[1], w.Code, w.Body, len(got))
			continue
		}
		if got[0].stream != pass || got[0].authorization != "" {
			t.Errorf("%s: upstream got the pass %q and Authorization %q", route[1], got[0].stream, got[0].authorization)
		}
	}

	if w := do(h, http.MethodDelete, playSessionsRoute+"/"+id, kid); w.Code != http.StatusNoContent {
		t.Fatalf("the end: %d %q", w.Code, w.Body)
	}
	var served []string
	for _, route := range routes {
		cw.up.take()
		asked := cw.kat.questions()
		w := ask(other, route)
		if len(cw.up.take()) == 1 {
			served = append(served, route[1])
			continue
		}
		endedBy(t, route[1]+", the session ended on another replica", w, "self")
		if w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: a player of another origin can't read why", route[1])
		}
		if cw.kat.questions() != asked {
			t.Errorf("%s: the catalog was asked about a session that ended", route[1])
		}
	}
	slices.Sort(served)
	if !slices.Equal(served, playedAnyway) {
		t.Errorf("served after the session ended:\n%s\nwant:\n%s", strings.Join(served, "\n"), strings.Join(playedAnyway, "\n"))
	}
}

// A session's pass holds its person to their rights, as every pass does: a
// title above the cap is as one there is not, on any title's route; and it
// opens nothing a stream pass does not, a session's own routes among them.
func TestPC7ASessionsPassHoldsThePersonToTheirRights(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	id, pass := opensPlay(t, h, bearerWith(t, cw.is, "kid-1", 12), "play", castFilm, playPhone)
	cw.up.take()
	master := "/play/master.m3u8?stream=" + pass
	if w := do(h, "GET", "/api/v1/items/"+castOther+master, nil); w.Code != http.StatusOK {
		t.Errorf("the next title, before the beat that names it: %d", w.Code)
	}
	cw.up.take()
	if w := do(h, "GET", "/api/v1/items/"+castAdult+master, nil); w.Code != http.StatusNotFound || len(cw.up.take()) != 0 {
		t.Errorf("a title above the cap: %d", w.Code)
	}
	for _, r := range [][2]string{{"GET", "/api/v1/me"}, {"POST", "/api/v1/me/stream-token"}, {"GET", "/api/v1/items/" + castFilm},
		{"POST", playSessionsRoute}, {"POST", playSessionsRoute + "/" + id + "/beat"}, {"DELETE", playSessionsRoute + "/" + id}} {
		if w := send(h, r[0], r[1]+"?stream="+pass, nil, playJSON("play", castFilm, playPhone, nil)); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a session's pass alone: %d, want 401", r[0], r[1], w.Code)
		}
	}
	// A pass of a session the person has none of: signed, and of no session.
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	for what, p := range map[string][2]string{"no session's": {"kid-1", strings.Repeat("a", 32)}, "another person's": {"parent-1", id}} {
		tok, err := signer.MintSession(p[0], p[1], auth.Rights{}, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		endedBy(t, "a pass of "+what, do(h, "GET", "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+tok, nil), "timeout")
	}
}

// A beat keeps the session alive and says what it plays; 90 seconds without
// one, the pass plays nothing and the beat is told why, both by timeout; and
// a session an admin ended says so, with the admin's name.
func TestPC7ABeatKeepsTheSessionAlive(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	id, pass := opensPlay(t, h, kid, "zap", castFilm, playPhone)
	beat := func(body string) *httptest.ResponseRecorder {
		return send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, body)
	}
	segment := func() *httptest.ResponseRecorder {
		return do(h, "GET", "/api/v1/items/"+castFilm+"/play/v0/seg-00001.m4s?stream="+pass, nil)
	}
	back := func(d string) {
		cw.exec(t, `UPDATE play_sessions SET last_beat_at = last_beat_at - $1::interval`, d)
	}
	for range 3 {
		back("80 seconds")
		if w := beat(`{"state":"playing","itemId":"` + castOther + `","extraId":null,"positionSec":1312,"height":1080}`); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Fatalf("a beat after 80 s: %d %q", w.Code, w.Body)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE item_id = $1 AND state = 'playing' AND position_sec = 1312 AND height = 1080`, castOther); n != 1 {
		t.Error("the session does not keep what the beat said")
	}
	if w := segment(); w.Code != http.StatusOK {
		t.Errorf("a segment 4 minutes on: %d %q", w.Code, w.Body)
	}
	for _, body := range []string{``, `[]`, `{} {}`, `{"state":"stopped"}`, `{"positionSec":-1}`, `{"positionSec":1.5}`, `{"height":"1080"}`,
		`{"height":99999999999}`, `{"itemId":"film"}`, `{"extraId":"` + castExtra + `"}`, `{"itemId":"` + castFilm + `","extraId":"trailer"}`,
		`{"state":"` + strings.Repeat("x", maxPlayBody) + `"}`} {
		if w := beat(body); w.Code != http.StatusBadRequest {
			t.Errorf("the beat %.60q: %d %q, want 400", body, w.Code, w.Body)
		}
	}

	back("91 seconds")
	endedBy(t, "a segment without a beat for 91 s", segment(), "timeout")
	endedBy(t, "a beat after that", beat(`{"state":"playing"}`), "timeout")
	endedBy(t, "a segment after that beat", segment(), "timeout")

	id, pass = opensPlay(t, h, kid, "play", castFilm, playPhone)
	cw.exec(t, `UPDATE play_sessions SET ended_at = now(), ended_by = 'admin', ended_by_name = 'Alex' WHERE id = $1`, id)
	for what, w := range map[string]*httptest.ResponseRecorder{"a segment": segment(), "a beat": beat(`{}`)} {
		endedBy(t, what+" of a session an admin ended", w, "admin")
		if got := answer(t, w); got["name"] != "Alex" {
			t.Errorf("%s: %v, want the admin's name", what, got)
		}
	}
}

// A session's pass that ran out is of a session that ran out: 410, not the
// 401 of a stream pass, which an app answers with a new stream pass. A
// stream pass that ran out is 401 as before, and so is one whose signature
// is not chino-api's, whatever it says it is of.
func TestPC7ASessionsPassThatRanOutIs410(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	late, err := signer.MintSession("kid-1", id, auth.Rights{}, time.Now().Add(-5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := signer.Mint("kid-1", -5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	master := "/api/v1/items/" + castFilm + "/play/master.m3u8?stream="
	cw.up.take()
	endedBy(t, "a session's pass that ran out", do(h, "GET", master+late, nil), "timeout")
	for what, p := range map[string]string{"a stream pass that ran out": old, "a forged session's pass": strings.Split(late, ".")[0] + "." + strings.Split(pass, ".")[1]} {
		if w := do(h, "GET", master+p, nil); w.Code != http.StatusUnauthorized || w.Body.String() != "missing bearer token\n" {
			t.Errorf("%s: %d %q, want 401", what, w.Code, w.Body)
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("%d requests upstream", len(got))
	}
	// Beside a bearer the request is the bearer's, as with a stream pass that
	// ran out: it goes upstream with it.
	for what, p := range map[string]string{"a session's": late, "a stream": old} {
		do(h, "GET", master+p, kid)
		if got := cw.up.take(); len(got) != 1 || got[0].authorization != kid.Get("Authorization") {
			t.Errorf("%s pass that ran out beside a bearer: upstream got %+v, want the bearer's request", what, got)
		}
	}
}

// The checks at the opening, in their order: a body that is none, 400; a
// title there is not or the person may not see, 404 with a code (a server
// from before the sessions answers a 404 without one); a download of a
// person whose downloads are switched off, 403, after the title; and what a
// refusal leaves: no session, and the one on the device as it was.
func TestPC7WhatAnOpeningIsRefusedFor(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := http.Header{"Authorization": {"Bearer " + cw.is.tokenWith(t, "kid-1", "chino", map[string]any{"max_rating": 12, "downloads": false})}}
	playing, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	open := func(header http.Header, body string) *httptest.ResponseRecorder {
		return send(h, http.MethodPost, playSessionsRoute, header, body)
	}
	device := func(id, kind string) map[string]any {
		return map[string]any{"device": map[string]any{"id": id, "name": "x", "kind": kind}}
	}
	for _, body := range []string{``, `null`, `{}`, `[]`, playJSON("watch", castFilm, playPhone, nil), playJSON("", castFilm, playPhone, nil),
		playJSON("play", "", playPhone, nil), playJSON("play", "film", playPhone, nil), playJSON("play", castFilm, playPhone, map[string]any{"extraId": "x"}),
		playJSON("play", castFilm, "phone", nil), playJSON("play", castFilm, playPhone+"/tv", nil), playJSON("play", castFilm, "", device(playPhone, "watch")),
		playJSON("play", castFilm, playPhone, nil) + "{}", playJSON("play", castFilm, playPhone, map[string]any{"client": strings.Repeat("x", maxPlayBody)})} {
		if w := open(kid, body); w.Code != http.StatusBadRequest {
			t.Errorf("the opening %.80q: %d %q, want 400", body, w.Code, w.Body)
		}
	}
	for what, c := range map[string]struct {
		kind, item string
		code       int
		errCode    string
	}{
		"a title there is not":       {"play", castNone, http.StatusNotFound, "title_not_found"},
		"a title above the cap":      {"zap", castAdult, http.StatusNotFound, "title_not_found"},
		"a download of one above it": {"download", castAdult, http.StatusNotFound, "title_not_found"},
		"a download, switched off":   {"download", castFilm, http.StatusForbidden, "downloads_off"},
	} {
		refusedWith(t, what, open(kid, playJSON(c.kind, c.item, playPhone, nil)), c.code, c.errCode)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 1 {
		t.Errorf("%d sessions, want the first alone", n)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND ended_at IS NULL`, playing); n != 1 {
		t.Error("a refused opening ended the session on the device")
	}
	if w := open(bearerWith(t, cw.is, "parent-1", nil), playJSON("download", castAdult, playPhone, nil)); w.Code != http.StatusCreated {
		t.Errorf("a download of a person with downloads: %d %q", w.Code, w.Body)
	}

	// The bearer in its header, and no other credential.
	bearer := strings.TrimPrefix(kid.Get("Authorization"), "Bearer ")
	for _, r := range [][2]string{{"POST", playSessionsRoute}, {"POST", playSessionsRoute + "/" + playing + "/beat"}, {"DELETE", playSessionsRoute + "/" + playing}} {
		body := playJSON("play", castFilm, playPhone, nil)
		if w := send(h, r[0], r[1], nil, body); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a bearer: %d", r[0], r[1], w.Code)
		}
		if w := send(h, r[0], r[1]+"?token="+bearer, nil, body); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with the bearer in the URL: %d", r[0], r[1], w.Code)
		}
	}
	// A subject no pass can name gets no session.
	if w := open(bearerWith(t, cw.is, "x;sid=1", nil), playJSON("play", castFilm, playTV, nil)); w.Code != http.StatusForbidden {
		t.Errorf("a subject that looks like a mark: %d %q", w.Code, w.Body)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 2 {
		t.Errorf("%d sessions, want 2", n)
	}

	// The catalog does not answer: no session is opened on its silence.
	cw.kat.Close()
	if w := open(kid, playJSON("play", castFilm, playTV, nil)); w.Code != http.StatusBadGateway {
		t.Errorf("without the catalog: %d %q", w.Code, w.Body)
	}
}

// Another person's session is as one there is not, on its beat and its end;
// an end is 204 however often it is sent; the person ends their own from
// another device's sign-in, and the player's beat says so.
func TestPC7ASessionIsItsPersonsAlone(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid, parent := bearerWith(t, cw.is, "kid-1", nil), bearerWith(t, cw.is, "parent-1", nil)
	id, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	route := playSessionsRoute + "/" + id
	endedBy(t, "another person's beat", send(h, http.MethodPost, route+"/beat", parent, `{}`), "timeout")
	if w := do(h, http.MethodDelete, route, parent); w.Code != http.StatusNoContent {
		t.Errorf("another person's end: %d", w.Code)
	}
	if w := send(h, http.MethodPost, route+"/beat", kid, `{}`); w.Code != http.StatusNoContent {
		t.Errorf("the person's beat after it: %d %q", w.Code, w.Body)
	}
	for range 2 {
		if w := do(h, http.MethodDelete, route, kid); w.Code != http.StatusNoContent {
			t.Errorf("the person's end: %d", w.Code)
		}
	}
	endedBy(t, "the beat after it", send(h, http.MethodPost, route+"/beat", kid, `{}`), "self")
	if w := do(h, http.MethodDelete, playSessionsRoute+"/none", kid); w.Code != http.StatusNoContent {
		t.Errorf("the end of none: %d", w.Code)
	}
}

// With the account's deletion its sessions end: the pass plays nothing more,
// and nothing is opened, said or ended for the account after it.
func TestPC7TheSessionsGoWithTheAccount(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	d, err := cw.st.DeleteUserData(t.Context(), "kid-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	endedBy(t, "a play request", do(h, "GET", "/api/v1/items/"+castFilm+"/play/info?stream="+pass, nil), "timeout")
	for what, w := range map[string]*httptest.ResponseRecorder{
		"an opening": send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", castFilm, playPhone, nil)),
		"a beat":     send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{}`),
		"an end":     do(h, http.MethodDelete, playSessionsRoute+"/"+id, kid),
	} {
		refusedWith(t, what, w, http.StatusUnauthorized, "account_deleted")
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 0 {
		t.Errorf("%d sessions kept of the deleted account", n)
	}
}

// A person whose downloads are switched off is served the play routes with a
// session's pass alone: with their stream pass, their bearer or the bearer in
// the URL each answers 403 session_needed, readable to a player of another
// origin, with nothing asked upstream; pictures, subtitles, fonts and zap's
// lists are served as before, and the events are taken. A person with limited
// streams is served as before (P.C8 holds them).
func TestPC7DownloadsSwitchedOffPlaysWithASessionAlone(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	person := func(sub string, claims map[string]any) (http.Header, [3]string) {
		bearer := cw.is.tokenWith(t, sub, "chino", claims)
		header := http.Header{"Authorization": {"Bearer " + bearer}}
		pass, _ := answer(t, do(h, http.MethodPost, "/api/v1/me/stream-token", header))["stream_token"].(string)
		return header, [3]string{"?stream=" + pass, "", "?token=" + bearer}
	}
	off, offBy := person("kid-1", map[string]any{"downloads": false})
	few, fewBy := person("kid-2", map[string]any{"max_streams": 1})
	_, session := opensPlay(t, h, off, "play", castFilm, playPhone)
	routes := mediaRoutes(t, h)
	for i, how := range []string{"a stream pass", "a bearer", "a bearer in the URL"} {
		header := func(of http.Header) http.Header {
			if i == 1 {
				return of.Clone()
			}
			return nil
		}
		var served []string
		for _, route := range routes {
			cw.up.take()
			path := pathOf(route[1], castFilm)
			w := do(h, route[0], path+offBy[i], header(off))
			if len(cw.up.take()) == 1 {
				served = append(served, route[1])
			} else {
				refusedWith(t, route[1]+" with "+how, w, http.StatusForbidden, "session_needed")
				if w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("%s: the refusal's headers %v", route[1], w.Header())
				}
			}
			if do(h, route[0], path+fewBy[i], header(few)); len(cw.up.take()) != 1 {
				t.Errorf("%s with %s of a person with limited streams is not served", route[1], how)
			}
		}
		slices.Sort(served)
		if !slices.Equal(served, playedAnyway) {
			t.Errorf("served with %s, downloads off:\n%s\nwant:\n%s", how, strings.Join(served, "\n"), strings.Join(playedAnyway, "\n"))
		}
		if w := send(h, http.MethodPost, "/api/v1/play/events"+offBy[i], header(off), `{"events":[]}`); w.Code >= 300 {
			t.Errorf("the events with %s: %d %q", how, w.Code, w.Body)
		}
	}
	for _, route := range routes {
		cw.up.take()
		if w := do(h, route[0], pathOf(route[1], castFilm)+"?stream="+session, nil); len(cw.up.take()) != 1 {
			t.Errorf("%s with a session's pass: %d %q", route[1], w.Code, w.Body)
		}
	}
}

// Where the database does not say whether a session is alive, its pass plays
// nothing (500, and nothing upstream), and no session is opened. A request
// without a session's pass asks the database nothing: a stream pass, a
// bearer in the header and one in the URL are served on every media route as
// they are with a database, and upstream gets their query as it came.
func TestPC7WithoutASessionNothingIsAskedOfTheDatabase(t *testing.T) {
	cw := newCastWorld(t)
	whole := cw.router(t)
	st, _ := testStoreAt(t)
	broken := cw.routerOn(t, st, cw.up.URL, cw.up.URL)
	kid := bearerWith(t, cw.is, "kid-1", 12)
	_, sessions := opensPlay(t, whole, kid, "play", castFilm, playPhone)
	pass, _ := answer(t, do(whole, http.MethodPost, "/api/v1/me/stream-token", kid))["stream_token"].(string)
	if u := userPartOf(t, pass); u != "kid-1;max_rating=12" {
		t.Errorf("the stream pass is of %q", u)
	}
	st.Close()
	logged := levelled(t)

	bearer := strings.TrimPrefix(kid.Get("Authorization"), "Bearer ")
	for _, route := range mediaRoutes(t, whole) {
		for what, c := range map[string]struct {
			query  string
			header http.Header
		}{
			"a stream pass":       {"?t=90&stream=" + pass + "&caps=h264%2Caac", nil},
			"a bearer":            {"?caps=h264", kid},
			"a bearer in the URL": {"?caps=h264&token=" + bearer, nil},
		} {
			var answers, asked []string
			for _, h := range []http.Handler{whole, broken} {
				cw.up.take()
				header := c.header.Clone()
				w := do(h, route[0], pathOf(route[1], castFilm)+c.query, header)
				got := cw.up.take()
				if len(got) != 1 || "?"+got[0].query != c.query {
					t.Fatalf("%s with %s: %d %q, upstream got %+v", route[1], what, w.Code, w.Body, got)
				}
				answers = append(answers, w.Result().Status+" "+w.Body.String())
				asked = append(asked, got[0].path+" "+got[0].authorization)
			}
			if answers[0] != answers[1] || asked[0] != asked[1] {
				t.Errorf("%s with %s, the database down: %q, want %q", route[1], what, answers[1], answers[0])
			}
		}
	}
	if s := logged.String(); strings.Contains(s, "the database failed") {
		t.Errorf("the database was asked: %s", s)
	}

	cw.up.take()
	w := do(broken, "GET", "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+sessions, nil)
	if w.Code != http.StatusInternalServerError || w.Body.String() != errDatabase+"\n" || len(cw.up.take()) != 0 {
		t.Errorf("a session's pass, the database down: %d %q", w.Code, w.Body)
	}
	if w := send(broken, http.MethodPost, playSessionsRoute, kid, playJSON("play", castFilm, playPhone, nil)); w.Code != http.StatusInternalServerError {
		t.Errorf("an opening, the database down: %d %q", w.Code, w.Body)
	}
}

// Without a database the server keeps no sessions and says so; a session's
// pass of another server's plays nothing there.
func TestPC7WithoutADatabaseTheSessionsRoutesAnswer503(t *testing.T) {
	is := newIssuer(t)
	h, _, stream, _ := ratedRouter(t, is)
	kid := bearerWith(t, is, "kid-1", nil)
	for what, w := range map[string]*httptest.ResponseRecorder{
		"an opening": send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", castFilm, playPhone, nil)),
		"a beat":     send(h, http.MethodPost, playSessionsRoute+"/x/beat", kid, `{}`),
		"an end":     do(h, http.MethodDelete, playSessionsRoute+"/x", kid),
	} {
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != errNoPlayStores+"\n" {
			t.Errorf("%s: %d %q", what, w.Code, w.Body)
		}
	}
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	pass, err := signer.MintSession("kid-1", strings.Repeat("a", 32), auth.Rights{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	endedBy(t, "a play request", do(h, "GET", "/api/v1/items/kid/play/info?stream="+pass, nil), "timeout")
	if got := stream.take(); len(got) != 0 {
		t.Errorf("chino-stream got %v", got)
	}
}

// openapi.yaml documents the three routes, their codes and the numbers the
// store holds a session to.
func TestPC7OpenAPIDocumentsTheSessions(t *testing.T) {
	doc := string(openapi)
	if store.PlayAlive != 90*time.Second || store.PlayBeatEvery != 30*time.Second || store.PlaySessionTTL != 6*time.Hour || store.PlayKept != 24*time.Hour {
		t.Error("the sessions' times are not the ones documented")
	}
	open := yamlBlock(yamlBlock(doc, "  /v1/play/sessions:"), "    post:")
	beat := yamlBlock(yamlBlock(doc, "  /v1/play/sessions/{sessionId}/beat:"), "    post:")
	end := yamlBlock(yamlBlock(doc, "  /v1/play/sessions/{sessionId}:"), "    delete:")
	for what, c := range map[string]struct {
		op   string
		want []string
	}{
		"the opening":    {open, []string{`"201":`, `"400":`, `"401":`, `"403":`, `"404":`, `"502":`, `"503":`, "title_not_found", "downloads_off", "PlaySession", "6 hours"}},
		"the beat":       {beat, []string{`"204":`, `"400":`, `"401":`, `"410":`, `"503":`, "SessionEnded", "90 seconds"}},
		"the end":        {end, []string{`"204":`, `"401":`, `"503":`}},
		"the 410":        {yamlBlock(doc, "    PlaySessionEnded:"), []string{"session_ended", "enum: [admin, self, timeout]", "name:"}},
		"the 410 answer": {yamlBlock(yamlBlock(doc, "  responses:"), "    SessionEnded:"), []string{"PlaySessionEnded"}},
	} {
		for _, want := range c.want {
			if !strings.Contains(c.op, want) {
				t.Errorf("%s in openapi.yaml lacks %s", what, want)
			}
		}
	}
	for _, path := range []string{"/v1/items/{id}/play/master.m3u8:", "/v1/items/{id}/play/{rendition}/seg-{n}.m4s:", "/v1/items/{id}/extras/{extraId}/play/master.m3u8:", "/v1/items/{id}/play/prewarm:"} {
		if op := yamlBlock(doc, "  "+path); !strings.Contains(op, `"410": { $ref: "#/components/responses/SessionEnded" }`) {
			t.Errorf("%s lacks the 410 of a session that ended", path)
		} else if !strings.Contains(op, `"403": { $ref: "#/components/responses/SessionNeeded" }`) {
			t.Errorf("%s lacks the 403 of a person who needs a session", path)
		}
	}
}
