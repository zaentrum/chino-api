package http

import (
	"context"
	"net/http"

	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// 6.C28: the watched mark of a show is its episodes' too.

// marking is what a watched mark, or its taking off, is written for: a show
// and the episodes of it the viewer may see, or else the items of one file.
type marking struct {
	show string // "" for a title that is no show
	ids  []string
}

// markingOf is the marking of the title id. Unlike fileOf alone it is never a
// guess that could leave a show marked without its episodes: where katalog-api
// does not say what the title is, only one that was played (no show is) is
// written for itself, as a player's mark must not be lost; for any other, and
// for a show whose episodes it does not list, the answer is 502 and nothing is
// written. It is false once it has answered.
func markingOf(w http.ResponseWriter, r *http.Request, st *store.Store, kc *katalog.Client, userID, id string) (marking, bool) {
	// Nothing to write without a database; a cast session's title is one of
	// a file, and its TV has no sign-in to ask with.
	if st == nil || castFrom(r.Context()) != nil {
		return marking{ids: fileOf(r, st, kc, userID, id)}, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), fileAskTimeout)
	defer cancel()
	kinds, err := kc.Kinds(ctx, bearerFrom(r), []string{id})
	kind, said := kinds[id]
	if !said {
		played, perr := st.Played(r.Context(), userID, id)
		if perr != nil {
			storeFailed(w, r, perr)
			return marking{}, false
		}
		if !played {
			catalogFailed(w, r, err)
			return marking{}, false
		}
		logFailure(r, "katalog-api", "the kind of a played title, written for the title alone", err)
		return marking{ids: []string{id}}, true
	}
	if kind != kindSeries {
		return marking{ids: fileOf(r, st, kc, userID, id)}, true
	}
	// The episodes katalog-api lists for this viewer, all of them in one
	// answer: one its limits leave out is not marked.
	eps, err := kc.ListSeriesEpisodes(r.Context(), bearerFrom(r), id)
	if err != nil {
		catalogFailed(w, r, err)
		return marking{}, false
	}
	if eps == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return marking{}, false
	}
	return marking{show: id, ids: episodeIDs(eps)}, true
}
