package http

import (
	"context"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// 16.C32: the watch history's most watched, of the account's viewings alone:
// each title once, by how often it was watched in a period. A movie counts its
// viewings; a show is one entry, its number its episodes' viewings divided by
// its number of episodes, the specials left out of both, to one decimal. That
// number is 5.C23's, so it is katalog-api that works it out: chino-api sends it
// the period's viewings (katalog.ListMostWatched), and katalog-api ranks, and
// leaves out what the viewer may not see. With each title's last viewing sent
// too, katalog-api says a show's and how many titles were watched, so a page
// asks only for the titles it shows. A katalog-api from before that says
// neither: then the whole ranking is read, and each show's episode list.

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

	// episodesTTL is how long a show's episode list is kept, so that the pages
	// of a list, and requests close together, do not ask for it again, and
	// maxShowsKept how many lists are kept.
	episodesTTL  = time.Minute
	maxShowsKept = 5000
)

// historyNow is the time the periods are counted from; a test sets it.
var historyNow = time.Now

// episodeLists keeps the shows' episode lists for episodesTTL, each under the
// limits it was answered for: a viewer is never given the list of another cap
// or other libraries.
type episodeLists struct {
	mu   sync.Mutex
	kept map[string]episodeList
}

type episodeList struct {
	episodes []katalog.Item
	until    time.Time
}

// of is the episodes of the show as the viewer of ctx is served them; nil
// where it is served no such show.
func (l *episodeLists) of(ctx context.Context, kc *katalog.Client, bearer, show string) ([]katalog.Item, error) {
	key, now := auth.LimitsFromContext(ctx).Key()+"|"+show, time.Now()
	l.mu.Lock()
	kept, ok := l.kept[key]
	l.mu.Unlock()
	if ok && now.Before(kept.until) {
		return kept.episodes, nil
	}
	episodes, err := kc.ListSeriesEpisodes(ctx, bearer, show)
	if err != nil || episodes == nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.kept == nil || len(l.kept) >= maxShowsKept {
		l.kept = map[string]episodeList{}
	}
	l.kept[key] = episodeList{episodes: episodes, until: now.Add(episodesTTL)}
	return episodes, nil
}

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
	year := historyNow().In(loc).Year()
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
	lists := &episodeLists{}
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

		// How far down the list the page reaches: no kind needs more titles.
		need := limit + min(offset, math.MaxInt-limit)
		ranking := katalog.Ranking{Viewings: counts, ViewedAt: last}
		var movies, shows []mostWatchedRow
		var movieCount, showCount int
		if len(counts) > 0 {
			// Asked for shows alone too: behind an older katalog-api a viewing
			// that is a movie's needs no episode list.
			n := need
			if kind == historyShows {
				n = 0
			}
			movies, movieCount, err = rankedMovies(r.Context(), kc, bearerFrom(r), ranking, n, loc)
		}
		if err == nil && kind != historyMovies {
			shows, showCount, err = rankedShows(r.Context(), kc, lists, bearerFrom(r), ranking, movies, need, loc)
		}
		if kind == historyShows {
			movies, movieCount = nil, 0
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
		count := movieCount + showCount
		rows = rows[min(offset, len(rows)):]
		rows = rows[:min(limit, len(rows))]
		writeJSON(w, http.StatusOK, map[string]any{"count": count, "items": rows})
	}
}

