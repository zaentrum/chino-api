package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// The streams playing now, and stopping one (P.C10), over the routes, against
// a real database.

const adminStreamsRoute = "/api/v1/admin/play/sessions"

// adminNamed is the header of an admin's bearer, named Alex.
func adminNamed(t *testing.T, is *issuer) http.Header {
	t.Helper()
	claims := realm("zaentrum-admin")
	claims["name"] = "Alex"
	return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", claims)}}
}

// playingNow is what w, the list's answer, holds.
func playingNow(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var body struct {
		Sessions []map[string]any `json:"sessions"`
		Required *bool            `json:"required"`
	}
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the list: %d %q %q", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Sessions == nil || body.Required == nil || *body.Required {
		t.Fatalf("the list: %q (%v), want sessions and required false", w.Body, err)
	}
	return body.Sessions
}

// An admin is shown every session that is alive, of every account, newest
// first, with its person, title, device, app, what its last beat said and the
// name of the quality; none that ended or ran out. A visit to zap names no
// title, and what no beat said yet is left out.
func TestPC10AnAdminSeesTheStreamsThatPlay(t *testing.T) {
	cw := newCastWorld(t)
	h, err := NewRouter(config.Config{OIDCIssuer: cw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: namedCatalog(t).URL, StreamBaseURL: cw.up.URL, ArtworkBaseURL: cw.up.URL,
		StreamSigningKey: signingKey}, cw.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	admin := adminNamed(t, cw.is)
	if got := playingNow(t, do(h, http.MethodGet, adminStreamsRoute, admin)); len(got) != 0 {
		t.Errorf("nobody is watching: %v", got)
	}
	mia := http.Header{"Authorization": {"Bearer " + cw.is.tokenWith(t, "kid-1", "chino", map[string]any{"name": "Mia"})}}
	parent := bearerWith(t, cw.is, "parent-1", nil)
	var ids []string
	open := func(header http.Header, kind, item, device string, over map[string]any) string {
		t.Helper()
		w := send(h, http.MethodPost, playSessionsRoute, header, playJSON(kind, item, device, over))
		if w.Code != http.StatusCreated {
			t.Fatalf("a %s session: %d %q", kind, w.Code, w.Body)
		}
		id, _ := answer(t, w)["id"].(string)
		ids = append(ids, id)
		cw.exec(t, `UPDATE play_sessions SET started_at = now() - (10 - $2::int) * interval '1 minute' WHERE id = $1`, id, len(ids))
		return id
	}
	episode := open(mia, "play", castOther, playPhone, nil)
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+episode+"/beat", mia, `{"state":"paused","positionSec":10,"height":1080}`); w.Code != http.StatusNoContent {
		t.Fatalf("the beat: %d %q", w.Code, w.Body)
	}
	zap := open(parent, "zap", castFilm, playTV, nil)
	extra := open(parent, "play", castFilm, deviceN(1), map[string]any{"extraId": castExtra})
	taken := open(mia, "download", castFilm, playPhone, nil)
	// Three that are not alive: ended, silent for 91 seconds, and over.
	ended := open(mia, "play", castFilm, deviceN(2), nil)
	silent := open(mia, "play", castFilm, deviceN(3), nil)
	over := open(mia, "download", castFilm, deviceN(4), nil)
	do(h, http.MethodDelete, playSessionsRoute+"/"+ended, mia)
	cw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, silent)
	cw.exec(t, `UPDATE play_sessions SET expires_at = now() - interval '1 second' WHERE id = $1`, over)

	got := playingNow(t, do(h, http.MethodGet, adminStreamsRoute, admin))
	if listed := idsOf(got); !slices.Equal(listed, []string{taken, extra, zap, episode}) {
		t.Fatalf("listed %v, want the download, the extra, zap and the episode", listed)
	}
	at, _ := got[3]["startedAt"].(string)
	delete(got[3], "startedAt")
	b, err := json.Marshal(got[3])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"client":"app 1.0","device":{"kind":"tv","name":"Living Room TV"},"height":1080,"id":"` + episode + `",` +
		`"kind":"play","name":"Mia","quality":"High (1080p)","state":"paused","sub":"kid-1",` +
		`"title":{"code":"S01E01","kind":"episode","name":"Earthfall","show":"Pioneer One"}}`
	if string(b) != want || !strings.HasSuffix(at, "Z") {
		t.Errorf("the episode, since %q:\n%s\nwant:\n%s", at, b, want)
	}
	for _, key := range []string{"title", "name", "state", "height", "quality"} {
		if v, said := got[2][key]; said {
			t.Errorf("zap, of a bearer without a name and before a beat: %s %v", key, v)
		}
	}
	if title, _ := got[1]["title"].(map[string]any); title["name"] != "Sintel" || title["year"] != 2010.0 || title["extra"] != "trailer" {
		t.Errorf("the extra's title: %v", got[1]["title"])
	}
	if got[0]["kind"] != "download" {
		t.Errorf("the download: %v", got[0])
	}
}

// A title the catalog does not give the admin is left out, and the stream is
// listed all the same.
func TestPC10AStreamIsListedWithoutItsTitle(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	id, _ := opensPlay(t, h, bearerWith(t, cw.is, "kid-1", nil), "play", castFilm, playPhone)
	cw.kat.rate(castFilm, 16)
	// An admin whose token carries a cap, as an outside provider may give one.
	capped := realm("zaentrum-admin")
	capped["max_rating"] = 12
	for what, c := range map[string]struct {
		header http.Header
		named  bool
	}{
		"an admin":         {adminNamed(t, cw.is), true},
		"an admin, capped": {http.Header{"Authorization": {"Bearer " + cw.is.tokenWith(t, "admin-2", "chino", capped)}}, false},
	} {
		got := playingNow(t, do(h, http.MethodGet, adminStreamsRoute, c.header))
		if _, named := got[0]["title"]; len(got) != 1 || got[0]["id"] != id || named != c.named {
			t.Errorf("%s: %v", what, got)
		}
	}
}

// Stopping is for an admin alone, with the bearer in its header: everyone else
// is refused, and the stream goes on.
func TestPC10OnlyAnAdminSeesOrStops(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := bearerWith(t, cw.is, "kid-1", nil)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	admin := strings.TrimPrefix(adminNamed(t, cw.is).Get("Authorization"), "Bearer ")
	for _, r := range [][2]string{{"GET", adminStreamsRoute}, {"DELETE", adminStreamsRoute + "/" + id}} {
		for what, c := range map[string]struct {
			query  string
			header http.Header
			code   int
		}{
			"no bearer":           {"", nil, http.StatusUnauthorized},
			"a session's pass":    {"?stream=" + pass, nil, http.StatusUnauthorized},
			"the bearer in URL":   {"?token=" + admin, nil, http.StatusUnauthorized},
			"the stream's person": {"", kid, http.StatusForbidden},
			"another user":        {"", bearerWith(t, cw.is, "parent-1", nil), http.StatusForbidden},
		} {
			if w := do(h, r[0], r[1]+c.query, c.header); w.Code != c.code || strings.Contains(w.Body.String(), id) {
				t.Errorf("%s %s with %s: %d %q, want %d", r[0], r[1], what, w.Code, w.Body, c.code)
			}
		}
	}
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{}`); w.Code != http.StatusNoContent {
		t.Errorf("the stream after the refusals: %d %q", w.Code, w.Body)
	}
}

