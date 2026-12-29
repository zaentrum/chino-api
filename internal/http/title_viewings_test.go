package http

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// countsCatalog is a katalog-api of the movie m1, the series s1 and two that
// are no more than their name says. s1 has a special, two episodes of 2024
// and one without a year; while grown is set it also has an episode of 2026
// and one of 2027.
// A viewer with an age cap is not served e3, by id or in a list.
func countsCatalog(t *testing.T, grown *atomic.Bool) *recorder {
	return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		capped := r.URL.Query().Has("max_rating")
		switch path := r.URL.Path; path {
		case "/api/v1/visible":
			var ids []string
			for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
				if id != "e3" {
					ids = append(ids, `"`+id+`"`)
				}
			}
			_, _ = io.WriteString(w, `{"ids":[`+strings.Join(ids, ",")+`]}`)
		case "/api/v1/items/e1":
			_, _ = io.WriteString(w, `{"id":"e1","type":"episode","title":"One","season_number":1,"episode_number":1,"year":2024}`)
		case "/api/v1/items/m1", "/api/v1/items/m2":
			_, _ = io.WriteString(w, `{"id":"`+path[len("/api/v1/items/"):]+`","type":"movie","title":"The Paper Lantern"}`)
		case "/api/v1/items/s1", "/api/v1/items/s2", "/api/v1/items/s3", "/api/v1/items/s4":
			_, _ = io.WriteString(w, `{"id":"`+path[len("/api/v1/items/"):]+`","type":"series","title":"Harbour Nights"}`)
		case "/api/v1/series/s1/episodes":
			more := ""
			if grown.Load() {
				more = `,{"id":"e26","type":"episode","title":"Later","season_number":2,"episode_number":1,"year":2026},
					{"id":"e27","type":"episode","title":"Latest","season_number":3,"episode_number":1,"year":2027}`
			}
			third := `,{"id":"e3","type":"episode","title":"Three","season_number":1,"episode_number":3}`
			if capped {
				third = ""
			}
			_, _ = io.WriteString(w, `{"items":[
				{"id":"sp","type":"episode","title":"Extra","season_number":0,"episode_number":1,"year":2024},
				{"id":"e1","type":"episode","title":"One","season_number":1,"episode_number":1,"year":2024},
				{"id":"e2","type":"episode","title":"Two","season_number":1,"episode_number":2,"year":2024}`+third+more+`]}`)
		case "/api/v1/series/s2/episodes":
			_, _ = io.WriteString(w, `{"items":[{"id":"x1","type":"episode","title":"Only extra","season_number":0,"episode_number":1}]}`)
		case "/api/v1/series/s3/episodes":
			http.Error(w, "broken", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
}

// 6.C27: a movie and an episode say each viewing's day in the viewer's zone,
// newest first, of this account alone.
func Test6C27AMovieSaysItsViewingsInTheViewersZone(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, countsCatalog(t, new(atomic.Bool)).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"m1", "2026-10-31T23:30:00Z"}, // 1 November at +01:00
		{"m1", "2026-12-03T09:00:00Z"},
		{"m1", "2026-12-03T20:00:00Z"}, // twice on one day
	})
	viewAt(t, dsn, "v2", [][2]string{{"m1", "2026-01-01T10:00:00Z"}})
	user := bearerWith(t, is, "v1", nil)

	for query, want := range map[string]string{
		"m1/viewings?tz=UTC":                 `{"count":3,"days":["2026-12-03","2026-12-03","2026-10-31"],"all_accounts":4}`,
		"m1/viewings?" + tz("Europe/Zurich"): `{"count":3,"days":["2026-12-03","2026-12-03","2026-11-01"],"all_accounts":4}`,
		"m2/viewings?tz=UTC":                 `{"count":0,"days":[]}`,
	} {
		w := do(h, http.MethodGet, "/api/v1/me/items/"+query, user)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
			t.Errorf("%s: %d %s, want %s", query, w.Code, w.Body, want)
		}
	}
	for query, want := range map[string]int{
		"m1/viewings":            http.StatusBadRequest,
		"m1/viewings?tz=Nowhere": http.StatusBadRequest,
		"gone/viewings?tz=UTC":   http.StatusNotFound,
		"s3/viewings?tz=UTC":     http.StatusBadGateway,
	} {
		if w := do(h, http.MethodGet, "/api/v1/me/items/"+query, user); w.Code != want {
			t.Errorf("%s: %d %s, want %d", query, w.Code, w.Body, want)
		}
	}
}

