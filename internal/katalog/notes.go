package katalog

import (
	"context"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// A live note tells of something that happened to a title, and every event
// stream of a limited person decides whether to say it. A title may have
// become theirs by then, while its package got ready: a no kept from before
// the note does not decide it. The streams of the same limits, which get a
// note at once, ask katalog-api once between them.

// noteAsk is one question of katalog-api's for a note, out or answered.
type noteAsk struct {
	at      time.Time // when it was asked
	done    chan struct{}
	visible bool // written before done is closed, as err
	err     error
}

// VisibleSince is VisibleOne for a note of something that happened at since: a
// kept yes answers as ever, a kept no only if it was asked since.
func (c *Client) VisibleSince(ctx context.Context, limits auth.Limits, id string, since time.Time) (bool, error) {
	now, key := time.Now(), limits.Key()+"|"+id
	c.visible.mu.Lock()
	if a, ok := c.visible.visible[key]; ok && now.Before(a.until) && (a.visible || !a.asked.Before(since)) {
		c.visible.mu.Unlock()
		return a.visible, nil
	}
	if c.visible.noteAsks == nil {
		c.visible.noteAsks = map[string]*noteAsk{}
	}
	ask := c.visible.noteAsks[key]
	if ask == nil || ask.at.Before(since) {
		ask = &noteAsk{at: now, done: make(chan struct{})}
		c.visible.noteAsks[key] = ask
		// It is every waiting stream's question: it does not end with the
		// stream that came first (c.HTTP's timeout ends it).
		go c.askForNote(context.WithoutCancel(ctx), limits, id, key, ask)
	}
	c.visible.mu.Unlock()
	select {
	case <-ask.done:
		return ask.visible, ask.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// askForNote asks katalog-api what ask is for, and keeps the answer, as
// Visible does, for the routes of the title too.
func (c *Client) askForNote(ctx context.Context, limits auth.Limits, id, key string, ask *noteAsk) {
	defer close(ask.done)
	allowed, err := c.askVisible(ctx, limits, []string{id})
	ask.visible, ask.err = allowed[id], err

	c.visible.mu.Lock()
	defer c.visible.mu.Unlock()
	if c.visible.noteAsks[key] == ask {
		delete(c.visible.noteAsks, key)
	}
	if err != nil {
		return
	}
	if c.visible.visible == nil {
		c.visible.visible = map[string]answer{}
	}
	// Not over the answer of a question asked later.
	if old, ok := c.visible.visible[key]; !ok || !old.asked.After(ask.at) {
		keep(c.visible.visible, key, answer{visible: ask.visible, asked: ask.at, until: ask.at.Add(visibleTTL)}, ask.at)
	}
}
