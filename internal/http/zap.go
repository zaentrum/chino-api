package http

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
)

// chino-stream keeps one small pool of warmed Zap cards for everyone, and a
// limited person is left the ones of it their limits allow: of a small
// library's, or under a low cap, mostly none. The feed is filled up with
// titles of the person's own, picked from the packaged ids chino-stream
// lists, so that it is as long as the one asked for where they have that many.

const (
	// zapFeedMax is the most cards chino-stream's feed answers.
	zapFeedMax = 8
	// zapLooked is how many titles are asked for to fill a feed that has a
	// card, at most: one that a feed leaves out is looked at all the same.
	zapLooked = 4 * zapFeedMax
	// zapLookedMost is how many are asked for at most while the feed has no
	// card at all: a library of mostly short clips has its long titles among
	// them.
	zapLookedMost = 25 * zapFeedMax
	// zapTooShort is the length up to which a title is left out: there is no
	// scene to be dropped into.
	zapTooShort = 150 * time.Second
)

// zapWanted is how many cards r asks for, as chino-stream reads its limit: 1
// where there is none, or none it takes.
func zapWanted(r *http.Request) int {
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n >= 1 && n <= zapFeedMax {
		return n
	}
	return 1
}

// zapCard is a card of a title of the person's own, in the fields of
// chino-stream's. It names no second to start at: the app picks one, as for
// the cards of its own lists.
type zapCard struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Type        string  `json:"type"`
	Year        int     `json:"year"`
	Rating      float64 `json:"rating"`
	DurationMs  int64   `json:"duration_ms"`
	PosterURL   string  `json:"poster_url"`
	BackdropURL string  `json:"backdrop_url"`
}

// fillZapFeed adds to feed, chino-stream's answer already held to the limits
// of r's person (zapFeed), titles of theirs until it has as many cards as r
// asked for, or there are none left. It takes the person's bearer, as the
// catalog gives a title to nobody else: a request with a stream pass gets
// what of the pool is theirs. What cannot be answered is left out; where that
// leaves no card at all, it is an error, as an empty feed would say there is
// nothing to show.
func (g gate) fillZapFeed(r *http.Request, stream *katalog.Client, body []byte) ([]byte, error) {
	bearer := bearerFrom(r)
	if bearer == "" {
		return body, nil
	}
	var feed map[string]json.RawMessage
	var items []json.RawMessage
	if err := json.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("%w: zap feed: %w", errNotAList, err)
	}
	if err := json.Unmarshal(feed["items"], &items); err != nil {
		return nil, fmt.Errorf("%w: zap feed items: %w", errNotAList, err)
	}
	want := zapWanted(r)
	if len(items) >= want {
		return body, nil
	}
	held := map[string]bool{}
	for _, it := range items {
		var card struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(it, &card)
		held[card.ID] = true
	}
	more, err := g.zapCardsOf(r, stream, bearer, held, want-len(items))
	if err != nil {
		if len(items)+len(more) == 0 {
			return nil, err
		}
		logError(r, "the Zap feed is not filled", err)
	}
	for _, card := range more {
		raw, err := json.Marshal(card)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	if feed["items"], err = json.Marshal(items); err != nil {
		return nil, err
	}
	return json.Marshal(feed)
}

// zapCardsOf is up to n cards of titles the limits of r's person allow, out of
// chino-stream's packaged ids, not among held and not marked watched, picked at
// random; with what it found before an error, the error. held is the cards the
// feed already has.
func (g gate) zapCardsOf(r *http.Request, stream *katalog.Client, bearer string, held map[string]bool, n int) ([]zapCard, error) {
	ids, err := packagedOf(r, stream)
	if err != nil {
		return nil, err
	}
	allowed, err := g.kc.VisibleList(r.Context(), auth.LimitsFromContext(r.Context()), ids)
	if err != nil {
		return nil, err
	}
	// The watched marks are no right of the person's: where they cannot be
	// read, nothing is left out for them, as in the lists.
	userID, _ := auth.SubjectFromContext(r.Context())
	watched, err := g.st.WatchedIDs(r.Context(), userID)
	if err != nil {
		logError(r, "the watched titles are not known", err)
	}
	rand.Shuffle(len(allowed), func(i, j int) { allowed[i], allowed[j] = allowed[j], allowed[i] })
	var cards []zapCard
	looked := 0
	for _, id := range allowed {
		// Past zapLooked, only while the feed has no card at all.
		if len(cards) == n || looked == zapLookedMost || looked >= zapLooked && len(held)+len(cards) > 0 {
			break
		}
		if held[id] || watched[id] {
			continue
		}
		looked++
		it, err := g.kc.GetItem(r.Context(), bearer, id)
		if err != nil {
			return cards, err
		}
		// A title of another's file (its holder has the card), or too short.
		if it == nil || it.CoveredBy != "" ||
			it.DurationMs > 0 && time.Duration(it.DurationMs)*time.Millisecond <= zapTooShort {
			continue
		}
		card := zapCard{ID: it.ID, Title: it.Title, Type: it.Type, Rating: it.Rating, DurationMs: it.DurationMs,
			PosterURL: it.PosterURL, BackdropURL: it.BackdropURL}
		if it.Year != nil {
			card.Year = *it.Year
		}
		cards = append(cards, card)
	}
	return cards, nil
}

// packagedOf is chino-stream's packaged ids, asked with what r came with.
func packagedOf(r *http.Request, stream *katalog.Client) ([]string, error) {
	c := &captured{header: http.Header{}}
	if !proxyWhole(stream, c, r, "/api/play/packaged-ids") || c.over || c.code != http.StatusOK {
		return nil, fmt.Errorf("%w: the packaged ids: status %d", errNotAList, c.code)
	}
	var list struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(c.body.Bytes(), &list); err != nil {
		return nil, fmt.Errorf("%w: packaged ids: %w", errNotAList, err)
	}
	return list.IDs, nil
}

// zapFiller is the filter of the Zap feed of r (filteredStream): what of
// chino-stream's cards the person may be served, filled up with titles of
// theirs.
func (g gate) zapFiller(r *http.Request, stream *katalog.Client) func(context.Context, []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		body, err := g.zapFeed(ctx, body)
		if err != nil {
			return nil, err
		}
		return g.fillZapFeed(r, stream, body)
	}
}