// 6.C27: a show counts full run-throughs, specials left out, each on the day
// of the latest k-th viewing, and gives its episodes' viewings with them. An
// episode released in a later year does not undo a run.
func Test6C27AShowCountsFullRunThroughs(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	grown := new(atomic.Bool)
	h := filesRouter(t, is, countsCatalog(t, grown).URL, st)
	user := bearerWith(t, is, "v1", nil)
	get := func(id, want string) {
		t.Helper()
		w := do(h, http.MethodGet, "/api/v1/me/items/"+id+"/viewings?tz=UTC", user)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
			t.Errorf("%s: %d %s, want %s", id, w.Code, w.Body, want)
		}
	}

	get("s1", `{"count":0,"days":[],"episodes":{}}`)
	viewAt(t, dsn, "v1", [][2]string{
		{"s1", "2025-01-01T10:00:00Z"}, // a mark on the show itself is no run
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
	})
	// Episode three is not watched yet.
	get("s1", `{"count":0,"days":[],"episodes":{"e1":{"count":1,"days":["2025-03-01"]},"e2":{"count":1,"days":["2025-03-02"]}},"all_accounts":0.7,"episodes_all_accounts":{"e1":1,"e2":1}}`)
	viewAt(t, dsn, "v1", [][2]string{
		{"e3", "2025-03-05T10:00:00Z"},
		{"e1", "2025-04-01T10:00:00Z"}, // a second time, before e3's first
		{"e1", "2025-04-02T10:00:00Z"}, // a third
		{"e2", "2025-06-01T10:00:00Z"},
		{"e3", "2025-05-01T10:00:00Z"},
		{"sp", "2025-07-01T10:00:00Z"},
	})
	episodes := `"e1":{"count":3,"days":["2025-04-02","2025-04-01","2025-03-01"]},` +
		`"e2":{"count":2,"days":["2025-06-01","2025-03-02"]},` +
		`"e3":{"count":2,"days":["2025-05-01","2025-03-05"]},` +
		`"sp":{"count":1,"days":["2025-07-01"]}},`
	totals := `"episodes_all_accounts":{"e1":3,"e2":2,"e3":2,"sp":1}}`
	get("s1", `{"count":2,"days":["2025-06-01","2025-03-05"],"episodes":{`+episodes+`"all_accounts":2.3,`+totals)
	// Episodes of 2026 and 2027 come out: the runs of 2025 stand.
	grown.Store(true)
	get("s1", `{"count":2,"days":["2025-06-01","2025-03-05"],"episodes":{`+episodes+`"all_accounts":1.4,`+totals)
	// A third run, in 2026: the episode of 2026 counts for it and has to
	// have been watched three times, the one of 2027 does not count.
	viewAt(t, dsn, "v1", [][2]string{
		{"e2", "2026-02-01T10:00:00Z"},
		{"e3", "2026-02-02T10:00:00Z"},
		{"e26", "2026-02-03T10:00:00Z"},
		{"e26", "2026-02-04T10:00:00Z"},
	})
	w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", user)
	if !strings.HasPrefix(w.Body.String(), `{"count":2,"days":["2025-06-01","2025-03-05"],`) {
		t.Errorf("two viewings of the new episode: %s", w.Body)
	}
	viewAt(t, dsn, "v1", [][2]string{{"e26", "2026-02-05T10:00:00Z"}})
	w = do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", user)
	if !strings.HasPrefix(w.Body.String(), `{"count":3,"days":["2026-02-05","2025-06-01","2025-03-05"],`) {
		t.Errorf("the third run: %s", w.Body)
	}

	// A show of specials alone has no run.
	viewAt(t, dsn, "v1", [][2]string{{"x1", "2025-03-01T10:00:00Z"}})
	get("s2", `{"count":0,"days":[],"episodes":{"x1":{"count":1,"days":["2025-03-01"]}},"episodes_all_accounts":{"x1":1}}`)
}

// 6.C27: an episode the viewer's limits leave out is neither listed nor asked
// of a run.
func Test6C27ALimitedViewersRunsLeaveHiddenEpisodesOut(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, countsCatalog(t, new(atomic.Bool)).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
		{"e3", "2025-03-05T10:00:00Z"}, // watched before the cap
	})
	seen := `"e1":{"count":1,"days":["2025-03-01"]},"e2":{"count":1,"days":["2025-03-02"]}`
	for _, tc := range []struct {
		claim any
		want  string
	}{
		{nil, `{"count":1,"days":["2025-03-05"],"episodes":{` + seen + `,"e3":{"count":1,"days":["2025-03-05"]}},"all_accounts":1,"episodes_all_accounts":{"e1":1,"e2":1,"e3":1}}`},
		{12, `{"count":1,"days":["2025-03-02"],"episodes":{` + seen + `},"all_accounts":1,"episodes_all_accounts":{"e1":1,"e2":1}}`},
	} {
		w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", bearerWith(t, is, "v1", tc.claim))
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != tc.want {
			t.Errorf("cap %v: %d %s, want %s", tc.claim, w.Code, w.Body, tc.want)
		}
	}
}

