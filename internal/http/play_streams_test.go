package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// Streams at once (P.C8) over the routes, against a real database: who is
// refused, with what, what counts, and what frees its place.

// limited is the header of a bearer of sub's with the claim max_streams, and
// the claims of extra beside it.
func limited(t *testing.T, is *issuer, sub string, limit any, extra map[string]any) http.Header {
	t.Helper()
	claims := map[string]any{"max_streams": limit}
	for k, v := range extra {
		claims[k] = v
	}
	return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, sub, "chino", claims)}}
}

// deviceN is the n-th installation id.
func deviceN(n int) string {
	const hex = "0123456789abcdef"
	return strings.Repeat("a", 30) + string(hex[n/16%16]) + string(hex[n%16])
}

// opensOn is what an opening of kind for castFilm on device is answered.
func opensOn(h http.Handler, header http.Header, kind, device string) *httptest.ResponseRecorder {
	return send(h, http.MethodPost, playSessionsRoute, header, playJSON(kind, castFilm, device, nil))
}

// tooMany fails t unless w is 409 too_many_streams with limit, and answers its
// streams.
func tooMany(t *testing.T, what string, w *httptest.ResponseRecorder, limit int) []map[string]any {
	t.Helper()
	var body struct {
		Error      string           `json:"error"`
		MaxStreams int              `json:"maxStreams"`
		Sessions   []map[string]any `json:"sessions"`
		Detail     string           `json:"detail"`
	}
	if w.Code != http.StatusConflict {
		t.Fatalf("%s: %d %q, want 409", what, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error != "too_many_streams" || body.MaxStreams != limit ||
		body.Detail == "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: %q %q (%v), want too_many_streams of %d", what, w.Header().Get("Cache-Control"), w.Body, err, limit)
	}
	return body.Sessions
}

// idsOf are the ids of streams, in their order.
func idsOf(streams []map[string]any) []string {
	out := make([]string, 0, len(streams))
	for _, s := range streams {
		id, _ := s["id"].(string)
		out = append(out, id)
	}
	return out
}

// A person at their limit opens nothing more on another device: 409 with the
// limit and the streams that count, newest first, each by its device, title,
// state and start, without the app's installation id. Nothing is opened or
// ended by it. The same device opens again, and a download is neither counted
// nor held to the limit.
func TestPC8AnOpeningAtTheLimitIsRefusedWithTheStreams(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := limited(t, cw.is, "kid-1", 2, nil)
	phone, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	cw.exec(t, `UPDATE play_sessions SET started_at = started_at - interval '1 minute' WHERE id = $1`, phone)
	tv, _ := opensPlay(t, h, kid, "zap", castOther, playTV)
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+tv+"/beat", kid, `{"state":"paused"}`); w.Code != http.StatusNoContent {
		t.Fatalf("the beat: %d %q", w.Code, w.Body)
	}
	// A download beside them, which counts for nothing.
	opensPlay(t, h, kid, "download", castFilm, deviceN(1))

	for _, kind := range []string{"play", "zap"} {
		streams := tooMany(t, "a third "+kind, opensOn(h, kid, kind, deviceN(2)), 2)
		if got := idsOf(streams); !slices.Equal(got, []string{tv, phone}) {
			t.Fatalf("the streams %v, want the TV's and then the phone's", got)
		}
		tvs, phones := streams[0], streams[1]
		device, _ := tvs["device"].(map[string]any)
		if len(device) != 2 || device["name"] != "Living Room TV" || device["kind"] != "tv" {
			t.Errorf("the device: %v", tvs["device"])
		}
		if tvs["title"] != "zap" || tvs["state"] != "paused" || len(tvs) != 5 {
			t.Errorf("the zap stream: %v", tvs)
		}
		if _, said := phones["state"]; said || phones["title"] != "Title "+castFilm || len(phones) != 4 {
			t.Errorf("the play stream, before its first beat: %v", phones)
		}
		at, _ := phones["startedAt"].(string)
		if began, err := time.Parse(time.RFC3339, at); err != nil || !strings.HasSuffix(at, "Z") || time.Since(began) > 2*time.Minute || time.Since(began) < 30*time.Second {
			t.Errorf("startedAt %q", at)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions`); n != 3 {
		t.Errorf("%d sessions kept, want the 3 opened", n)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE ended_at IS NULL`); n != 3 {
		t.Errorf("%d sessions not ended, want 3: a refused opening ends nothing", n)
	}
	if w := opensOn(h, kid, "play", playTV); w.Code != http.StatusCreated {
		t.Errorf("the TV opens again: %d %q", w.Code, w.Body)
	}
	if w := opensOn(h, kid, "download", deviceN(2)); w.Code != http.StatusCreated {
		t.Errorf("a download at the limit: %d %q", w.Code, w.Body)
	}
}

