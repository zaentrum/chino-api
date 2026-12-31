package http

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
	"github.com/zaentrum/chino-api/internal/wrongcounts"
)

// "This is the wrong movie" (6.C32): a person says of a movie, a series or an
// episode that it is another one, and takes it back. Who says it is kept here
// and told nobody: not katalog-manager, which gets a number (wrongcounts), not
// an admin, and no log line, which names the person or the title at most.

// The states of a person's word, by the match the title has now.
const (
	wrongReported  = katalog.WrongState("reported")
	wrongCorrected = katalog.WrongState("corrected")
	wrongChecked   = katalog.WrongState("checked")
)

var (
	wrongOff = codeAnswer{Error: "wrong_title_off",
		Detail: "this platform takes no word that a title is the wrong one (features.wrongTitle)"}
	personOnly = codeAnswer{Error: "person_only",
		Detail: "a person says that a title is the wrong one: neither an addon nor a service"}
)

// wrongTitles is what the routes need; on is whether words are taken now.
type wrongTitles struct {
	st        *store.Store
	kc        *katalog.Client
	addonRole string
	on        func() bool
}

// newWrongTitles is on (features.wrongTitle) where the account keeps something,
// the catalog takes the numbers and katalog-api says which match a title has.
func newWrongTitles(cfg config.Config, st *store.Store, catalog *katalog.Client, sender *wrongcounts.Sender) wrongTitles {
	role := cfg.AddonRole
	if role == "" {
		role = config.DefaultAddonRole
	}
	return wrongTitles{st: st, addonRole: role, on: func() bool {
		// Both are asked, so that both are known by the next time.
		takes, says := sender.Takes(), catalog.SaysMatch()
		return st != nil && cfg.OIDCEnabled && takes && says
	}}
}

// person is the account of a person's request, answered otherwise: 401 without
// one, 403 for an addon and for a client that signs in as itself.
func (t wrongTitles) person(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID, _ := auth.SubjectFromContext(r.Context())
	if userID == "" {
		http.Error(w, "no subject", http.StatusUnauthorized)
		return "", false
	}
	if !auth.IsPerson(r.Context(), t.addonRole) {
		writeJSON(w, http.StatusForbidden, personOnly)
		return "", false
	}
	return userID, true
}

// titled is the title of r, asked of katalog-api as the person; answered 404
// where there is none, or none for them, and for a season, an album or a track.
func (t wrongTitles) titled(w http.ResponseWriter, r *http.Request) (*katalog.Item, bool) {
	item, err := t.kc.GetItem(r.Context(), bearerFrom(r), chi.URLParam(r, "id"))
	if err != nil {
		// Not the error, whose text has the title.
		logFailure(r, "katalog-api", "", errors.New("the title could not be read"))
		http.Error(w, errCatalog, http.StatusBadGateway)
		return nil, false
	}
	if item == nil || item.Type != "movie" && item.Type != "series" && item.Type != "episode" {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	return item, true
}

// put handles PUT /api/v1/items/{id}/wrong.
func (t wrongTitles) put(w http.ResponseWriter, r *http.Request) {
	userID, ok := t.person(w, r)
	if !ok {
		return
	}
	if !t.on() {
		writeJSON(w, http.StatusServiceUnavailable, wrongOff)
		return
	}
	item, ok := t.titled(w, r)
	if !ok {
		return
	}
	if item.TitleMatch == nil {
		writeJSON(w, http.StatusServiceUnavailable, wrongOff)
		return
	}
	t.answer(w, r, wrongReported, t.st.SayWrong(r.Context(), userID, item.ID, matchOf(item)))
}

// delete handles DELETE /api/v1/items/{id}/wrong, also while no word is taken.
func (t wrongTitles) delete(w http.ResponseWriter, r *http.Request) {
	userID, ok := t.person(w, r)
	if !ok {
		return
	}
	if t.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, wrongOff)
		return
	}
	item, ok := t.titled(w, r)
	if !ok {
		return
	}
	t.answer(w, r, "", t.st.TakeBackWrong(r.Context(), userID, item.ID))
}

// answer answers r with the state its word has, or with why it was not kept.
func (t wrongTitles) answer(w http.ResponseWriter, r *http.Request, state katalog.WrongState, err error) {
	var often *store.TooManyWrong
	if errors.As(err, &often) {
		seconds := int((often.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeJSON(w, http.StatusTooManyRequests, codeAnswer{Error: "too_many",
			Values: map[string]any{"retryAfterSeconds": seconds},
			Detail: "at most 20 words in 10 minutes"})
		return
	}
	if err != nil {
		storeFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]katalog.WrongState{"state": state})
}

// stamp sets each item's Wrong, what became of the person's word of it, where
// words are taken and katalog-api says the item's match. A read that fails
// leaves it out, as it does the watched mark.
func (t wrongTitles) stamp(ctx context.Context, userID string, items []*katalog.Item) {
	if userID == "" || !t.on() {
		return
	}
	var ids []string
	for _, it := range items {
		if it.TitleMatch != nil {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	words, err := t.st.WrongWords(ctx, userID, ids)
	if err != nil {
		return
	}
	for _, it := range items {
		if it.TitleMatch == nil {
			continue
		}
		state := katalog.WrongState("")
		if word, said := words[it.ID]; said {
			state = wrongState(word, it)
		}
		it.Wrong = &state
	}
}

// wrongState is what became of word, of the title it.
func wrongState(word store.WrongMatch, it *katalog.Item) katalog.WrongState {
	now := matchOf(it)
	switch {
	case word.Of != now.Of || word.Revision != now.Revision:
		return wrongCorrected
	case word.Same(now) || now.At == nil:
		return wrongReported
	case it.TitleMatch.Answered == "corrected":
		return wrongCorrected
	}
	return wrongChecked
}

func matchOf(it *katalog.Item) store.WrongMatch {
	return store.WrongMatch{Of: it.TitleMatch.Of, Revision: it.TitleMatch.Revision, At: it.TitleMatch.At}
}
