package devices

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/store"
)

// An ask (14.C12) is one message through the database to the instance that
// has the asked device's connection, and its answer one back to the instance
// that waits. All go that way, also where both are one instance: so the asks
// of a device arrive in the order they were sent.

const (
	// AskFresh is how old an ask may be when it goes out to its device, and
	// when that carries it out, counted from the arrival of the request for it:
	// a later one is dropped.
	AskFresh = 3 * time.Second
	// clockRound is how long a statement may take that says how far the
	// database's clock is from this machine's.
	clockRound = time.Second
)

// Why an ask has no answer.
var (
	// ErrGone: the device's connection has closed.
	ErrGone = errors.New("the device is gone")
	// ErrNoAnswer: it did not answer in time.
	ErrNoAnswer = errors.New("the device did not answer")
)

// dbClock is how far this machine's clock is ahead of the database's, by
// which every instance counts an ask's age: at least and at most, as it is not
// known when within a statement the database looked at its own. So an ask may
// count as older than it is, by as long as that statement took, and never as
// younger.
type dbClock struct {
	mu          sync.Mutex
	set         bool
	least, most time.Duration
}

// say takes db, what the database's clock said between before and after.
func (c *dbClock) say(before, after, db time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.set || after.Sub(before) <= clockRound {
		c.set, c.least, c.most = true, before.Round(0).Sub(db), after.Round(0).Sub(db)
	}
}

// local is the time ms, in milliseconds by the database's clock, by this
// machine's.
func (c *dbClock) local(ms int64) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.UnixMilli(ms).Add(c.least)
}

// db is the time t of this machine's clock by the database's, in
// milliseconds.
func (c *dbClock) db(t time.Time) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return t.Add(-c.most).UnixMilli()
}

// waiting is an ask that waits here for its answer.
type waiting struct {
	account string
	answer  chan store.DeviceAnswer
}

// Ask sends userID's device to the ask values, and answers what it answers
// within wait of arrived, when the request for it came. from is the connection
// of the device that asks, "" where that is not known. The caller has looked
// that the device takes the ask.
func (h *Hub) Ask(ctx context.Context, userID string, to store.Device, from string, values map[string]any, arrived time.Time, wait time.Duration) (store.DeviceAnswer, error) {
	none := store.DeviceAnswer{}
	v, err := json.Marshal(values)
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithDeadlineCause(ctx, arrived.Add(wait), ErrNoAnswer)
	defer cancel()
	// Sent later it would be dropped.
	sending, sent := context.WithDeadlineCause(ctx, arrived.Add(AskFresh), ErrNoAnswer)
	defer sent()
	id, w := newID(), &waiting{account: userID, answer: make(chan store.DeviceAnswer, 1)}
	h.mu.Lock()
	if !h.listening {
		h.mu.Unlock()
		return none, ErrNotNow
	}
	h.waits[id] = w
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.waits, id)
		h.mu.Unlock()
	}()
	if err := h.st.SendDeviceAsk(sending, store.DeviceMessage{A: userID, I: to.Instance, Q: id, To: to.Conn, From: from, At: h.clock.db(arrived), V: v}); err != nil {
		if errors.Is(context.Cause(sending), ErrNoAnswer) {
			return none, ErrNoAnswer
		}
		return none, err
	}
	select {
	case a, heard := <-w.answer:
		switch {
		case !heard:
			return none, ErrNoAnswer // this instance no longer hears, or ends
		case a.Gone:
			return none, ErrGone
		}
		return a, nil
	case <-ctx.Done():
		return none, context.Cause(ctx)
	}
}

// Answer sends the answer a of a device of userID's to the ask id. Nobody may
// wait for it any more, which is not said.
func (h *Hub) Answer(ctx context.Context, userID, id string, a store.DeviceAnswer) error {
	return h.st.SendDeviceAnswer(ctx, store.DeviceMessage{A: userID, Q: id, R: &a})
}

// answered hands the answer m to the ask that waits for it here.
func (h *Hub) answered(m store.DeviceMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.waits[m.Q]
	if w == nil || w.account != m.A || m.R == nil {
		return
	}
	select {
	case w.answer <- *m.R:
	default: // it has one
	}
}

// dropWaits ends the asks that wait here, as no answer will be heard. The
// caller holds mu.
func (h *Hub) dropWaits() {
	for id, w := range h.waits {
		close(w.answer)
		delete(h.waits, id)
	}
}

// asked takes the ask m where the connection it is for is one of this
// instance's. It goes out behind what has changed before it (work).
func (h *Hub) asked(ctx context.Context, m store.DeviceMessage) {
	if m.I != h.ID {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.accounts[m.A]
	if a == nil {
		go h.gone(ctx, m)
		return
	}
	a.asks = append(a.asks, m)
	if !a.busy {
		a.busy = true
		go h.work(ctx, a)
	}
}

// gone answers the ask m that its device is not there.
func (h *Hub) gone(ctx context.Context, m store.DeviceMessage) {
	ctx, cancel := context.WithTimeout(ctx, AskFresh)
	defer cancel()
	if err := h.Answer(ctx, m.A, m.Q, store.DeviceAnswer{Gone: true}); err != nil && ctx.Err() == nil {
		slog.Warn("devices: an ask's end was not sent", "err", logline.Quote(err.Error()))
	}
}

// deliver puts the asks into the queues of the connections they are for. An
// ask that is too old when its turn there comes is dropped (Event.Until); the
// app is told until when it holds, as it may read it later.
func (h *Hub) deliver(ctx context.Context, a *account, asks []store.DeviceMessage) {
	for _, m := range asks {
		until := h.clock.local(m.At).Add(AskFresh)
		values := map[string]json.RawMessage{}
		if json.Unmarshal(m.V, &values) != nil {
			continue
		}
		var to *Conn
		var from any
		h.mu.Lock()
		for c := range a.conns {
			if c.ID == m.To {
				select {
				case <-c.done: // closed, and about to leave
				default:
					to = c
				}
			}
		}
		if a.last != nil && m.From != "" {
			for _, d := range a.last.Here {
				if d.Conn == m.From {
					from = d.Name
				}
			}
		}
		h.mu.Unlock()
		if to == nil {
			h.gone(ctx, m)
			continue
		}
		// The server's own go in last: nothing an ask carries takes their place.
		event := map[string]any{}
		for name, v := range values {
			event[name] = v
		}
		event["id"], event["from"], event["until"] = m.Q, from, until.UnixMilli()
		to.Send(Event{Name: "ask", Until: until, Data: func() any { return event }})
	}
}
