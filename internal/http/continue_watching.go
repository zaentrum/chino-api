package http

import (
	"net/http"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// continueWatchingItem extends a katalog.Item with the user's saved
// position so the client can render a progress bar without a follow-up
// /progress fetch. For episode items, SeriesTitle carries the parent
// series' title so the chino-web Continue Watching row can show
// "How I Met Your Mother — S01E05 — Okay Awesome" without a second
// client fetch.
//
// UpNext is true when this row was substituted for a *finished* episode
// (we replaced the just-finished item with the series' next episode).
// The web layer renders these without a progress bar — they're a fresh
// continuation, not a half-watched item.
type continueWatchingItem struct {
	katalog.Item
	PositionSec int    `json:"position_sec"`
	DurationSec int    `json:"duration_sec"`
	SeriesTitle string `json:"series_title,omitempty"`
	UpNext      bool   `json:"up_next,omitempty"`
}

// continueWatching returns the most recently watched items for the
// current user. Resolves each progress row's metadata via the katalog
// HTTP client in parallel — capped via a small worker pool so we don't
// fan out unbounded.
//
// Handling of finished rows (store.Finished: the position in the title's
// last 5 % or 2 minutes; or marked watched):
//   - Movie: dropped (user already finished it; no continuation).
//   - Episode: replaced with the next episode in the parent series, with
//     that one's own resume point where it has one (a card like any in
//     progress), else position 0 and no progress bar (UpNext=true):
//     clicking plays it from the start. If the just-finished episode was
//     the last of the series, the row is dropped.
//
// The episodes of one file that holds several (a double-length finale
// listed as two) have a row each, the same position, and are one card: an
// unfinished one the holder's, a finished one the episode after the file's
// last.
//
// A limited viewer's cards come of the newest rows whose titles its limits
// allow (pageOf), not of those among the newest rows.
func continueWatching(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		bearer := bearerFrom(r)

		const newest = 40
		var rows []store.ProgressRow
		if auth.LimitsFromContext(r.Context()).Limited() {
			var good bool
			rows, good = pageOf(w, r, gate{kc: kc}, 0, newest,
				func(after store.Place) ([]store.ProgressRow, error) {
					return st.ContinueWatchingStep(r.Context(), userID, after)
				},
				func(p store.ProgressRow) store.Place { return store.Place{At: p.UpdatedAt, ItemID: p.ItemID} })
			if !good {
				return
			}
		} else {
			var err error
			if rows, err = st.ListContinueWatching(r.Context(), userID, newest); err != nil {
				storeFailed(w, r, err)
				return
			}
		}

		// Resolve each row in parallel. For finished episodes we also
		// fetch the series' episode list to substitute the next one;
		// that's an extra katalog round trip but only fires for rows
		// flagged Finished.
		out := make([]continueWatchingItem, len(rows))
		ok := make([]bool, len(rows))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 6)
		for i, row := range rows {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, p store.ProgressRow) {
				defer wg.Done()
				defer func() { <-sem }()
				item, err := kc.GetItem(r.Context(), bearer, p.ItemID)
				if err != nil || item == nil {
					return
				}
				entry, keep := buildCWEntry(r, kc, st, userID, bearer, item, p)
				if !keep {
					return
				}
				out[i] = entry
				ok[i] = true
			}(i, row)
		}
		wg.Wait()

		// Compact in-place, preserving order.
		compact := out[:0]
		seen := map[string]bool{}
		for i, valid := range ok {
			if !valid {
				continue
			}
			// Dedup by item id — a "just-finished ep5 → ep6" substitution
			// could collide with an actual in-progress ep6 row from
			// another series we haven't started, or with an older
			// finished ep4 → ep5 if the user keeps re-watching the
			// pilot. Keep the first (most recent). An episode another's
			// file covers is that file's card: by its holder's id.
			id := out[i].Item.ID
			if out[i].Item.CoveredBy != "" {
				id = out[i].Item.CoveredBy
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			compact = append(compact, out[i])
			if len(compact) >= 20 {
				break
			}
		}

		// Stamp WatchedAt on the surfaced items so the MediaCard shows
		// the badge consistently (including the substituted next-episode
		// cards, which may themselves already be watched if the user is
		// jumping around).
		stampWatched(r.Context(), st, userID, cwItems(compact))

		writeJSON(w, http.StatusOK, map[string]any{"items": compact})
	}
}

