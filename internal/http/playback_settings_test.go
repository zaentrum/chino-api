package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// Change 16.C33: the playback settings, kept with the account.

// The refusals of the five fields, as ADR-0023, part 4 has them.
const (
	audioInvalid     = `{"error":"audio_language_invalid","detail":"audio_language takes original, a language tag of at most 35 characters, or null"}` + "\n"
	subtitleInvalid  = `{"error":"subtitle_language_invalid","detail":"subtitle_language takes off, a language tag of at most 35 characters, or null"}` + "\n"
	skipInvalid      = `{"error":"auto_skip_intro_invalid","detail":"auto_skip_intro takes true, false or null"}` + "\n"
	playNextInvalid  = `{"error":"auto_play_next_invalid","detail":"auto_play_next takes true, false or null"}` + "\n"
	countdownInvalid = `{"error":"countdown_seconds_invalid","detail":"countdown_seconds takes a whole number from 1 to 15, or null"}` + "\n"
)

// played is the settings as the store answers them with the playback
// settings as given, as JSON text, and the three other fields at first.
func played(audio, subtitles, skip, next, countdown string) string {
	return `{"language":null,"watchlist_by_kind":false,"home_rows_hidden":[],"audio_language":` + audio +
		`,"subtitle_language":` + subtitles + `,"auto_skip_intro":` + skip + `,"auto_play_next":` + next +
		`,"countdown_seconds":` + countdown + "}\n"
}

// longestTag is a language tag of 35 characters.
const longestTag = "zh-Hans-CN-x-abcdefgh-abcdefgh-abcd"

// What a field does not take is refused, whether or not a database keeps
// anything; what it takes passes, and without a database is answered as any
// change is there.
func Test16C33WhatThePlaybackSettingsTake(t *testing.T) {
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	var cases []settingsCase
	refuse := func(field, want string, values ...string) {
		for _, v := range values {
			cases = append(cases, settingsCase{field + " " + v, http.MethodPatch, `{"` + field + `":` + v + `}`, http.StatusBadRequest, want})
		}
	}
	take := func(field string, values ...string) {
		for _, v := range values {
			cases = append(cases, settingsCase{field + " " + v, http.MethodPatch, `{"` + field + `":` + v + `}`,
				http.StatusNotFound, "list not found\n"})
		}
	}
	noLanguage := []string{`""`, `"orig"`, `"ORIG"`, `"x"`, `"de_DE"`, `"de "`, `"` + longestTag + `e"`,
		`true`, `1`, `[]`, `["de"]`, `{}`}
	refuse("audio_language", audioInvalid, append([]string{`"off"`, `"Off"`, `"Original"`, `"ORIGINAL"`}, noLanguage...)...)
	refuse("subtitle_language", subtitleInvalid, append([]string{`"original"`, `"Original"`, `"OFF"`, `"Off"`}, noLanguage...)...)
	for field, want := range map[string]string{"auto_skip_intro": skipInvalid, "auto_play_next": playNextInvalid} {
		refuse(field, want, `"true"`, `"false"`, `""`, `0`, `1`, `[]`, `[true]`, `{}`)
		take(field, `true`, `false`, `null`)
	}
	refuse("countdown_seconds", countdownInvalid, `0`, `16`, `-1`, `3.5`, `3.0`, `1e1`, `99999999999999999999`,
		`"3"`, `""`, `true`, `[]`, `{}`)
	take("countdown_seconds", `1`, `3`, `15`, `null`)
	tags := []string{`"de"`, `"de-CH"`, `"zh-Hans"`, `"eng"`, `"` + longestTag + `"`, `null`}
	take("audio_language", append([]string{`"original"`}, tags...)...)
	take("subtitle_language", append([]string{`"off"`}, tags...)...)
	checkSettings(t, h, bearerWith(t, is, "viewer-1", nil), cases)
}

