package katalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Page is one page of a list, and how many titles the whole list holds with
// the same filters.
type Page struct {
	Items []Item
	Total int
	// Watched is set on a most watched list whose request said the last
	// viewings, where katalog-api takes them: how many of Total were watched.
	Watched *int
}

// ListPage is one page of katalog-api's list of kind (movies, series,
// episodes, albums), with its total. extra are the browse filters; a name may
// hold several values (genre).
func (c *Client) ListPage(ctx context.Context, bearer, kind, q string, limit, offset int, extra url.Values) (Page, error) {
	raw, err := c.listPage(ctx, bearer, "/api/v1/"+kind, q, limit, offset, extra)
	if err != nil {
		return Page{}, err
	}
	out := Page{Items: make([]Item, 0, len(raw.Items)), Total: raw.Total}
	for _, u := range raw.Items {
		out.Items = append(out.Items, u.toItem())
	}
	c.servedKinds(ctx, out.Items...)
	return out, nil
}

// ErrNoMostWatched is a katalog-api from before the most watched lists
// (change 5.C23): its lists take no POST.
var ErrNoMostWatched = errors.New("this katalog-api orders no list by the most watched")

// Ranking is what a most watched list is ordered by: how many times each title
// was watched, by id, an episode by its own; when each was last viewed, where
// the list is to say that; and the titles to leave out.
type Ranking struct {
	Viewings map[string]int64     `json:"viewings"`
	ViewedAt map[string]time.Time `json:"viewed_at,omitempty"`
	Exclude  []string             `json:"exclude,omitempty"`
}

// ListMostWatched is ListPage of the movies or the series in the order of the
// most watched by ranking, each item with its number (TimesWatched), filtered
// as ListPage's. katalog-api ranks, since it knows the episodes of a series
// and what the viewer may see; the viewings are chino-api's, so they go with
// the request. ErrNoMostWatched where katalog-api is older.
func (c *Client) ListMostWatched(ctx context.Context, bearer, kind, q string, limit, offset int, extra url.Values, ranking Ranking) (Page, error) {
	if ranking.Viewings == nil {
		ranking.Viewings = map[string]int64{}
	}
	body, err := json.Marshal(ranking)
	if err != nil {
		return Page{}, err
	}
	raw, err := c.sendList(ctx, bearer, "/api/v1/"+kind, q, limit, offset, extra, body)
	if err != nil {
		return Page{}, err
	}
	out := Page{Items: make([]Item, 0, len(raw.Items)), Total: raw.Total, Watched: raw.Watched}
	for _, u := range raw.Items {
		out.Items = append(out.Items, u.toItem())
	}
	c.servedKinds(ctx, out.Items...)
	return out, nil
}

// featuresTTL is how long katalog-api's features are kept before they are
// asked again, so that an upgrade, or a way back to an older katalog-api, is
// seen; featuresRetry is how soon they are asked again after it did not say;
// featuresWait is how long one request for them may take.
const (
	featuresTTL   = time.Minute
	featuresRetry = 5 * time.Second
	featuresWait  = 5 * time.Second
)

// features is what katalog-api last said it takes, until when that is kept,
// and whether it is being asked now.
type features struct {
	mu            sync.Mutex
	browseFilters bool
	mostWatched   bool
	match         bool
	until         time.Time
	asking        bool
	// wait, where set, stands in for featuresWait: the tests' catalog never
	// answers.
	wait time.Duration
}

// KeepFeatures keeps the features current until ctx ends: it asks katalog-api
// now, again every featuresRetry while it does not say, so that one which is
// not up yet at the start is known before a client asks, and once an answer is
// featuresTTL old.
func (c *Client) KeepFeatures(ctx context.Context) {
	tick := time.NewTicker(featuresRetry)
	defer tick.Stop()
	for {
		c.BrowseFilters()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// BrowseFilters reports whether katalog-api's lists take genre more than once
// and title_contains (change 5.C1): features.browse_filters of its /healthz,
// which asks for no bearer and which an older katalog-api answers without it.
//
// It never waits for katalog-api: it answers what was last said (false before
// the first answer), and where that is out of date and no request for it runs,
// starts one in the background. An answer is kept for featuresTTL; where
// katalog-api does not answer, the last one stands, and it is asked again
// after featuresRetry.
func (c *Client) BrowseFilters() bool {
	c.features.mu.Lock()
	defer c.features.mu.Unlock()
	c.askIfStale()
	return c.features.browseFilters
}

// MostWatched reports whether katalog-api ranks its lists by the most watched
// (change 5.C23): features.most_watched of its /healthz, asked and kept as
// BrowseFilters is, without waiting.
func (c *Client) MostWatched() bool {
	c.features.mu.Lock()
	defer c.features.mu.Unlock()
	c.askIfStale()
	return c.features.mostWatched
}

// SaysMatch reports whether katalog-api says which match a title has (K.C52):
// features.match of its /healthz, asked and kept as BrowseFilters is, without
// waiting.
func (c *Client) SaysMatch() bool {
	c.features.mu.Lock()
	defer c.features.mu.Unlock()
	c.askIfStale()
	return c.features.match
}

// askIfStale starts a request for the features where what is kept is out of
// date and none runs; c.features.mu is held.
func (c *Client) askIfStale() {
	if !c.features.asking && !c.clock().Before(c.features.until) {
		c.features.asking = true
		wait := c.features.wait
		if wait == 0 {
			wait = featuresWait
		}
		go c.refreshFeatures(wait)
	}
}

// refreshFeatures asks katalog-api for its features, for at most wait, and
// keeps what it says. No viewer's request is its context: the answer is for
// every viewer.
func (c *Client) refreshFeatures(wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	has, ok := c.askFeatures(ctx)
	c.features.mu.Lock()
	defer c.features.mu.Unlock()
	c.features.asking = false
	if !ok {
		c.features.until = c.clock().Add(featuresRetry)
		return
	}
	c.features.browseFilters, c.features.mostWatched, c.features.match = has["browse_filters"], has["most_watched"], has["match"]
	c.features.until = c.clock().Add(featuresTTL)
}

// askFeatures is the features katalog-api's /healthz names; ok reports
// whether it answered.
func (c *Client) askFeatures(ctx context.Context) (has map[string]bool, ok bool) {
	req, err := c.newRequest(ctx, "/healthz", nil, "")
	if err != nil {
		return nil, false
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var body struct {
		Features map[string]bool `json:"features"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, false
	}
	return body.Features, true
}