// An admin ends a stream: its player is told, by admin with the admin's name,
// at its beat and on every play route, and the person may start again. One
// that had ended is answered by whom, which stays.
func TestPC10AnAdminStopsAStream(t *testing.T) {
	cw := newCastWorld(t)
	h, other := cw.router(t), cw.router(t)
	admin := adminNamed(t, cw.is)
	kid := limited(t, cw.is, "kid-1", 1, nil)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)
	route := adminStreamsRoute + "/" + id
	if w := do(other, http.MethodDelete, route, admin); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("stop: %d %q", w.Code, w.Body)
	}
	cw.up.take()
	for what, w := range map[string]*httptest.ResponseRecorder{
		"its segment": do(h, "GET", "/api/v1/items/"+castFilm+"/play/v0/seg-00001.m4s?stream="+pass, nil),
		"its beat":    send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{}`),
		"a second":    do(h, http.MethodDelete, route, admin),
	} {
		endedBy(t, what, w, "admin")
		if got := answer(t, w); got["name"] != "Alex" {
			t.Errorf("%s: %v, want the admin's name", what, got)
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("%d requests upstream", len(got))
	}
	if got := playingNow(t, do(h, http.MethodGet, adminStreamsRoute, admin)); len(got) != 0 {
		t.Errorf("a stopped stream is listed: %v", got)
	}

	// The person starts again, ends it, and the admin is too late: it stays
	// ended by themselves. So one that ran out stays ran out.
	own, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	do(h, http.MethodDelete, playSessionsRoute+"/"+own, kid)
	endedBy(t, "one the person ended", do(h, http.MethodDelete, adminStreamsRoute+"/"+own, admin), "self")
	endedBy(t, "its beat", send(h, http.MethodPost, playSessionsRoute+"/"+own+"/beat", kid, `{}`), "self")
	silent, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	cw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, silent)
	endedBy(t, "a silent one", do(h, http.MethodDelete, adminStreamsRoute+"/"+silent, admin), "timeout")
	endedBy(t, "its beat", send(h, http.MethodPost, playSessionsRoute+"/"+silent+"/beat", kid, `{}`), "timeout")
	for _, none := range []string{strings.Repeat("a", 32), "none", "%00"} {
		endedBy(t, "none, "+none, do(h, http.MethodDelete, adminStreamsRoute+"/"+none, admin), "timeout")
	}

	// An admin whose bearer gives no name ends it without one.
	last, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	unnamed := http.Header{"Authorization": {"Bearer " + cw.is.tokenWith(t, "admin-3", "chino", realm("zaentrum-admin"))}}
	if w := do(h, http.MethodDelete, adminStreamsRoute+"/"+last, unnamed); w.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %q", w.Code, w.Body)
	}
	w := send(h, http.MethodPost, playSessionsRoute+"/"+last+"/beat", kid, `{}`)
	endedBy(t, "its beat", w, "admin")
	if v, named := answer(t, w)["name"]; named {
		t.Errorf("a name of no name: %v", v)
	}
}

// Without a database there are no sessions to list or to end.
func TestPC10WithoutADatabaseTheAdminRoutesAnswer503(t *testing.T) {
	is := newIssuer(t)
	h, _, _, _ := ratedRouter(t, is)
	admin := adminNamed(t, is)
	for what, w := range map[string]*httptest.ResponseRecorder{
		"the list": do(h, http.MethodGet, adminStreamsRoute, admin),
		"a stop":   do(h, http.MethodDelete, adminStreamsRoute+"/"+strings.Repeat("a", 32), admin),
	} {
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != errNoPlayStores+"\n" {
			t.Errorf("%s: %d %q", what, w.Code, w.Body)
		}
	}
}

// The names of a beat's height are those of chapter 11, section 11.9.
func TestPC10TheQualityIsNamedByItsHeight(t *testing.T) {
	for height, want := range map[int]string{
		0: "", 240: "Lowest (240p)", 360: "Lowest (360p)", 465: "Lowest (465p)", 466: "Low (480p)", 480: "Low (480p)",
		576: "Low (576p)", 698: "Low (698p)", 699: "Medium (720p)", 720: "Medium (720p)", 937: "Medium (937p)",
		1047: "Medium (1047p)", 1048: "High (1080p)", 1080: "High (1080p)", 1152: "High (1152p)", 1440: "High (1440p)",
		2095: "High (2095p)", 2096: "Ultra (2160p)", 2160: "Ultra (2160p)", 4320: "Ultra (2160p)",
	} {
		if got := playQuality(height); got != want {
			t.Errorf("%d: %q, want %q", height, got, want)
		}
	}
}

// openapi.yaml documents the two routes.
func TestPC10OpenAPIDocumentsTheAdminRoutes(t *testing.T) {
	doc := string(openapi)
	list := yamlBlock(yamlBlock(doc, "  /v1/admin/play/sessions:"), "    get:")
	stop := yamlBlock(yamlBlock(doc, "  /v1/admin/play/sessions/{sessionId}:"), "    delete:")
	for what, c := range map[string]struct {
		op   string
		want []string
	}{
		"the list": {list, []string{`"200":`, `"401":`, `"403":`, `"503":`, "PlayingNow", "admin"}},
		"the stop": {stop, []string{`"204":`, `"401":`, `"403":`, `"410":`, `"503":`, "admin"}},
		"its body": {yamlBlock(doc, "    PlayingNow:"), []string{"sessions:", "required:", "sub:", "title:", "show:", "code:", "extra:", "device:", "quality:", "startedAt:"}},
	} {
		for _, want := range c.want {
			if !strings.Contains(c.op, want) {
				t.Errorf("%s in openapi.yaml lacks %s", what, want)
			}
		}
	}
}
