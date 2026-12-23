package katalog

import (
	"context"
	"encoding/json"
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
	until         time.Time
	asking        bool
	// wait, where set, stands in for featuresWait: the tests' catalog never
	// answers.
	wait time.Duration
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
	if !c.features.asking && !c.clock().Before(c.features.until) {
		c.features.asking = true
		wait := c.features.wait
		if wait == 0 {
			wait = featuresWait
		}
		go c.refreshFeatures(wait)
	}
	return c.features.browseFilters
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
	c.features.browseFilters, c.features.until = has["browse_filters"], c.clock().Add(featuresTTL)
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
