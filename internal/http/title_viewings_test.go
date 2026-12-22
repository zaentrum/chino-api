package http

import (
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
func countsCatalog(t *testing.T, grown *atomic.Bool) *recorder {
	return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path := r.URL.Path; path {
		case "/api/v1/items/m1", "/api/v1/items/m2":
			_, _ = io.WriteString(w, `{"id":"`+path[len("/api/v1/items/"):]+`","type":"movie","title":"The Paper Lantern"}`)
		case "/api/v1/items/s1", "/api/v1/items/s2", "/api/v1/items/s3":
			_, _ = io.WriteString(w, `{"id":"`+path[len("/api/v1/items/"):]+`","type":"series","title":"Harbour Nights"}`)
		case "/api/v1/series/s1/episodes":
			more := ""
			if grown.Load() {
				more = `,{"id":"e26","type":"episode","title":"Later","season_number":2,"episode_number":1,"year":2026},
					{"id":"e27","type":"episode","title":"Latest","season_number":3,"episode_number":1,"year":2027}`
			}
			_, _ = io.WriteString(w, `{"items":[
				{"id":"sp","type":"episode","title":"Extra","season_number":0,"episode_number":1,"year":2024},
				{"id":"e1","type":"episode","title":"One","season_number":1,"episode_number":1,"year":2024},
				{"id":"e2","type":"episode","title":"Two","season_number":1,"episode_number":2,"year":2024},
				{"id":"e3","type":"episode","title":"Three","season_number":1,"episode_number":3}`+more+`]}`)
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
		"m1/viewings?tz=UTC":                 `{"count":3,"days":["2026-12-03","2026-12-03","2026-10-31"]}`,
		"m1/viewings?" + tz("Europe/Zurich"): `{"count":3,"days":["2026-12-03","2026-12-03","2026-11-01"]}`,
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
	get("s1", `{"count":0,"days":[],"episodes":{"e1":{"count":1,"days":["2025-03-01"]},"e2":{"count":1,"days":["2025-03-02"]}}}`)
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
		`"sp":{"count":1,"days":["2025-07-01"]}}}`
	get("s1", `{"count":2,"days":["2025-06-01","2025-03-05"],"episodes":{`+episodes)
	// Episodes of 2026 and 2027 come out: the runs of 2025 stand.
	grown.Store(true)
	get("s1", `{"count":2,"days":["2025-06-01","2025-03-05"],"episodes":{`+episodes)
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
	get("s2", `{"count":0,"days":[],"episodes":{"x1":{"count":1,"days":["2025-03-01"]}}}`)
}
