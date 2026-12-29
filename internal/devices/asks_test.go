package devices

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/store"
)

// asked is what became of an ask.
type asked struct {
	answer store.DeviceAnswer
	err    error
	took   time.Duration
}

// asks asks c, as a request that arrived at the time arrived.
func (h *Hub) asks(user string, c *Conn, arrived time.Time) <-chan asked {
	out := make(chan asked, 1)
	go func() {
		a, err := h.Ask(context.Background(), user, store.Device{Instance: h.ID, Conn: c.ID}, "", map[string]any{"do": "play"}, arrived, AskFresh)
		out <- asked{a, err, time.Since(arrived)}
	}()
	return out
}

// nobodyWaits fails t where an ask still waits at h.
func (h *Hub) nobodyWaits(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waits) != 0 {
		t.Errorf("%d asks are kept after their end", len(h.waits))
	}
}

// The 3 seconds of an ask are counted from its arrival by the database's
// clock, whatever this machine's says, and it is forgotten once it is
// answered or its time is over.
func Test14C12AnAsksAgeGoesByTheDatabasesClock(t *testing.T) {
	h, _, _ := testHub(t, func(h *Hub) { h.every = time.Hour })
	c := joins(t, h, "d")
	c.Greet(Event{Name: "hello"})
	<-c.Events()
	// The database's clock is an hour behind, once the refresh of the start no
	// longer says otherwise.
	hour := func() bool {
		h.clock.mu.Lock()
		defer h.clock.mu.Unlock()
		return h.clock.least == time.Hour
	}
	for end := time.Now().Add(10 * time.Second); !hour(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the clock is set again and again")
		}
		now := time.Now().Round(0)
		h.clock.say(now, now, now.Add(-time.Hour))
	}
	arrived := time.Now().Add(-time.Second)
	answer := h.asks("kid-1", c, arrived)
	select {
	case e := <-c.Events():
		if left := e.Until.Sub(arrived.Round(0)); left > AskFresh || left < AskFresh-10*time.Millisecond {
			t.Errorf("an ask holds for %s after its arrival, want %s", left, AskFresh)
		}
		event := e.Data().(map[string]any)
		if event["until"] != e.Until.UnixMilli() {
			t.Errorf("the app is told %v, and the server holds to %d", event["until"], e.Until.UnixMilli())
		}
		if err := h.Answer(context.Background(), "kid-1", event["id"].(string), store.DeviceAnswer{Done: true}); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ask does not go out")
	}
	if a := <-answer; a.err != nil || !a.answer.Done {
		t.Errorf("the ask's end: %+v", a)
	}
	h.nobodyWaits(t)
	if a := <-h.asks("kid-1", c, time.Now()); !errors.Is(a.err, ErrNoAnswer) || a.took < AskFresh || a.took > AskFresh+time.Second {
		t.Errorf("an ask nobody answers: %+v", a)
	}
	h.nobodyWaits(t)
}

// How long the statement took that said the database's time makes no ask
// younger than it is.
func Test14C12AnAskIsNeverTakenForYounger(t *testing.T) {
	var c dbClock
	now := time.Now().Round(0)
	for _, looked := range []time.Duration{0, 400 * time.Millisecond, time.Second} {
		c.say(now, now.Add(time.Second), now.Add(looked).Add(time.Minute))
		// What another instance that knows the database's time exactly makes of
		// it, and what this one makes of that one's.
		if sent := time.UnixMilli(c.db(now)).Add(-time.Minute); sent.After(now) || sent.Before(now.Add(-1001*time.Millisecond)) {
			t.Errorf("looked at after %s: an ask of now is sent as one of %s", looked, sent.Sub(now))
		}
		if came := c.local(now.Add(time.Minute).UnixMilli()); came.After(now) || came.Before(now.Add(-1001*time.Millisecond)) {
			t.Errorf("looked at after %s: an ask of now is taken as one of %s", looked, came.Sub(now))
		}
	}
}

// An ask for a connection that is no more has its end at once, also where the
// account has none here, and one that is closed and about to leave is not
// asked.
func Test14C12AnAskOfAConnectionThatIsNoMoreEndsAtOnce(t *testing.T) {
	h, _, _ := testHub(t, func(*Hub) {})
	c := joins(t, h, "d")
	c.Greet(Event{Name: "hello"})
	<-c.Events()
	gone := func(what, user string) {
		t.Helper()
		if a := <-h.asks(user, c, time.Now()); !errors.Is(a.err, ErrGone) || a.took > 2*time.Second {
			t.Errorf("%s: %+v, want that it is gone", what, a)
		}
		select {
		case e := <-c.Events():
			t.Errorf("%s: it is asked: %v", what, e.Data())
		default:
		}
	}
	gone("an account that has no connection here", "parent-1")
	c.end(WhySlow)
	gone("a connection that is closed", "kid-1")
	h.nobodyWaits(t)
}