// 6.C27: whether an episode was out when a run ended goes by the year in the
// viewer's zone: a run ended at 00:30 on New Year's Day there has the new
// year's episode to ask for, one ended in the old year in UTC has not.
func Test6C27ARunsYearIsTheViewersZones(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	grown := new(atomic.Bool)
	grown.Store(true)
	h := filesRouter(t, is, countsCatalog(t, grown).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-12-30T10:00:00Z"},
		{"e2", "2025-12-30T11:00:00Z"},
		{"e3", "2025-12-31T23:30:00Z"},
	})
	user := bearerWith(t, is, "v1", nil)
	for zone, want := range map[string]string{
		"UTC":           `{"count":1,"days":["2025-12-31"],`,
		"Europe/Zurich": `{"count":0,"days":[],`,
	} {
		w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?"+tz(zone), user)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s…", zone, w.Code, w.Body, want)
		}
	}
}

// 6.C27: an episode says its own viewings, a show counts none of another
// account's as this account's, and a show whose episodes the catalog does not list is 404.
func Test6C27AnEpisodeAnotherAccountAndAShowWithoutAList(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, countsCatalog(t, new(atomic.Bool)).URL, st)
	viewAt(t, dsn, "v2", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
		{"e3", "2025-03-03T10:00:00Z"},
	})
	for _, tc := range []struct {
		user, id string
		code     int
		want     string
	}{
		{"v2", "e1", http.StatusOK, `{"count":1,"days":["2025-03-01"],"all_accounts":1}`},
		{"v1", "e1", http.StatusOK, `{"count":0,"days":[],"all_accounts":1}`},
		{"v1", "s1", http.StatusOK, `{"count":0,"days":[],"episodes":{},"all_accounts":1,"episodes_all_accounts":{"e1":1,"e2":1,"e3":1}}`},
		{"v1", "s4", http.StatusNotFound, "not found"},
	} {
		w := do(h, http.MethodGet, "/api/v1/me/items/"+tc.id+"/viewings?tz=UTC", bearerWith(t, is, tc.user, nil))
		if w.Code != tc.code || strings.TrimSpace(w.Body.String()) != tc.want {
			t.Errorf("%s, %s: %d %s, want %d %s", tc.user, tc.id, w.Code, w.Body, tc.code, tc.want)
		}
	}
}