// rankedMovies is the movies among the viewed titles, in katalog-api's order,
// and how many there are. Its ranking holds every movie the viewer may see, the
// watched ones first, so the first one without a viewing ends them. Where it
// says how many were watched, the first need of them are enough; behind an
// older katalog-api they are all read.
func rankedMovies(ctx context.Context, kc *katalog.Client, bearer string, ranking katalog.Ranking,
	need int, loc *time.Location) ([]mostWatchedRow, int, error) {
	var out []mostWatchedRow
	for offset := 0; ; {
		page, err := kc.ListMostWatched(ctx, bearer, "movies", "", rankingPage, offset, nil, ranking)
		if err != nil {
			return nil, 0, err
		}
		count := func() int {
			if page.Watched != nil {
				return *page.Watched
			}
			return len(out)
		}
		for _, it := range page.Items {
			at, watched := ranking.ViewedAt[it.ID]
			if !watched {
				return out, count(), nil
			}
			out = append(out, mostWatchedRow{Item: it, LastWatchedAt: at.In(loc).Format(time.RFC3339)})
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total ||
			page.Watched != nil && len(out) >= min(need, *page.Watched) {
			return out, count(), nil
		}
	}
}

// rankedShows is the shows of the viewed episodes, in katalog-api's order, and
// how many there are. Where katalog-api says each one's last viewing and how
// many were watched, the first need of them are enough, and the watched ones
// come first. Behind an older one, which episodes are a show's, and which of
// them are specials, its episode list says, and lists are asked only while a
// viewing is left that no movie and no show before has. Its ranking holds every
// show the viewer may see, those with a viewed episode that is no special
// first. A show whose list holds none is skipped: with a number above 0 its
// episodes changed since it was ranked. showsAtOnce of the number 0 in a row
// are those never watched, and end it.
func rankedShows(ctx context.Context, kc *katalog.Client, lists *episodeLists, bearer string,
	ranking katalog.Ranking, movies []mostWatchedRow, need int,
	loc *time.Location) ([]mostWatchedRow, int, error) {
	last := ranking.ViewedAt
	left := maps.Clone(ranking.Viewings)
	for _, m := range movies {
		delete(left, m.ID)
	}
	var out []mostWatchedRow
	unwatched := 0
	for offset := 0; len(left) > 0; {
		page, err := kc.ListMostWatched(ctx, bearer, "series", "", rankingPage, offset, nil, ranking)
		if err != nil {
			return nil, 0, err
		}
		if page.Watched != nil {
			for _, show := range page.Items {
				if show.LastViewedAt == nil {
					return out, *page.Watched, nil
				}
				out = append(out, mostWatchedRow{Item: show, LastWatchedAt: show.LastViewedAt.In(loc).Format(time.RFC3339)})
			}
			offset += len(page.Items)
			if len(page.Items) == 0 || offset >= page.Total || len(out) >= min(need, *page.Watched) {
				return out, *page.Watched, nil
			}
			continue
		}
		for batch := range slices.Chunk(page.Items, showsAtOnce) {
			if len(left) == 0 {
				return out, len(out), nil
			}
			episodes := make([][]katalog.Item, len(batch))
			failed := make([]error, len(batch))
			var wg sync.WaitGroup
			for i, show := range batch {
				wg.Add(1)
				go func() {
					defer wg.Done()
					episodes[i], failed[i] = lists.of(ctx, kc, bearer, show.ID)
				}()
			}
			wg.Wait()
			for i, show := range batch {
				if failed[i] != nil {
					return nil, 0, failed[i]
				}
				var newest time.Time
				for _, e := range episodes[i] {
					delete(left, e.ID)
					if e.SeasonNumber != nil && *e.SeasonNumber == 0 {
						continue
					}
					if at, ok := last[e.ID]; ok && at.After(newest) {
						newest = at
					}
				}
				switch {
				case !newest.IsZero():
					unwatched = 0
					out = append(out, mostWatchedRow{Item: show, LastWatchedAt: newest.In(loc).Format(time.RFC3339)})
				case show.TimesWatched == nil || *show.TimesWatched == 0:
					if unwatched++; unwatched >= showsAtOnce {
						return out, len(out), nil
					}
				}
			}
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total {
			break
		}
	}
	return out, len(out), nil
}

// mergeRanked is the movies and the shows, each already in order, as one list:
// the higher number first, and of equal numbers the earlier title, compared as
// the catalog's database collates titles (by letters before accents and case),
// not by their bytes. It is never nil.
func mergeRanked(movies, shows []mostWatchedRow) []mostWatchedRow {
	out := make([]mostWatchedRow, 0, len(movies)+len(shows))
	titles := collate.New(language.Und) // not safe to share between requests
	for len(movies) > 0 && len(shows) > 0 {
		if rankedBefore(titles, shows[0], movies[0]) {
			out, shows = append(out, shows[0]), shows[1:]
		} else {
			out, movies = append(out, movies[0]), movies[1:]
		}
	}
	return append(append(out, movies...), shows...)
}

func rankedBefore(titles *collate.Collator, a, b mostWatchedRow) bool {
	number := func(r mostWatchedRow) float64 {
		if r.TimesWatched == nil {
			return 0
		}
		return *r.TimesWatched
	}
	title := func(r mostWatchedRow) string {
		if r.SortTitle != "" {
			return r.SortTitle
		}
		return r.Title
	}
	if x, y := number(a), number(b); x != y {
		return x > y
	}
	return titles.CompareString(title(a), title(b)) < 0
}
