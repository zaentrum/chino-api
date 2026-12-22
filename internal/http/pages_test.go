package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// The lists chino-api keeps are cut for a limited viewer among the titles its
// limits allow: a page is full while there are such titles, however many
// others the viewer watched or liked since, and offset counts none of those.
// So for the libraries, the cap and both; without limits a list is one read of
// the newest rows and no question of katalog-api, as before.
func TestALimitedViewersPagesHoldNoGaps(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limited := q.Has("max_rating") || q.Has("libraries")
		heldToLibraries(w, r)
		may := func(id string) bool { return !limited || strings.HasPrefix(id, "own-") }
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/visible" {
			ids := []string{}
			for _, id := range strings.Split(q.Get("ids"), ",") {
				if may(id) {
					ids = append(ids, id)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": ids})
			return
		}
		id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		if !may(id) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "type": "movie", "title": "Title " + id})
	})
	router := func() http.Handler { // each with nothing kept of katalog-api's answers
		h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
			KatalogBaseURL: kat.URL, StreamSigningKey: signingKey}, st, eventsse.NewBroker())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	// 540 titles, three of each minute, the newest first: the viewer's own are
	// a few around the end of a step of the read and the 90 oldest.
	var ids, own []string
	for n := range 540 {
		id := fmt.Sprintf("other-%03d", n)
		if n == 7 || n >= 199 && n <= 201 || n >= 450 {
			id = fmt.Sprintf("own-%03d", n)
		}
		ids = append(ids, id)
	}
	for minute := range slices.Chunk(ids, 3) {
		same := slices.Clone(minute)
		slices.Sort(same)
		slices.Reverse(same)
		for _, id := range same {
			if strings.HasPrefix(id, "own-") {
				own = append(own, id)
			}
		}
	}
	const rows = ` FROM unnest($1::text[]) WITH ORDINALITY AS u(id, n)`
	const at = `, timestamp '2026-01-01' - ((n - 1) / 3) * interval '1 minute'`
	sqlIn(t, dsn, `INSERT INTO playback_progress (user_id, item_id, position_sec, duration_sec, updated_at) SELECT 'watching', id, 600, 6000`+at+rows, ids)
	sqlIn(t, dsn, `INSERT INTO watched_history (user_id, item_id, watched_at) SELECT 'watched', id`+at+rows, ids)
	sqlIn(t, dsn, `INSERT INTO likes (user_id, item_id, liked_at) SELECT 'watched', id`+at+rows, ids)

	listed := func(h http.Handler, path string, header http.Header) []string {
		t.Helper()
		w := do(h, "GET", path, header)
		var body struct {
			Items []json.RawMessage `json:"items"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		out := []string{}
		for _, raw := range body.Items {
			var id string
			if json.Unmarshal(raw, &id) != nil {
				var item struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(raw, &item)
				id = item.ID
			}
			out = append(out, id)
		}
		return out
	}
	questions := func() (n int) {
		for _, r := range kat.take() {
			if strings.Contains(r, "/api/v1/visible?") {
				n++
			}
		}
		return n
	}

	asks := []struct {
		user, path string
		want       []string
		steps      int // read, each a question of katalog-api
		all        int // the rows of the page without limits
	}{
		{"watching", "/api/v1/me/continue-watching", own[:20], 3, 20},
		{"watched", "/api/v1/me/watched", own[:60], 3, 60},
		{"watched", "/api/v1/me/watched?limit=1", own[:1], 1, 1},
		{"watched", "/api/v1/me/watched?limit=4", own[:4], 2, 4},
		{"watched", "/api/v1/me/watched?offset=60", own[60:], 3, 60},
		{"watched", "/api/v1/me/watched?limit=2&offset=3", own[3:5], 3, 2},
		{"watched", "/api/v1/me/watched?limit=1&offset=93", own[93:], 3, 1},
		{"watched", "/api/v1/me/watched?limit=1&offset=94", own[94:], 3, 1},
		{"watched", "/api/v1/me/likes", own, 3, 200},
	}
	for name, claims := range map[string]map[string]any{
		"some libraries": {auth.LibrariesClaim: []string{"kids"}},
		"a cap":          {auth.MaxRatingClaim: 12},
		"both":           {auth.LibrariesClaim: []string{"kids"}, auth.MaxRatingClaim: 12},
	} {
		for _, ask := range asks {
			questions()
			got := listed(router(), ask.path, http.Header{"Authorization": {"Bearer " + is.tokenWith(t, ask.user, "chino", claims)}})
			if !slices.Equal(got, ask.want) {
				t.Errorf("%s, %s:\n got %d %v\nwant %d %v", name, ask.path, len(got), got, len(ask.want), ask.want)
			}
			if n := questions(); n != ask.steps {
				t.Errorf("%s, %s: %d questions of what the viewer may be served, want %d", name, ask.path, n, ask.steps)
			}
		}
	}
	for _, ask := range asks {
		questions()
		got := listed(router(), ask.path, bearerWith(t, is, ask.user, nil))
		if len(got) != ask.all {
			t.Errorf("without limits, %s: %d titles, want %d", ask.path, len(got), ask.all)
		}
		if n := questions(); n != 0 {
			t.Errorf("without limits, %s: %d questions of what the viewer may be served", ask.path, n)
		}
	}
}