// buildCWEntry produces a continueWatchingItem for one progress row.
// Returns keep=false when the row should be dropped (finished movie, or
// finished episode with no follow-up).
func buildCWEntry(r *http.Request, kc *katalog.Client, st *store.Store, userID, bearer string, item *katalog.Item, p store.ProgressRow) (continueWatchingItem, bool) {
	if !p.Finished {
		// The card of an episode another's file covers is the file's, its
		// holder's: the file starts there and its numbers run to the
		// holder's episodeEnd. Each episode of the file has this position.
		card := *item
		if item.CoveredBy != "" {
			if holder, herr := kc.GetItem(r.Context(), bearer, item.CoveredBy); herr == nil && holder != nil {
				card = *holder
			}
		}
		entry := continueWatchingItem{
			Item:        card,
			PositionSec: p.PositionSec,
			DurationSec: p.DurationSec,
		}
		if card.Type == "episode" && card.ParentID != "" {
			if parent, perr := kc.GetItem(r.Context(), bearer, card.ParentID); perr == nil && parent != nil {
				entry.SeriesTitle = parent.Title
			}
		}
		return entry, true
	}

	// Finished. Movies → drop; only episodes get a continuation card.
	if item.Type != "episode" || item.ParentID == "" {
		return continueWatchingItem{}, false
	}
	eps, err := kc.ListSeriesEpisodes(r.Context(), bearer, item.ParentID)
	if err != nil || len(eps) == 0 {
		return continueWatchingItem{}, false
	}
	at := -1
	for i, e := range eps {
		if e.ID == item.ID {
			at = i
			break
		}
	}
	if at < 0 {
		// Just-watched ep wasn't found in the series listing: no
		// continuation card.
		return continueWatchingItem{}, false
	}
	// The next is after the file just watched: after its last episode,
	// when it holds several, so none of them is the next.
	f := filesOf(eps)
	nextIdx := fileEnd(eps, f, at) + 1
	if nextIdx >= len(eps) {
		// It was the last episode (or file) of the series: no card.
		return continueWatchingItem{}, false
	}
	// Walk forward to the first UNWATCHED episode after the finished
	// one. Without this, a user who's already binged the whole series
	// once gets that finished episode's immediate next neighbour back
	// on the Next Up rail — even though they finished THAT too. So we
	// skip ahead until we find something genuinely fresh. File by file:
	// a file one of whose episodes is watched was watched.
	candidateIDs := make([]string, 0, len(eps)-nextIdx)
	for j := nextIdx; j < len(eps); j++ {
		candidateIDs = append(candidateIDs, eps[j].ID)
	}
	watched, _ := st.WatchedAtBatch(r.Context(), userID, candidateIDs)
	for nextIdx < len(eps) {
		end := fileEnd(eps, f, nextIdx)
		if !watchedFile(eps, f, nextIdx, end, watched) {
			break
		}
		nextIdx = end + 1
	}
	if nextIdx >= len(eps) {
		// Series fully watched — no card to surface.
		return continueWatchingItem{}, false
	}
	next := eps[nextIdx]
	entry := continueWatchingItem{
		Item:        next,
		PositionSec: 0,
		DurationSec: 0,
		UpNext:      true,
	}
	// The next episode's own resume point takes over where it has one, by
	// the same rule (GetResume): the viewer was in the middle of it.
	if res, err := st.GetResume(r.Context(), userID, next.ID); err == nil && res.PositionSec > store.MinResumeSec {
		entry.PositionSec, entry.DurationSec, entry.UpNext = res.PositionSec, res.DurationSec, false
	}
	if parent, perr := kc.GetItem(r.Context(), bearer, item.ParentID); perr == nil && parent != nil {
		entry.SeriesTitle = parent.Title
	}
	return entry, true
}

// watchedFile reports whether the file eps[i] plays was watched: one of its
// episodes from i to end (fileEnd) is. One play watches each episode of a
// file, and one watched before its file was known to hold several stands
// for the file.
func watchedFile(eps []katalog.Item, f files, i, end int, watched map[string]time.Time) bool {
	h := f.holder(eps[i].ID)
	for j := i; j <= end; j++ {
		if _, ok := watched[eps[j].ID]; ok && f.holder(eps[j].ID) == h {
			return true
		}
	}
	return false
}

// cwItems returns pointers to the Item field of each entry so
// stampWatched can mutate them in place.
func cwItems(items []continueWatchingItem) []*katalog.Item {
	out := make([]*katalog.Item, len(items))
	for i := range items {
		out[i] = &items[i].Item
	}
	return out
}