// What an opening is refused for comes in its order: the title, a download's
// right, and then the limit.
func TestPC8TheTitleIsAskedBeforeTheLimit(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := limited(t, cw.is, "kid-1", 1, map[string]any{"max_rating": 12})
	opensPlay(t, h, kid, "play", castFilm, playPhone)
	refusedWith(t, "a title above the cap, at the limit",
		send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", castAdult, playTV, nil)), http.StatusNotFound, "title_not_found")
}

// A stream frees its place when the person ends it, from any of their devices,
// whose player is then told it was ended by themselves; 90 seconds after its
// last beat; and when its 6 hours are over. A paused one counts.
func TestPC8AStreamFreesItsPlace(t *testing.T) {
	cw := newCastWorld(t)
	h, other := cw.router(t), cw.router(t)
	kid := limited(t, cw.is, "kid-1", 1, nil)
	id, pass := opensPlay(t, h, kid, "play", castFilm, playPhone)

	listed := idsOf(tooMany(t, "a second device", opensOn(h, kid, "play", playTV), 1))
	if !slices.Equal(listed, []string{id}) {
		t.Fatalf("listed %v, want the phone's", listed)
	}
	// The second device's person stops the first and opens again.
	if w := do(other, http.MethodDelete, playSessionsRoute+"/"+listed[0], limited(t, cw.is, "kid-1", 1, nil)); w.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %q", w.Code, w.Body)
	}
	second, _ := opensPlay(t, h, kid, "play", castFilm, playTV)
	endedBy(t, "the stopped player's segment", do(h, "GET", "/api/v1/items/"+castFilm+"/play/v0/seg-00001.m4s?stream="+pass, nil), "self")
	endedBy(t, "the stopped player's beat", send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{}`), "self")

	// Paused, and 80 seconds after its beat: it counts.
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+second+"/beat", kid, `{"state":"paused"}`); w.Code != http.StatusNoContent {
		t.Fatalf("the beat: %d %q", w.Code, w.Body)
	}
	cw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '80 seconds' WHERE id = $1`, second)
	tooMany(t, "80 seconds after its beat", opensOn(h, kid, "play", playPhone), 1)
	// Silent for 91 seconds: it does not.
	cw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, second)
	third, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	endedBy(t, "the silent player's beat", send(h, http.MethodPost, playSessionsRoute+"/"+second+"/beat", kid, `{}`), "timeout")

	// Its 6 hours over, with a beat just now.
	cw.exec(t, `UPDATE play_sessions SET expires_at = now() - interval '1 second' WHERE id = $1`, third)
	if w := opensOn(h, kid, "play", playTV); w.Code != http.StatusCreated {
		t.Errorf("after the 6 hours of the other: %d %q", w.Code, w.Body)
	}
}

// The limit is the account's own: another's streams neither count nor are
// listed. An account without the right opens on as many devices as it likes,
// and a claim that is no number of streams counts as one.
func TestPC8TheLimitIsOfTheAccountAndItsClaim(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	parent := bearerWith(t, cw.is, "parent-1", nil)
	for n := range 6 {
		opensPlay(t, h, parent, "play", castFilm, deviceN(n))
	}
	kid := limited(t, cw.is, "kid-1", 1, nil)
	mine, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	if got := idsOf(tooMany(t, "the kid's second", opensOn(h, kid, "play", playTV), 1)); !slices.Equal(got, []string{mine}) {
		t.Errorf("listed %v, want the kid's own alone", got)
	}
	if w := opensOn(h, parent, "play", deviceN(6)); w.Code != http.StatusCreated {
		t.Errorf("an account without a limit: %d %q", w.Code, w.Body)
	}
	for _, claim := range []any{"3", 0, 1.5} {
		tooMany(t, "a claim gone wrong", opensOn(h, limited(t, cw.is, "kid-1", claim, nil), "play", playTV), 1)
	}
}

