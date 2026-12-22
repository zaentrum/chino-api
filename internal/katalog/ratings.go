package katalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// A limited viewer (auth.LimitsFromContext: a rating cap, some libraries, or
// both) is served only what its limits allow. katalog-api decides it on every
// catalog request chino-api makes (newRequest passes the limits). What
// chino-api serves itself, or proxies to a service that knows nothing of them
// (chino-stream's playback, the
// artwork, a sidecar subtitle file, the lists chino-api keeps), it asks
// katalog-api about: GET /api/v1/visible, which a request a stream token
// authorizes can ask too, as it takes no bearer.

// visibleTTL is how long an answer of what a viewer's limits allow is kept: a
// playback fetches a segment every few seconds, and asks once in this time. A
// title an admin rates anew, or moves to another library, is served or
// refused by its new rating or library within it.
const visibleTTL = 30 * time.Second

// subtitleTTL is how long the title a sidecar subtitle belongs to is kept: a
// subtitle does not move to another title.
const subtitleTTL = 10 * time.Minute

// visibleBatch is how many ids one /api/v1/visible request asks about
// (katalog-api takes 500).
const visibleBatch = 200

// maxAnswers bounds what is kept of one kind of answer; once it is full, what
// expired goes, and if nothing has, the tenth that expires first: of answers
// kept for the same time, the oldest.
const maxAnswers = 20000

// answers are katalog-api's answers, kept for a while: one that depends on the
// viewer's limits under their key (auth.Limits.Key), so that it is given to
// nobody with others.
type answers struct {
	mu       sync.Mutex
	visible  map[string]answer // "<limits>|<id>"
	subtitle map[string]answer // subtitle id -> its title's id (answer.item)
	font     map[string]answer // font id -> its title's id (answer.item)
	file     map[string]answer // "<limits>|<id>" -> the episodes of its file (answer.items, files.go)
	kind     map[string]answer // "<limits>|<id>" -> the title's kind (answer.item, kinds.go)
	// kindFailed is "<limits>|<id>" of a title katalog-api failed to say the
	// kind of, for the order in which Kinds asks alone (kinds.go).
	kindFailed map[string]answer
	// kindAsks are the requests for a title's kind out at katalog-api,
	// "<limits>|<id>" -> the one request for it (kinds.go).
	kindAsks map[string]*kindAsk
	// lists are the sets kept of a long list, one for each limits, and turns
	// the order of the calls that ask for them (lists.go).
	lists map[string]listed
	turns map[string]*turn
	// noteAsks are the questions out for a live note, "<limits>|<id>" -> the
	// one question (notes.go).
	noteAsks map[string]*noteAsk
}

type answer struct {
	visible bool
	item    string
	items   []string
	until   time.Time
	// asked is when the question of a visible answer was asked.
	asked time.Time
	// failed is when katalog-api last failed for the title (kindFailed).
	failed time.Time
}

// keep stores a in m under k, making room first when m is full: what expired
// goes, and if nothing has, the tenth of m that expires first.
func keep(m map[string]answer, k string, a answer, now time.Time) {
	if len(m) >= maxAnswers {
		for key, old := range m {
			if !now.Before(old.until) {
				delete(m, key)
			}
		}
		if len(m) >= maxAnswers {
			untils := make([]time.Time, 0, len(m))
			for _, old := range m {
				untils = append(untils, old.until)
			}
			slices.SortFunc(untils, time.Time.Compare)
			last := untils[len(untils)/10]
			for key, old := range m {
				if !old.until.After(last) {
					delete(m, key)
				}
			}
		}
	}
	m[k] = a
}