// 6.C27: an episode added after a run was completed does not undo it; added is a matter of the instant, and an episode
// the catalog gives no date is held to its year alone.
func Test6C27AnEpisodeAddedLaterDoesNotUndoARun(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	added := new(atomic.Value)
	added.Store("")
	cat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/items/s1":
			_, _ = io.WriteString(w, `{"id":"s1","type":"series","title":"Harbour Nights"}`)
		case "/api/v1/series/s1/episodes":
			third := ""
			if at := added.Load().(string); at != "none" {
				third = `,"added_at":"` + at + `"`
			}
			_, _ = io.WriteString(w, `{"items":[
				{"id":"e1","type":"episode","title":"One","season_number":1,"episode_number":1,"year":2024,"added_at":"2025-01-01T00:00:00Z"},
				{"id":"e2","type":"episode","title":"Two","season_number":1,"episode_number":2,"year":2024},
				{"id":"e3","type":"episode","title":"Three","season_number":1,"episode_number":3,"year":2024`+third+`}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	h := filesRouter(t, is, cat.URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
	})
	// v2 watched the third one before the date the catalog now gives it.
	viewAt(t, dsn, "v2", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e3", "2025-03-01T11:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
		{"e1", "2025-04-01T10:00:00Z"},
		{"e2", "2025-04-02T10:00:00Z"},
	})
	runs := func(user, at, want string) {
		t.Helper()
		added.Store(at)
		w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", bearerWith(t, is, user, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), want+`,"episodes"`) {
			t.Errorf("%s, added %s: %d %s, want %s…", user, at, w.Code, w.Body, want)
		}
	}
	one := `{"count":1,"days":["2025-03-02"]`
	none := `{"count":0,"days":[]`
	runs("v1", "2025-03-02T10:00:01Z", one) // a second after the run
	runs("v1", "2025-03-02T10:00:00Z", none)
	runs("v1", "2025-03-02T09:00:00Z", none) // the same day, before it
	runs("v1", "none", none)                 // as an older katalog-api
	// Watched once by then: it counts for the first run, and the second,
	// which asks two viewings of it, does not ask it.
	runs("v2", "2026-01-01T00:00:00Z", `{"count":2,"days":["2025-04-02","2025-03-02"]`)

	// Apps are sent no date: it is read to count with.
	w := do(h, http.MethodGet, "/api/v1/series/s1/episodes", bearerWith(t, is, "v1", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "added_at") {
		t.Errorf("the episode list: %d %s", w.Code, w.Body)
	}
}

// showOf is a katalog-api of the series s1 with the episodes list, the JSON
// of its items.
func showOf(t *testing.T, list func() string) *recorder {
	return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/items/s1":
			_, _ = io.WriteString(w, `{"id":"s1","type":"series","title":"Harbour Nights"}`)
		case "/api/v1/series/s1/episodes":
			_, _ = io.WriteString(w, `{"items":[`+list()+`]}`)
		default:
			http.NotFound(w, r)
		}
	})
}

// episodeAdded is the episode e<n> of 2019, added at added.
func episodeAdded(n int, added string) string {
	return fmt.Sprintf(`{"id":"e%d","type":"episode","title":"Part","season_number":1,"episode_number":%d,"year":2019,"added_at":"%s"}`, n, n, added)
}

// 6.C27: viewings older than the date the catalog gives their episode excuse
// no other episode: ten taken in since, and one of them seen before, are no
// run-through, once or twice.
func Test6C27AnOldViewingOfAShowTakenInSinceIsNoRun(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var eps []string
	for n := 1; n <= 10; n++ {
		eps = append(eps, episodeAdded(n, "2026-01-01T00:00:00Z"))
	}
	h := filesRouter(t, is, showOf(t, func() string { return strings.Join(eps, ",") }).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2020-03-01T10:00:00Z"},
		{"e1", "2020-04-01T10:00:00Z"},
	})
	w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", bearerWith(t, is, "v1", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), `{"count":0,"days":[],`) {
		t.Errorf("%d %s, want no run", w.Code, w.Body)
	}
}

// 6.C27: a run-through stands when an episode is added after it, the second
// as the first, and the added one is asked of a run it had not the viewings
// for only from when it was there.
func Test6C27RunsStandWhenAnEpisodeIsAddedAfterThem(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	grown := new(atomic.Bool)
	h := filesRouter(t, is, showOf(t, func() string {
		list := episodeAdded(1, "2025-01-01T00:00:00Z") + "," + episodeAdded(2, "2025-01-01T00:00:00Z")
		if grown.Load() {
			list += "," + episodeAdded(3, "2025-06-01T00:00:00Z")
		}
		return list
	}).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
		{"e1", "2025-04-01T10:00:00Z"},
		{"e2", "2025-04-02T10:00:00Z"},
	})
	runs := func(want string) {
		t.Helper()
		w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", bearerWith(t, is, "v1", nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), want+`,"episodes"`) {
			t.Errorf("%d %s, want %s…", w.Code, w.Body, want)
		}
	}
	two := `{"count":2,"days":["2025-04-02","2025-03-02"]`
	runs(two)
	grown.Store(true)
	runs(two)
	// A third run has the added episode to ask for, three times.
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-07-01T10:00:00Z"},
		{"e2", "2025-07-02T10:00:00Z"},
		{"e3", "2025-07-03T10:00:00Z"},
	})
	runs(two)
}

// 6.C27: an episode of a later year that was watched fewer times than a run
// asks does not undo that run.
func Test6C27ALaterYearsEpisodeSeenOnceDoesNotUndoTheSecondRun(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, showOf(t, func() string {
		return `{"id":"e1","type":"episode","title":"One","season_number":1,"episode_number":1,"year":2024},
			{"id":"e2","type":"episode","title":"Two","season_number":1,"episode_number":2,"year":2026}`
	}).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"e1", "2025-03-01T10:00:00Z"},
		{"e2", "2025-03-02T10:00:00Z"},
		{"e1", "2025-04-01T10:00:00Z"},
	})
	w := do(h, http.MethodGet, "/api/v1/me/items/s1/viewings?tz=UTC", bearerWith(t, is, "v1", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), `{"count":2,"days":["2025-04-01","2025-03-01"],`) {
		t.Errorf("%d %s, want two runs", w.Code, w.Body)
	}
}
