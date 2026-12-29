package http

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// viewingsAnswer expects GET /me/items/{id}/viewings of header to answer want.
func viewingsAnswer(t *testing.T, h http.Handler, header http.Header, id, want string) {
	t.Helper()
	w := do(h, http.MethodGet, "/api/v1/me/items/"+id+"/viewings?tz=UTC", header)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("%s: %d %s, want %s", id, w.Code, w.Body, want)
	}
}

// 6.C29: a movie and an episode say how often all accounts watched them, this
// account's viewings among them, and nothing where nobody did.
func Test6C29AMovieAndAnEpisodeSayTheViewingsOfAllAccounts(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, countsCatalog(t, new(atomic.Bool)).URL, st)
	viewAt(t, dsn, "v1", [][2]string{{"m1", "2026-03-01T10:00:00Z"}})
	viewAt(t, dsn, "v2", [][2]string{
		{"m1", "2026-01-01T10:00:00Z"},
		{"m1", "2026-02-01T10:00:00Z"},
		{"e1", "2026-02-01T10:00:00Z"},
	})
	v1, v3 := bearerWith(t, is, "v1", nil), bearerWith(t, is, "v3", nil)
	viewingsAnswer(t, h, v1, "m1", `{"count":1,"days":["2026-03-01"],"all_accounts":3}`)
	viewingsAnswer(t, h, v3, "m1", `{"count":0,"days":[],"all_accounts":3}`)
	viewingsAnswer(t, h, v1, "e1", `{"count":0,"days":[],"all_accounts":1}`)
	viewingsAnswer(t, h, v1, "m2", `{"count":0,"days":[]}`)
}

// 6.C29: a show says the viewings of all accounts per episode, specials left
// out, and each episode's number, one this account never watched among them.
// Its own entries (count, days, episodes) stay this account's. An episode the
// viewer's limits leave out is in neither number.
func Test6C29AShowSaysTheViewingsOfAllAccounts(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, countsCatalog(t, new(atomic.Bool)).URL, st)
	v1 := bearerWith(t, is, "v1", nil)
	viewingsAnswer(t, h, v1, "s1", `{"count":0,"days":[],"episodes":{}}`)

	// A special alone, and a mark on the show itself: the show says nothing,
	// the special's row its number.
	viewAt(t, dsn, "v2", [][2]string{
		{"sp", "2026-01-01T10:00:00Z"},
		{"s1", "2026-01-01T10:00:00Z"},
	})
	viewingsAnswer(t, h, v1, "s1", `{"count":0,"days":[],"episodes":{},"episodes_all_accounts":{"sp":1}}`)

	viewAt(t, dsn, "v1", [][2]string{{"e1", "2026-03-01T10:00:00Z"}})
	viewAt(t, dsn, "v2", [][2]string{
		{"e1", "2026-01-02T10:00:00Z"},
		{"e3", "2026-01-03T10:00:00Z"},
		{"e3", "2026-01-04T10:00:00Z"},
		{"e3", "2026-01-05T10:00:00Z"},
		{"e3", "2026-01-06T10:00:00Z"},
	})
	mine := `"episodes":{"e1":{"count":1,"days":["2026-03-01"]}}`
	// Six viewings of e1, e2 and e3.
	viewingsAnswer(t, h, v1, "s1", `{"count":0,"days":[],`+mine+
		`,"all_accounts":2,"episodes_all_accounts":{"e1":2,"e3":4,"sp":1}}`)
	// A cap of 12 leaves e3 out: two viewings of e1 and e2.
	viewingsAnswer(t, h, bearerWith(t, is, "v1", 12), "s1", `{"count":0,"days":[],`+mine+
		`,"all_accounts":1,"episodes_all_accounts":{"e1":2,"sp":1}}`)
}

// 6.C29: a show's number is rounded as most watched here rounds it, to one
// decimal and a half up, and one that rounds to nothing is 0, not left out.
func Test6C29AShowsNumberIsRoundedAsTheSortsIs(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	length := new(atomic.Int32)
	h := filesRouter(t, is, showOf(t, func() string {
		var eps []string
		for n := 1; n <= int(length.Load()); n++ {
			eps = append(eps, episodeAdded(n, "2025-01-01T00:00:00Z"))
		}
		return strings.Join(eps, ",")
	}).URL, st)
	viewAt(t, dsn, "v2", [][2]string{{"e1", "2026-01-01T10:00:00Z"}})
	for episodes, want := range map[int32]string{
		3:  "0.3", // 0.333
		4:  "0.3", // 0.25
		20: "0.1", // 0.05
		21: "0",   // 0.048
	} {
		length.Store(episodes)
		viewingsAnswer(t, h, bearerWith(t, is, "v1", nil), "s1",
			`{"count":0,"days":[],"episodes":{},"all_accounts":`+want+`,"episodes_all_accounts":{"e1":1}}`)
	}
}