// Visible is which of ids name a title a viewer with limits may be served, as
// katalog-api answers it: in the order given, each once; an id of no title is
// left out as one the limits leave out. Answers are kept for visibleTTL, per
// limits and id. The limits are some (auth.Limits.Limited).
func (c *Client) Visible(ctx context.Context, limits auth.Limits, ids []string) ([]string, error) {
	now, key := time.Now(), limits.Key()+"|"
	known := make(map[string]bool, len(ids))
	var ask []string
	c.visible.mu.Lock()
	if c.visible.visible == nil {
		c.visible.visible = map[string]answer{}
	}
	for _, id := range ids {
		if _, seen := known[id]; seen {
			continue
		}
		if a, ok := c.visible.visible[key+id]; ok && now.Before(a.until) {
			known[id] = a.visible
			continue
		}
		known[id] = false
		ask = append(ask, id)
	}
	c.visible.mu.Unlock()

	for start := 0; start < len(ask); start += visibleBatch {
		batch := ask[start:min(start+visibleBatch, len(ask))]
		allowed, err := c.askVisible(ctx, limits, batch)
		if err != nil {
			return nil, err
		}
		c.visible.mu.Lock()
		for _, id := range batch {
			known[id] = allowed[id]
			keep(c.visible.visible, key+id, answer{visible: allowed[id], asked: now, until: now.Add(visibleTTL)}, now)
		}
		c.visible.mu.Unlock()
	}
	return visibleOf(ids, known), nil
}

// visibleOf is which of ids known says yes to, in their order, each once.
func visibleOf(ids []string, known map[string]bool) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if known[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// VisibleOne reports whether a viewer with limits may be served the title id
// (Visible).
func (c *Client) VisibleOne(ctx context.Context, limits auth.Limits, id string) (bool, error) {
	ids, err := c.Visible(ctx, limits, []string{id})
	return len(ids) == 1, err
}

// askVisible asks katalog-api which of ids a viewer with limits may be
// served.
func (c *Client) askVisible(ctx context.Context, limits auth.Limits, ids []string) (map[string]bool, error) {
	q := url.Values{"ids": {strings.Join(ids, ",")}}
	limits.SetQuery(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/visible?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog visible: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("katalog visible: %d %s", resp.StatusCode, string(body))
	}
	var raw struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("katalog visible: %w", err)
	}
	out := make(map[string]bool, len(raw.IDs))
	for _, id := range raw.IDs {
		out[id] = true
	}
	return out, nil
}

// SubtitleItem is the id of the title the sidecar subtitle subID belongs to,
// as katalog-api's GET /api/v1/subtitles/{id}/asset says it; "" when there is
// no such subtitle. Kept for subtitleTTL.
func (c *Client) SubtitleItem(ctx context.Context, subID string) (string, error) {
	return c.assetItem(ctx, &c.visible.subtitle, "subtitle", "/api/v1/subtitles/"+url.PathEscape(subID)+"/asset", subID)
}

// FontItem is the id of the title the package's font fontID belongs to, as
// katalog-api's GET /api/v1/fonts/{id}/asset says it; "" when there is no
// such font, and of a katalog-api without fonts. Kept for subtitleTTL: a
// font does not move to another title either.
func (c *Client) FontItem(ctx context.Context, fontID string) (string, error) {
	return c.assetItem(ctx, &c.visible.font, "font", "/api/v1/fonts/"+url.PathEscape(fontID)+"/asset", fontID)
}

// assetItem is the itemId katalog-api's asset lookup at path answers, kept in
// *m under id for subtitleTTL; "" for its 404. what names the asset in an
// error.
func (c *Client) assetItem(ctx context.Context, m *map[string]answer, what, path, id string) (string, error) {
	now := time.Now()
	c.visible.mu.Lock()
	if *m == nil {
		*m = map[string]answer{}
	}
	a, ok := (*m)[id]
	c.visible.mu.Unlock()
	if ok && now.Before(a.until) {
		return a.item, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("katalog %s: %w", what, err)
	}
	defer resp.Body.Close()
	item := ""
	switch resp.StatusCode {
	case http.StatusOK:
		var raw struct {
			ItemID string `json:"itemId"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			return "", fmt.Errorf("katalog %s: %w", what, err)
		}
		item = raw.ItemID
	case http.StatusNotFound:
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("katalog %s: %d %s", what, resp.StatusCode, string(body))
	}
	c.visible.mu.Lock()
	keep(*m, id, answer{item: item, until: now.Add(subtitleTTL)}, now)
	c.visible.mu.Unlock()
	return item, nil
}