// No app opens a session yet (P.C9): a limited person's stream token is as
// before, without a mark, and it and their bearer play at the limit.
func TestPC8APlayerWithoutASessionPlaysAsBefore(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := limited(t, cw.is, "kid-1", 1, nil)
	opensPlay(t, h, kid, "play", castFilm, playPhone)
	pass, _ := answer(t, do(h, http.MethodPost, "/api/v1/me/stream-token", kid))["stream_token"].(string)
	if u := userPartOf(t, pass); u != "kid-1" {
		t.Errorf("the stream token is of %q", u)
	}
	master := "/api/v1/items/" + castOther + "/play/master.m3u8"
	for what, w := range map[string]*httptest.ResponseRecorder{
		"a stream token": do(h, "GET", master+"?stream="+pass, nil),
		"a bearer":       do(h, "GET", master, kid),
	} {
		if w.Code != http.StatusOK {
			t.Errorf("%s at the limit: %d %q", what, w.Code, w.Body)
		}
	}
}

// Openings at the same moment, on two replicas, do not slip under the limit:
// as many open as the limit says, and the others are refused.
func TestPC8OpeningsAtOnceStayUnderTheLimit(t *testing.T) {
	cw := newCastWorld(t)
	replicas := []http.Handler{cw.router(t), cw.router(t)}
	kid := limited(t, cw.is, "kid-1", 2, nil)
	for round := range 5 {
		const openings = 12
		codes := make([]int, openings)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for n := range openings {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[n] = opensOn(replicas[n%2], kid, "play", deviceN(n)).Code
			}()
		}
		close(start)
		wg.Wait()
		slices.Sort(codes)
		want := []int{201, 201, 409, 409, 409, 409, 409, 409, 409, 409, 409, 409}
		if !slices.Equal(codes, want) {
			t.Fatalf("round %d: %v, want 2 opened and 10 refused", round, codes)
		}
		if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE ended_at IS NULL`); n != 2 {
			t.Fatalf("round %d: %d sessions alive", round, n)
		}
		cw.exec(t, `DELETE FROM play_sessions`)
	}
}

// A beat that is being written as an opening counts is counted: the opening
// waits for it. A session silent for 91 seconds, its player's beat under way,
// is alive after that beat, and the limit holds. An account without a limit
// waits for nothing.
func TestPC8ABeatUnderWayIsCounted(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for who, header := range map[string]http.Header{"kid-1": limited(t, cw.is, "kid-1", 1, nil), "parent-1": bearerWith(t, cw.is, "parent-1", nil)} {
		id, _ := opensPlay(t, h, header, "play", castFilm, playPhone)
		cw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, id)
		tx, err := c.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Deferred, so that a test that fails lets the opening go.
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE play_sessions SET last_beat_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- opensOn(h, header, "play", playTV) }()
		var w *httptest.ResponseRecorder
		select {
		case w = <-answered:
		case <-time.After(time.Second):
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if who == "parent-1" {
			if w == nil || w.Code != http.StatusCreated {
				t.Errorf("an account without a limit waited for another device's beat: %v", w)
				<-answered
			}
			continue
		}
		if w != nil {
			t.Fatalf("the opening did not wait for the beat under way: %d %q", w.Code, w.Body)
		}
		tooMany(t, "after the beat", <-answered, 1)
	}
}

// namedCatalog is a katalog-api that gives titles what a list names them by:
// a movie with its year and a trailer, an episode of a series, and a title it
// cannot read.
func namedCatalog(t *testing.T) *httptest.Server {
	t.Helper()
	items := map[string]map[string]any{
		castFilm:  {"type": "movie", "title": "Sintel", "year": 2010},
		castOther: {"type": "episode", "title": "Earthfall", "season_number": 1, "episode_number": 1, "parent_id": castAdult},
		castAdult: {"type": "series", "title": "Pioneer One"},
		castE1:    {"type": "movie", "title": "Untitled"},
		castE2:    {"type": "movie", "title": "gone"},
	}
	var mu sync.Mutex
	asked := map[string]int{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/items/")
		item, ok := items[id]
		mu.Lock()
		asked[id]++
		failing := id == castE2 && asked[id] > 1
		mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
			return
		case failing:
			// There as the session opens, unreadable as it is listed.
			http.Error(w, "the database is away", http.StatusInternalServerError)
			return
		}
		out := map[string]any{"id": id}
		for k, v := range item {
			out[k] = v
		}
		if strings.Contains(r.URL.Query().Get("include"), "extras") {
			out["extras"] = []any{map[string]any{"id": castExtra, "kind": "trailer", "title": "trailer"}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(s.Close)
	return s
}

// The refusal names each stream's title as the page watching now writes it,
// and leaves out what the catalog does not give.
func TestPC8TheRefusalNamesWhatIsPlaying(t *testing.T) {
	cw := newCastWorld(t)
	h, err := NewRouter(config.Config{OIDCIssuer: cw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: namedCatalog(t).URL, StreamBaseURL: cw.up.URL, ArtworkBaseURL: cw.up.URL,
		StreamSigningKey: signingKey}, cw.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	kid := limited(t, cw.is, "kid-1", 5, nil)
	open := func(n int, item string, over map[string]any) {
		t.Helper()
		if w := send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", item, deviceN(n), over)); w.Code != http.StatusCreated {
			t.Fatalf("opening %d: %d %q", n, w.Code, w.Body)
		}
		cw.exec(t, `UPDATE play_sessions SET started_at = now() - (10 - $2::int) * interval '1 minute' WHERE device_id = $1`, deviceN(n), n)
	}
	open(0, castFilm, nil)
	open(1, castOther, nil)
	open(2, castFilm, map[string]any{"extraId": castExtra})
	open(3, castE1, nil)
	open(4, castE2, nil)
	streams := tooMany(t, "the sixth", send(h, http.MethodPost, playSessionsRoute, kid, playJSON("play", castFilm, deviceN(5), nil)), 5)
	var titles []any
	for _, s := range streams {
		titles = append(titles, s["title"])
	}
	want := []any{nil, "Untitled", "Sintel · trailer", "Pioneer One · S01E01 · Earthfall", "Sintel (2010)"}
	if !slices.Equal(titles, want) {
		t.Errorf("titles %v, want %v", titles, want)
	}
}

// A beat may name any title: the refusal names none the person may not see.
func TestPC8TheRefusalNamesNoTitleThePersonMayNotSee(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	kid := limited(t, cw.is, "kid-1", 1, map[string]any{"max_rating": 12})
	id, _ := opensPlay(t, h, kid, "play", castFilm, playPhone)
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", kid, `{"itemId":"`+castAdult+`"}`); w.Code != http.StatusNoContent {
		t.Fatalf("the beat: %d %q", w.Code, w.Body)
	}
	streams := tooMany(t, "a second device", opensOn(h, kid, "play", playTV), 1)
	if title, named := streams[0]["title"]; named {
		t.Errorf("the refusal names %v to a person it is above", title)
	}
}

// openapi.yaml documents the refusal.
func TestPC8OpenAPIDocumentsTheRefusal(t *testing.T) {
	doc := string(openapi)
	open := yamlBlock(yamlBlock(doc, "  /v1/play/sessions:"), "    post:")
	for _, want := range []string{`"409":`, "too_many_streams", "PlayTooMany", "max_streams", "without a session"} {
		if !strings.Contains(open, want) {
			t.Errorf("the opening in openapi.yaml lacks %s", want)
		}
	}
	body := yamlBlock(doc, "    PlayTooMany:")
	for _, want := range []string{"enum: [too_many_streams, too_many_downloads]", "maxStreams:", "maxDownloads:", "sessions:", "device:", "title:", "state:", "startedAt:"} {
		if !strings.Contains(body, want) {
			t.Errorf("PlayTooMany lacks %s", want)
		}
	}
}
