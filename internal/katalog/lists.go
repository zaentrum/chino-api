package katalog

import (
	"context"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// A long list, chino-stream's packaged ids, tens of thousands of them, is not
// kept among the answers of single titles: it is longer than all of those
// (maxAnswers), so it would push everyone's out, and be asked anew on every
// call. Its answers are one set for the limits (auth.Limits.Key), kept for
// visibleTTL from when it was asked first: a call within that asks only about
// the ids the set does not hold. A change of a title's rating or library shows
// within visibleTTL, one of the person's own limits at once, as they are
// another key.

// maxListed bounds the ids the sets hold between them: a set of 50,000 is some
// megabytes.
const maxListed = 200000

// listed is the set kept of a long list for one set of limits.
type listed struct {
	until time.Time
	// visible says of each id of the list whether the limits allow it; it is
	// not written once the set is kept.
	visible map[string]bool
}

// turn lets one call at a time ask about the long list of one set of limits:
// the others wait, and take what it kept.
type turn struct {
	held chan struct{} // holds one: the call whose turn it is
	// err is how the last call that failed did, and failed when: written and
	// read by the call whose turn it is.
	err    error
	failed time.Time
}

// turnOf is the turn of the limits key.
func (a *answers) turnOf(key string) *turn {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turns == nil {
		a.turns, a.lists = map[string]*turn{}, map[string]listed{}
	}
	t := a.turns[key]
	if t == nil {
		t = &turn{held: make(chan struct{}, 1)}
		a.turns[key] = t
	}
	return t
}

// VisibleList is Visible for a long list, kept as one set for the limits
// (above). Calls of the same limits at once ask katalog-api once between
// them; where it cannot say, none of them is answered.
func (c *Client) VisibleList(ctx context.Context, limits auth.Limits, ids []string) ([]string, error) {
	key := limits.Key()
	t := c.visible.turnOf(key)
	since := time.Now()
	select {
	case t.held <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-t.held }()
	if t.failed.After(since) {
		return nil, t.err
	}

	now := time.Now()
	c.visible.mu.Lock()
	kept := c.visible.lists[key]
	c.visible.mu.Unlock()
	if !now.Before(kept.until) {
		kept = listed{until: now.Add(visibleTTL)}
	}
	known := make(map[string]bool, len(ids))
	var ask []string
	for _, id := range ids {
		if _, seen := known[id]; seen {
			continue
		}
		visible, there := kept.visible[id]
		known[id] = visible
		if !there {
			ask = append(ask, id)
		}
	}
	for start := 0; start < len(ask); start += visibleBatch {
		batch := ask[start:min(start+visibleBatch, len(ask))]
		allowed, err := c.askVisible(ctx, limits, batch)
		if err != nil {
			// A caller who went is no failure of the catalog's: the next
			// one asks.
			if ctx.Err() == nil {
				t.err, t.failed = err, time.Now()
			}
			return nil, err
		}
		for _, id := range batch {
			known[id] = allowed[id]
		}
	}
	// Ids added to a kept set run out with it: no answer outlives visibleTTL.
	if len(ask) > 0 {
		c.visible.mu.Lock()
		keepList(c.visible.lists, key, listed{until: kept.until, visible: known}, maxListed, now)
		c.visible.mu.Unlock()
	}
	return visibleOf(ids, known), nil
}

// keepList stores l in m under key, in place of what was there, holding the
// sets of m to room ids between them: what ran out goes, then the sets that
// run out first. A list longer than room is not kept.
func keepList(m map[string]listed, key string, l listed, room int, now time.Time) {
	delete(m, key)
	if len(l.visible) > room {
		return
	}
	held := len(l.visible)
	for k, old := range m {
		if !now.Before(old.until) {
			delete(m, k)
			continue
		}
		held += len(old.visible)
	}
	for held > room {
		first := ""
		for k, old := range m {
			if first == "" || old.until.Before(m[first].until) {
				first = k
			}
		}
		held -= len(m[first].visible)
		delete(m, first)
	}
	m[key] = l
}