// Against Postgres: each of the five is null while nothing is chosen, for a
// person without a row and for one whose row holds another field; a chosen
// false, off and 3 are answered as chosen, and null clears one and no other.
func Test16C33NothingChosenIsToldFromAChoice(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	none := played(`null`, `null`, `null`, `null`, `null`)
	all := played(`"original"`, `"off"`, `false`, `false`, `3`)
	checkSettings(t, h, bearerWith(t, is, "viewer-1", nil), []settingsCase{
		{"without a row", http.MethodGet, ``, http.StatusOK, none},
		{"a change of nothing without a row", http.MethodPatch, `{}`, http.StatusOK, none},
		{"a row of another field", http.MethodPatch, `{"watchlist_by_kind":false}`, http.StatusOK, none},
		{"read from that row", http.MethodGet, ``, http.StatusOK, none},
		{"audio", http.MethodPatch, `{"audio_language":"original"}`, http.StatusOK, played(`"original"`, `null`, `null`, `null`, `null`)},
		{"subtitles off", http.MethodPatch, `{"subtitle_language":"off"}`, http.StatusOK, played(`"original"`, `"off"`, `null`, `null`, `null`)},
		{"skip false", http.MethodPatch, `{"auto_skip_intro":false}`, http.StatusOK, played(`"original"`, `"off"`, `false`, `null`, `null`)},
		{"play next false", http.MethodPatch, `{"auto_play_next":false}`, http.StatusOK, played(`"original"`, `"off"`, `false`, `false`, `null`)},
		{"countdown 3", http.MethodPatch, `{"countdown_seconds":3}`, http.StatusOK, all},
		{"kept", http.MethodGet, ``, http.StatusOK, all},
		{"a change of nothing", http.MethodPatch, `{}`, http.StatusOK, all},
		{"audio cleared", http.MethodPatch, `{"audio_language":null}`, http.StatusOK, played(`null`, `"off"`, `false`, `false`, `3`)},
		{"subtitles cleared", http.MethodPatch, `{"subtitle_language":null}`, http.StatusOK, played(`null`, `null`, `false`, `false`, `3`)},
		{"skip cleared", http.MethodPatch, `{"auto_skip_intro":null}`, http.StatusOK, played(`null`, `null`, `null`, `false`, `3`)},
		{"play next cleared", http.MethodPatch, `{"auto_play_next":null}`, http.StatusOK, played(`null`, `null`, `null`, `null`, `3`)},
		{"countdown cleared", http.MethodPatch, `{"countdown_seconds":null}`, http.StatusOK, none},
		{"kept cleared", http.MethodGet, ``, http.StatusOK, none},
		{"all in one request", http.MethodPatch, `{"audio_language":"de","subtitle_language":"zh-Hans","auto_skip_intro":true,"auto_play_next":true,"countdown_seconds":15}`,
			http.StatusOK, played(`"de"`, `"zh-Hans"`, `true`, `true`, `15`)},
		{"all cleared in one", http.MethodPatch, `{"audio_language":null,"subtitle_language":null,"auto_skip_intro":null,"auto_play_next":null,"countdown_seconds":null}`,
			http.StatusOK, none},
	})
	// A row that first holds one of the five has the three others at first.
	checkSettings(t, h, bearerWith(t, is, "viewer-2", nil), []settingsCase{
		{"the first write is one of the five", http.MethodPatch, `{"auto_play_next":false}`, http.StatusOK, played(`null`, `null`, `null`, `false`, `null`)},
	})

	// A first write that clears keeps nothing chosen too.
	checkSettings(t, h, bearerWith(t, is, "viewer-4", nil), []settingsCase{
		{"the first write clears all five", http.MethodPatch, `{"audio_language":null,"subtitle_language":null,"auto_skip_intro":null,"auto_play_next":null,"countdown_seconds":null}`,
			http.StatusOK, none},
	})

	// In the database too, nothing chosen is NULL, in the row of a server
	// before the five among them.
	ctx := context.Background()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	if _, err := db.Exec(ctx, `INSERT INTO account_settings (user_id, language, watchlist_by_kind, home_rows_hidden, updated_at)
		VALUES ('viewer-3', 'de', true, '{next-up}', now())`); err != nil {
		t.Fatal(err)
	}
	var unchosen int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM account_settings WHERE user_id IN ('viewer-1', 'viewer-3', 'viewer-4')
		AND num_nulls(audio_language, subtitle_language, auto_skip_intro, auto_play_next, countdown_seconds) = 5`).Scan(&unchosen); err != nil || unchosen != 3 {
		t.Errorf("%d rows with all five NULL, %v; want 3", unchosen, err)
	}
	checkSettings(t, h, bearerWith(t, is, "viewer-3", nil), []settingsCase{
		{"a row written without the five", http.MethodGet, ``, http.StatusOK,
			`{"language":"de","watchlist_by_kind":true,"home_rows_hidden":["next-up"],"audio_language":null,"subtitle_language":null,"auto_skip_intro":null,"auto_play_next":null,"countdown_seconds":null}` + "\n"},
	})
}

// Against Postgres: a refused request changes nothing, the fields beside the
// refused one neither, the three kept before among them.
func Test16C33ARefusedPlaybackSettingChangesNothing(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	kept := `{"language":"de","watchlist_by_kind":true,"home_rows_hidden":["next-up"],"audio_language":"original","subtitle_language":"off","auto_skip_intro":false,"auto_play_next":false,"countdown_seconds":3}` + "\n"
	// Every case changes each field beside the refused one.
	beside := map[string]string{
		"language": `"fr"`, "watchlist_by_kind": `false`, "home_rows_hidden": `{"add":["top-rated"]}`,
		"audio_language": `"ja"`, "subtitle_language": `"en"`, "auto_skip_intro": `true`, "auto_play_next": `true`,
		"countdown_seconds": `9`,
	}
	cases := []settingsCase{{"chosen", http.MethodPatch,
		`{"language":"de","watchlist_by_kind":true,"home_rows_hidden":{"add":["next-up"]},"audio_language":"original","subtitle_language":"off","auto_skip_intro":false,"auto_play_next":false,"countdown_seconds":3}`,
		http.StatusOK, kept}}
	for _, refused := range []struct{ field, value, want string }{
		{"audio_language", `"off"`, audioInvalid},
		{"subtitle_language", `"original"`, subtitleInvalid},
		{"auto_skip_intro", `"false"`, skipInvalid},
		{"auto_play_next", `0`, playNextInvalid},
		{"countdown_seconds", `16`, countdownInvalid},
		{"theme", `"dark"`, unknownTheme},
	} {
		var body []string
		for field, value := range beside {
			if field != refused.field {
				body = append(body, `"`+field+`":`+value)
			}
		}
		body = append(body, `"`+refused.field+`":`+refused.value)
		cases = append(cases,
			settingsCase{refused.field + " refused", http.MethodPatch, "{" + strings.Join(body, ",") + "}", http.StatusBadRequest, refused.want},
			settingsCase{"after " + refused.field, http.MethodGet, ``, http.StatusOK, kept})
	}
	checkSettings(t, h, bearerWith(t, is, "viewer-1", nil), cases)
}

// Against Postgres: changes of different fields that reach the database at
// the same moment all stay. The table is held against writes until every
// request waits to write, so that each began before any of them was kept;
// once for a person without a row, once for one with a row.
func Test16C33ChangesOfDifferentFieldsAtOneMomentAllStay(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	bearer := bearerWith(t, is, "viewer-1", nil)
	ctx := context.Background()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	// atOnce sends the two changes so that both wait at the table together.
	atOnce := func(first, second string) {
		t.Helper()
		hold, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hold.Rollback(ctx) }()
		// Reads pass this lock, writes wait for it.
		if _, err := hold.Exec(ctx, `LOCK TABLE account_settings IN EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 2)
		for _, body := range []string{first, second} {
			go func() { done <- send(h, http.MethodPatch, settingsRoute, bearer, body) }()
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var waiting int
			// A transaction sees the activity as it first read it.
			if _, err := hold.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
				t.Fatal(err)
			}
			if err := hold.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pg_backend_pid() = ANY(pg_blocking_pids(pid))`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s and %s: %d requests wait to write, want 2", first, second, waiting)
			}
		}
		if err := hold.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if w := <-done; w.Code != http.StatusOK {
				t.Errorf("%s or %s: %d %q", first, second, w.Code, w.Body)
			}
		}
	}

	atOnce(`{"audio_language":"ja"}`, `{"subtitle_language":"en"}`)
	checkSettings(t, h, bearer, []settingsCase{
		{"without a row before", http.MethodGet, ``, http.StatusOK, played(`"ja"`, `"en"`, `null`, `null`, `null`)},
	})
	atOnce(`{"auto_skip_intro":false}`, `{"auto_play_next":false}`)
	atOnce(`{"countdown_seconds":9}`, `{"audio_language":null}`)
	checkSettings(t, h, bearer, []settingsCase{
		{"with a row before", http.MethodGet, ``, http.StatusOK, played(`null`, `"en"`, `false`, `false`, `9`)},
	})
	atOnce(`{"language":"de"}`, `{"subtitle_language":"off"}`)
	atOnce(`{"countdown_seconds":null}`, `{"watchlist_by_kind":true}`)
	checkSettings(t, h, bearer, []settingsCase{
		{"one of the five and one kept before", http.MethodGet, ``, http.StatusOK,
			`{"language":"de","watchlist_by_kind":true,"home_rows_hidden":[],"audio_language":null,"subtitle_language":"off","auto_skip_intro":false,"auto_play_next":false,"countdown_seconds":null}` + "\n"},
	})
}

// Against Postgres: the playback settings go with the account's data.
func Test16C33ThePlaybackSettingsGoWithTheAccount(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := accountRouter(t, is, fp.URL, deletionToken, st)
	kid := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-3", "chino", realm("zaentrum-user"))}}
	chosen := played(`"de"`, `"off"`, `false`, `false`, `7`)
	checkSettings(t, h, kid, []settingsCase{{"chosen", http.MethodPatch,
		`{"audio_language":"de","subtitle_language":"off","auto_skip_intro":false,"auto_play_next":false,"countdown_seconds":7}`,
		http.StatusOK, chosen}})
	fp.status, fp.body = http.StatusNoContent, ""
	if w := do(h, http.MethodDelete, "/api/v1/me", kid); w.Code != http.StatusOK {
		t.Fatalf("deleted: %d %s", w.Code, w.Body)
	}
	checkSettings(t, h, kid, []settingsCase{{"deleted", http.MethodGet, ``, http.StatusOK, played(`null`, `null`, `null`, `null`, `null`)}})
}

// features.playback_settings is true exactly where the account keeps its
// settings: on a server with a database and sign-in on.
func Test16C33AppConfigSaysWhetherThePlaybackSettingsAreKept(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		for _, signIn := range []bool{true, false} {
			w := httptest.NewRecorder()
			appConfig(config.Config{OIDCEnabled: signIn}, keeps, nil, nil, nil, nil)(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
			if got, ok := featuresOf(t, w)["playback_settings"]; !ok || got != (keeps && signIn) {
				t.Errorf("keeps settings %v, sign-in %v: features.playback_settings = %v (present %v)", keeps, signIn, got, ok)
			}
		}
	}
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	if f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil)); !f["playback_settings"] {
		t.Error("with a database and sign-in: features.playback_settings = false")
	}
	off, err := NewRouter(config.Config{OIDCEnabled: false, KatalogBaseURL: "http://katalog-api.invalid",
		StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	if f := featuresOf(t, do(off, http.MethodGet, "/api/config", nil)); f["playback_settings"] {
		t.Error("with sign-in off: features.playback_settings = true")
	}
}

// openapi.yaml lists the five fields, their codes and the flag.
func Test16C33OpenAPIListsThePlaybackSettings(t *testing.T) {
	doc := string(openapi)
	for _, field := range []string{"audio_language", "subtitle_language", "auto_skip_intro", "auto_play_next", "countdown_seconds"} {
		for _, schema := range []string{"    Settings:", "    SettingsChange:"} {
			if !strings.Contains(yamlBlock(doc, schema), "\n        "+field+":\n") {
				t.Errorf("%s in openapi.yaml has no %s", strings.TrimSpace(schema), field)
			}
		}
		if !strings.Contains(yamlBlock(doc, "    SettingRefusal:"), field+"_invalid") {
			t.Errorf("SettingRefusal does not list %s_invalid", field)
		}
		if !strings.Contains(yamlBlock(doc, "  /v1/me/settings:"), field+"_invalid:") {
			t.Errorf("/v1/me/settings has no example of %s_invalid", field)
		}
	}
	if yamlBlock(yamlBlock(doc, "    AppConfig:"), "            playback_settings:") == "" {
		t.Error("AppConfig in openapi.yaml has no features.playback_settings")
	}
}
