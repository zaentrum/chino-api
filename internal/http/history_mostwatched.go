package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// 16.C32: the watch history's most watched, of the account's viewings alone:
// each title once, by how often it was watched in a period. A movie counts its
// viewings; a show is one entry, its number its episodes' viewings divided by
// its number of episodes, the specials left out of both, to one decimal. That
// number is 5.C23's, so it is katalog-api that works it out: chino-api sends it
// the period's viewings (katalog.ListMostWatched), and katalog-api ranks, and
// leaves out what the viewer may not see.

const (
	periodThisYear = "this_year"
	periodLastYear = "last_year"
	periodAllTime  = "all_time"

	errHistoryPeriod = "period is this_year, last_year or all_time"
	errNoRanking     = "this server ranks no watch history"

	// rankingPage is how many titles of a ranking are asked at a time, the
	// most katalog-api gives.
	rankingPage = 200
	// showsAtOnce is how many shows' episodes are asked at a time.
	showsAtOnce = 6
)

// mostWatchedRow is a title of the list: as katalog-api's list gives it, with
// times_watched, the number it is ranked by in the period, and
// last_watched_at, its last viewing in the period, in the viewer's zone.
type mostWatchedRow struct {
	katalog.Item
	LastWatchedAt string `json:"last_watched_at"`
}

// periodViewings is the viewings userID has in period, in loc's years.
func periodViewings(ctx context.Context, st *store.Store, userID, period string, loc *time.Location) ([]store.Viewing, error) {
	if period == periodAllTime {
		return st.AllViewings(ctx, userID)
	}
	year := time.Now().In(loc).Year()
	if period == periodLastYear {
		year--
	}
	from := time.Date(year, time.January, 1, 0, 0, 0, 0, loc)
	return st.ViewingsBetween(ctx, userID, from, from.AddDate(1, 0, 0))
}

// listMostWatchedHistory answers GET /me/viewings/most-watched?period=
// this_year|last_year|all_time&kind=all|movies|shows&tz=&limit=&offset=: the
// titles watched in the period under the choice, the most first and ties by
// title, and count, how many titles that is across all pages. 501 behind a
// katalog-api that ranks nothing (features.history_most_watched is false
// there), 502 where katalog-api fails: never a list of some.
func listMostWatchedHistory(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		kind, good := historyKind(w, r)
		if !good {
			return
		}
		loc, good := historyZone(w, r)
		if !good {
			return
		}
		if !once(w, r, "period", errHistoryPeriod) {
			return
		}
		period := r.URL.Query().Get("period")
		switch period {
		case "":
			period = periodAllTime
		case periodThisYear, periodLastYear, periodAllTime:
		default:
			http.Error(w, errHistoryPeriod, http.StatusBadRequest)
			return
		}
		limit := 60
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 200 {
			limit = n
		}
		offset := 0
		if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n >= 0 {
			offset = n
		}
		viewings, err := periodViewings(r.Context(), st, userID, period, loc)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		counts := map[string]int64{}
		last := map[string]time.Time{}
		for _, v := range viewings { // newest first
			counts[v.ItemID]++
			if _, ok := last[v.ItemID]; !ok {
				last[v.ItemID] = v.WatchedAt
			}
		}

		var movies, shows []mostWatchedRow
		if len(counts) > 0 && kind != historyShows {
			movies, err = rankedMovies(r.Context(), kc, bearerFrom(r), counts, last, loc)
		}
		if err == nil && len(counts) > 0 && kind != historyMovies {
			shows, err = rankedShows(r.Context(), kc, bearerFrom(r), counts, last, loc)
		}
		switch {
		case errors.Is(err, katalog.ErrNoMostWatched):
			http.Error(w, errNoRanking, http.StatusNotImplemented)
			return
		case err != nil:
			logFailure(r, "katalog-api", "the history's most watched", err)
			http.Error(w, errCatalog, http.StatusBadGateway)
			return
		}
		rows := mergeRanked(movies, shows)
		count := len(rows)
		rows = rows[min(offset, count):]
		rows = rows[:min(limit, len(rows))]
		writeJSON(w, http.StatusOK, map[string]any{"count": count, "items": rows})
	}
}

