package http

import (
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// 6.C27: how many times a title was watched, and when. It is worked out here
// from the account's viewings, so that no app counts.

// titleViewings is the viewings of one movie or episode: how many, and the
// day of each (YYYY-MM-DD in the viewer's zone), newest first, a day once for
// each viewing of it.
type titleViewings struct {
	Count int      `json:"count"`
	Days  []string `json:"days"`
}

// seriesViewings is titleViewings of a show, whose count and days are those
// of its full run-throughs, with the viewings of each of its episodes that
// has any, by the episode's id.
type seriesViewings struct {
	titleViewings
	Episodes map[string]titleViewings `json:"episodes"`
}

// daysOf is times, in any order, as titleViewings in loc.
func daysOf(times []time.Time, loc *time.Location) titleViewings {
	sorted := slices.Clone(times)
	slices.SortFunc(sorted, func(a, b time.Time) int { return b.Compare(a) })
	out := titleViewings{Count: len(sorted), Days: make([]string, len(sorted))}
	for i, at := range sorted {
		out.Days[i] = at.In(loc).Format("2006-01-02")
	}
	return out
}

// runThroughs is when each full run-through of eps was completed, run 1 first.
// times holds each episode's viewings, oldest first. Specials are left out.
//
// Run k is complete once every episode that existed by then has k viewings,
// and its time is the latest of those k-th viewings. An episode added to the
// catalog or released after a run was completed does not undo it: it is asked
// of the run only if it had k viewings by then. Added after is the instant
// katalog-api says the episode was added at (AddedAt) being later than the
// run's, no day and no zone in it. Released after is by the year alone, all
// katalog-api says of a release: a year later than the run's time has in loc.
// An episode without the date, or without the year, is not held to be later
// by it.
//
// The date of adding excuses an episode only where every episode counted in
// the run had itself been added by the run's end. One that was not, a viewing
// of a title before the date the catalog gives it (a day chosen or moved, a
// title taken in again, a date written anew), says the dates do not tell what
// was there, and the year alone decides. A run counts at least one episode.
func runThroughs(eps []katalog.Item, times map[string][]time.Time, loc *time.Location) []time.Time {
	regular := make([]katalog.Item, 0, len(eps))
	for _, e := range eps {
		if !isSpecial(e) {
			regular = append(regular, e)
		}
	}
	var done []time.Time
	for k := 1; ; k++ {
		// The run is completed at one of the k-th viewings: the first at
		// which no episode that existed then is short of k.
		var ends []time.Time
		for _, e := range regular {
			if t := times[e.ID]; len(t) >= k {
				ends = append(ends, t[k-1])
			}
		}
		slices.SortFunc(ends, time.Time.Compare)
		// complete reports whether run k is complete at end, with the date of
		// adding excusing episodes (byAdded) or the year alone.
		complete := func(end time.Time, byAdded bool) bool {
			year, counted := end.In(loc).Year(), 0
			for _, e := range regular {
				t := times[e.ID]
				watched := len(t) >= k && !t[k-1].After(end)
				added := byAdded && e.AddedAt.After(end)
				switch {
				case watched && added:
					return false // the dates cannot be relied on
				case watched:
					counted++
				case added || (e.Year != nil && *e.Year > year):
					// not there or not out yet
				default:
					return false
				}
			}
			return counted > 0
		}
		i := slices.IndexFunc(ends, func(end time.Time) bool {
			return complete(end, true) || complete(end, false)
		})
		if i < 0 {
			return done
		}
		done = append(done, ends[i])
	}
}

// getTitleViewings answers GET /me/items/{id}/viewings?tz=: titleViewings of
// a movie or an episode, seriesViewings of a series. The episodes are those
// katalog-api lists for this viewer, so one its limits leave out is neither
// listed nor asked of a run. 404 for a title katalog-api serves the viewer
// none of, 502 where it fails: never a count of some.
func getTitleViewings(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		loc, good := historyZone(w, r)
		if !good {
			return
		}
		id, bearer := chi.URLParam(r, "id"), bearerFrom(r)
		item, err := kc.GetItem(r.Context(), bearer, id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if item == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var eps []katalog.Item
		ids := []string{id}
		if item.Type == kindSeries {
			if eps, err = kc.ListSeriesEpisodes(r.Context(), bearer, id); err != nil {
				catalogFailed(w, r, err)
				return
			}
			if eps == nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			ids = make([]string, len(eps))
			for i, e := range eps {
				ids[i] = e.ID
			}
		}
		rows, err := st.ViewingsOf(r.Context(), userID, ids)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		times := map[string][]time.Time{} // oldest first, as rows are
		for _, v := range rows {
			times[v.ItemID] = append(times[v.ItemID], v.WatchedAt)
		}
		if item.Type != kindSeries {
			writeJSON(w, http.StatusOK, daysOf(times[id], loc))
			return
		}
		out := seriesViewings{
			titleViewings: daysOf(runThroughs(eps, times, loc), loc),
			Episodes:      map[string]titleViewings{},
		}
		for episode, t := range times {
			out.Episodes[episode] = daysOf(t, loc)
		}
		writeJSON(w, http.StatusOK, out)
	}
}
