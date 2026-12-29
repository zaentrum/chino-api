package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Against Postgres (CHINO_API_TEST_DATABASE_URL), #99: a list's number is the
// number of titles it shows. Of three titles one is gone from the catalog: the
// number is 2, and so are the counts by kind together. The row of the gone one
// stays. A catalog that cannot be asked leaves the number of the rows.
func Test99AListsNumberLeavesOutATitleThatIsGone(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	var down atomic.Bool
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/items/")
		typ := map[string]string{"film": "movie", "show": "series"}[id]
		switch {
		case down.Load():
			http.Error(w, "the catalog is down", http.StatusInternalServerError)
		case typ == "":
			http.NotFound(w, r)
		default:
			_, _ = io.WriteString(w, `{"id":"`+id+`","type":"`+typ+`","title":"`+id+`"}`)
		}
	}))
	t.Cleanup(catalog.Close)

	ctx := context.Background()
	def, err := st.EnsureDefaultList(ctx, "viewer-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"film", "show", "left"} {
		if err := st.AddWatchlistItem(ctx, "viewer-1", def, id); err != nil {
			t.Fatal(err)
		}
	}
	bearer := bearerWith(t, is, "viewer-1", nil)
	get := func(h http.Handler, query, want string) {
		t.Helper()
		w := do(h, http.MethodGet, "/api/v1/me/watchlists"+query, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("the lists%s: %d %q", query, w.Code, w.Body)
		}
		if got := countsOfLists(t, w.Body.Bytes()); got != want {
			t.Errorf("the lists%s: %q, want %q", query, got, want)
		}
	}

	h := filesRouter(t, is, catalog.URL, st)
	get(h, "", "Watchlist 2")
	get(h, "?include=counts", "Watchlist 2 movie 1 series 1")

	if ids, err := st.GetWatchlistItems(ctx, def); err != nil || len(ids) != 3 {
		t.Errorf("the rows of the list: %v %v, want all three", ids, err)
	}

	// A router of its own has kept nothing of what the catalog said.
	down.Store(true)
	get(filesRouter(t, is, catalog.URL, st), "", "Watchlist 3")
}