// rankedMovies is the movies among the viewed titles, in katalog-api's order.
// Its ranking holds every movie the viewer may see, the watched ones first, so
// the first one without a viewing ends them.
func rankedMovies(ctx context.Context, kc *katalog.Client, bearer string,
	counts map[string]int64, last map[string]time.Time, loc *time.Location) ([]mostWatchedRow, error) {
	var out []mostWatchedRow
	for offset := 0; ; {
		page, err := kc.ListMostWatched(ctx, bearer, "movies", "", rankingPage, offset, nil,
			katalog.Ranking{Viewings: counts})
		if err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			at, watched := last[it.ID]
			if !watched {
				return out, nil
			}
			out = append(out, mostWatchedRow{Item: it, LastWatchedAt: at.In(loc).Format(time.RFC3339)})
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total {
			return out, nil
		}
	}
}

// rankedShows is the shows of the viewed episodes, in katalog-api's order.
// Which episodes are a show's, and which of them are specials, its episode
// list says. Its ranking holds every show the viewer may see, those with a
// viewed episode that is no special first (also one whose number rounds to 0),
// so the first show without one ends them.
func rankedShows(ctx context.Context, kc *katalog.Client, bearer string,
	counts map[string]int64, last map[string]time.Time, loc *time.Location) ([]mostWatchedRow, error) {
	var out []mostWatchedRow
	for offset := 0; ; {
		page, err := kc.ListMostWatched(ctx, bearer, "series", "", rankingPage, offset, nil,
			katalog.Ranking{Viewings: counts})
		if err != nil {
			return nil, err
		}
		for batch := range slices.Chunk(page.Items, showsAtOnce) {
			episodes := make([][]katalog.Item, len(batch))
			failed := make([]error, len(batch))
			var wg sync.WaitGroup
			for i, show := range batch {
				wg.Add(1)
				go func() {
					defer wg.Done()
					episodes[i], failed[i] = kc.ListSeriesEpisodes(ctx, bearer, show.ID)
					if failed[i] == nil && episodes[i] == nil {
						failed[i] = fmt.Errorf("katalog series %s: ranked, then not served", show.ID)
					}
				}()
			}
			wg.Wait()
			for i, show := range batch {
				if failed[i] != nil {
					return nil, failed[i]
				}
				var newest time.Time
				for _, e := range episodes[i] {
					if e.SeasonNumber != nil && *e.SeasonNumber == 0 {
						continue
					}
					if at, ok := last[e.ID]; ok && at.After(newest) {
						newest = at
					}
				}
				if newest.IsZero() {
					return out, nil
				}
				out = append(out, mostWatchedRow{Item: show, LastWatchedAt: newest.In(loc).Format(time.RFC3339)})
			}
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total {
			return out, nil
		}
	}
}

// mergeRanked is the movies and the shows, each already in order, as one list:
// the higher number first, and of equal numbers the earlier title. It is
// never nil.
func mergeRanked(movies, shows []mostWatchedRow) []mostWatchedRow {
	out := make([]mostWatchedRow, 0, len(movies)+len(shows))
	for len(movies) > 0 && len(shows) > 0 {
		if rankedBefore(shows[0], movies[0]) {
			out, shows = append(out, shows[0]), shows[1:]
		} else {
			out, movies = append(out, movies[0]), movies[1:]
		}
	}
	return append(append(out, movies...), shows...)
}

func rankedBefore(a, b mostWatchedRow) bool {
	number := func(r mostWatchedRow) float64 {
		if r.TimesWatched == nil {
			return 0
		}
		return *r.TimesWatched
	}
	title := func(r mostWatchedRow) string {
		if r.SortTitle != "" {
			return strings.ToLower(r.SortTitle)
		}
		return strings.ToLower(r.Title)
	}
	if x, y := number(a), number(b); x != y {
		return x > y
	}
	return title(a) < title(b)
}
