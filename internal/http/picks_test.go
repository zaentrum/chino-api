package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// trackAnswer is the answer of GET progress at path, its keys in one order.
func trackAnswer(t *testing.T, h http.Handler, header http.Header, path string) string {
	t.Helper()
	w := do(h, http.MethodGet, path, header)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	return sameOrder(t, w.Body.String())
}

// sameOrder is the JSON text s with its keys in order, to compare two by.
func sameOrder(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func saveProgress(t *testing.T, h http.Handler, header http.Header, path, body string) {
	t.Helper()
	if w := send(h, http.MethodPost, path, header, body); w.Code != http.StatusNoContent {
		t.Fatalf("POST %s: %d %s", body, w.Code, w.Body)
	}
}

// GET progress gives back the audio and the subtitles a save named, with the
// resume point and never without one.
func Test11C56ProgressKeepsTheTracksPicked(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	katalog := ratedKatalog(t)
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: katalog.URL, StreamBaseURL: "http://chino-stream.invalid",
		ArtworkBaseURL: "http://katalog-manager.invalid", StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	viewer := bearerWith(t, is, "anna", nil)
	const path = "/api/v1/items/kid/progress"
	step := func(what, body, want string) {
		t.Helper()
		saveProgress(t, h, viewer, path, body)
		if got := trackAnswer(t, h, viewer, path); got != sameOrder(t, want) {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	at := func(pos string) string { return `{"position_sec":` + pos + `,"duration_sec":3000` }
	const (
		audio = `"audio":{"language":"de","commentary":false,"described":true}`
		subs  = `"subtitle":{"language":"en","sdh":true,"forced":false,"commentary":false}`
		off   = `"subtitle":{"language":"off"}`
	)
	with := func(pos, tracks string) string { return `{"position_sec":` + pos + `,"tracks":{` + tracks + `}}` }

	step("both", at("600")+`,"tracks":{`+audio+`,`+subs+`}}`, with("600", audio+","+subs))
	step("an old body", at("610")+`}`, with("610", audio+","+subs))
	step("null", at("620")+`,"tracks":null}`, with("620", audio+","+subs))
	step("off, the audio left out", at("630")+`,"tracks":{"audio":null,"subtitle":{"language":"off","sdh":true}}}`, with("630", audio+","+off))
	for what, bad := range map[string]string{
		"no language":  `{"audio":{"commentary":true},"subtitle":{}}`,
		"audio off":    `{"audio":{"language":"off"}}`,
		"not a tag":    `{"audio":{"language":"d e"},"subtitle":{"language":"<x>"}}`,
		"too long":     `{"subtitle":{"language":"en-` + strings.Repeat("abcdefgh-", 4) + `abcdefgh"}}`,
		"empty tracks": `{}`,
	} {
		step(what, at("640")+`,"tracks":`+bad+`}`, with("640", audio+","+off))
	}

	step("an unknown language", at("645")+`,"tracks":{"audio":{"language":"und"},"subtitle":{"language":"und","forced":true}}}`,
		with("645", `"audio":{"language":"und","commentary":false,"described":false},"subtitle":{"language":"und","sdh":false,"forced":true,"commentary":false}`))
	step("at most 30 s", at("30")+`,"tracks":{`+audio+`}}`, `{"position_sec":30}`)
	step("and then on", at("640")+`}`, `{"position_sec":640}`)
	step("picked again", at("650")+`,"tracks":{`+audio+`}}`, with("650", audio))
	step("finished", at("2990")+`,"tracks":{`+audio+`}}`, `{"finished":true,"position_sec":0}`)
	step("started again", at("600")+`}`, `{"position_sec":600}`)
	step("picked once more", at("650")+`,"tracks":{`+off+`}}`, with("650", off))
	step("dismissed", at("650")+`,"dismiss":true,"tracks":{`+off+`}}`, `{"position_sec":650}`)

	// A phone's position of an hour ago changes nothing over a newer one.
	step("on the TV", at("700")+`,"tracks":{`+audio+`}}`, with("700", audio))
	step("the phone's earlier one", at("500")+`,"played_ms_ago":3600000,"tracks":{`+off+`}}`, with("700", audio))
	step("the phone's later one", at("800")+`,"played_ms_ago":0,"tracks":{`+off+`}}`, with("800", audio+","+off))
}

// A cast TV saves and reads the sender's picks, for every episode of its
// title's file.
func Test11C56ACastSessionSavesTheSendersTracks(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castE1)
	const tracks = `"tracks":{"audio":{"language":"de","commentary":false,"described":false},"subtitle":{"language":"off"}}`

	saveProgress(t, h, castHeader(session), "/api/v1/cast/items/"+castE1+"/progress", `{"position_sec":600,"duration_sec":3000,`+tracks+`}`)
	want := sameOrder(t, `{"position_sec":600,`+tracks+`}`)
	if got := trackAnswer(t, h, castHeader(session), "/api/v1/cast/items/"+castE1+"/progress"); got != want {
		t.Errorf("the TV reads %s, want %s", got, want)
	}
	for _, id := range []string{castE1, castE2} {
		if got := trackAnswer(t, h, sender, "/api/v1/items/"+id+"/progress"); got != want {
			t.Errorf("the sender reads %s of %s, want %s", got, id, want)
		}
	}
}

// A save of a session another device took over is 410 and writes no pick.
func Test11C56AMovedSessionWritesNoPick(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	katalog := ratedKatalog(t)
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: katalog.URL, StreamBaseURL: "http://chino-stream.invalid",
		ArtworkBaseURL: "http://katalog-manager.invalid", StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	viewer := bearerWith(t, is, "anna", nil)
	const path = "/api/v1/items/kid/progress"
	saveProgress(t, h, viewer, path, `{"position_sec":600,"duration_sec":3000,"tracks":{"audio":{"language":"de"}}}`)
	want := trackAnswer(t, h, viewer, path)

	session, _, err := st.OpenPlaySession(context.Background(), "anna", store.PlayOpening{
		Kind: store.PlayKindPlay, ItemID: "kid", DeviceID: "tv-1", DeviceName: "TV", DeviceKind: "tv", Client: "app 1.0"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), `UPDATE play_sessions SET moved_to = $2 WHERE id = $1`, session, strings.Repeat("9", 32)); err != nil {
		t.Fatal(err)
	}
	for _, age := range []string{"", `,"played_ms_ago":0`} {
		body := `{"position_sec":700,"duration_sec":3000,"session":"` + session + `"` + age + `,"tracks":{"audio":{"language":"fr"}}}`
		if w := send(h, http.MethodPost, path, viewer, body); w.Code != http.StatusGone {
			t.Errorf("POST %s: %d %s, want 410", body, w.Code, w.Body)
		}
		if got := trackAnswer(t, h, viewer, path); got != want {
			t.Errorf("after the moved session's save: %s, want %s", got, want)
		}
	}
}
