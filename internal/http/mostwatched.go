package http

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// 5.C23: the sorts most watched by me and most watched here of GET
// /api/v1/items. The viewings are counted here, of the account or of all
// accounts, and katalog-api ranks, filters and pages by them
// (katalog.ListMostWatched), so that no app counts.
const (
	sortWatchedByMe = "watched_by_me"
	sortWatchedHere = "watched_here"
)

// listMostWatched answers a list of movies or series (kind) in the order of
// sort, one of the two above, as listItems answers any list, each item with
// times_watched. It is false, having answered nothing, where katalog-api is
// from before these sorts: the list is then in title order, as for any sort
// it does not know, and says no number.
//
// With unwatched, the titles the account marked watched are left out by
// katalog-api itself, so that a page is of the titles left, however many of
// the most watched are marked, and offset counts in these.
func listMostWatched(w http.ResponseWriter, r *http.Request, st *store.Store, kc *katalog.Client,
	sort, userID, kind string, limit, offset int, filters url.Values, unwatched bool) bool {
	ranking, err := rankingOf(r.Context(), st, sort, userID, unwatched)
	if err != nil {
		storeFailed(w, r, err)
		return true
	}
	page, err := kc.ListMostWatched(r.Context(), bearerFrom(r), kind, r.URL.Query().Get("q"),
		limit, offset, filters, ranking)
	switch {
	case errors.Is(err, katalog.ErrNoMostWatched):
		return false
	case err != nil:
		catalogFailedCode(w, r, err)
		return true
	}
	stampWatchedSlice(r.Context(), st, userID, page.Items)
	answer := map[string]any{"product": "chino", "items": page.Items, "source": "katalog"}
	if !unwatched { // as for every list: no total beside unwatched
		answer["total"] = page.Total
	}
	writeJSON(w, http.StatusOK, answer)
	return true
}

// rankingOf is the viewings sort ranks by, and with unwatched the titles
// userID marked watched.
func rankingOf(ctx context.Context, st *store.Store, sort, userID string, unwatched bool) (katalog.Ranking, error) {
	var (
		out katalog.Ranking
		err error
	)
	if sort == sortWatchedHere {
		out.Viewings, err = st.ViewingCountsOfAll(ctx)
	} else {
		out.Viewings, err = st.ViewingCounts(ctx, userID)
	}
	if err != nil || !unwatched {
		return out, err
	}
	marked, err := st.WatchedIDs(ctx, userID)
	if err != nil {
		return out, err
	}
	out.Exclude = slices.Sorted(maps.Keys(marked))
	return out, nil
}
