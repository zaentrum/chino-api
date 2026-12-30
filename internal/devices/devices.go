// Package devices holds the open connections of people's devices at this
// instance of chino-api (14.C11; people.md, A person's own devices), and hears
// from the database what changes on the others.
//
// What a connection is told comes from the database alone: whatever changes,
// the account's devices are read again, whole, and each connection finds what
// is new in it. So the order of the messages, one that comes twice and a
// change made at another instance play no part.
//
// An instance that does not hear hears nothing of what it missed. It closes
// its connections, and the apps come back with a whole list: here once it
// hears again, or at another instance.
package devices

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/metrics"
	"github.com/zaentrum/chino-api/internal/store"
)

const (
	// Queue is how many events wait for a connection's app; one that is
	// further behind is closed.
	Queue = 64
	// pulseLate is how long after the last message of its own an instance
	// takes the connection it listens with for dead. It sends one every
	// store.DeviceRefreshEvery.
	pulseLate = 30 * time.Second
	// proofLimit is how long the message an instance sends itself as it
	// begins to listen may take.
	proofLimit = 5 * time.Second
	// dbLimit bounds a statement of the hub's.
	dbLimit = 10 * time.Second
	// closeLimit is how long a connection that ends waits for its row to say
	// so.
	closeLimit = 3 * time.Second
	// The pauses between two attempts to listen, doubled each time.
	firstPause, longestPause = time.Second, 30 * time.Second
)

// The refusals of a connection.
var (
	// ErrOff: this server can't tell devices of each other: it has no
	// database, or what it sends itself through it does not arrive.
	ErrOff = errors.New("devices are not told of each other here")
	// ErrNotNow: it can, and does not hear just now, or is ending.
	ErrNotNow = errors.New("devices are not told of each other just now")
)

// Why a connection was closed (Conn.Why).
const (
	// WhyReplaced: the device has connected again since.
	WhyReplaced = "replaced"
	// WhyGone: the device's row is gone, as its account's deletion takes it.
	WhyGone = "gone"
	// WhySlow: the app did not keep up.
	WhySlow = "slow"
	// WhyServer: the server does not hear, or ends.
	WhyServer = "server"
)

// Hub is the connections of this instance.
type Hub struct {
	st        *store.Store
	listenURL string
	// every is store.DeviceRefreshEvery and late pulseLate, but in a test.
	every, late time.Duration
	// ID is the instance's, new with each start.
	ID string

	// proven is that a message this instance sent itself has arrived, once.
	proven atomic.Bool
	// heard is when it last heard one of its own.
	heard atomic.Pointer[time.Time]

	clock dbClock

	mu        sync.Mutex
	listening bool
	accounts  map[string]*account
	// waits are the asks that wait here for their answers, by their ids.
	waits map[string]*waiting
}

// account is an account with connections here.
type account struct {
	id    string
	conns map[*Conn]struct{}
	// changed is that something has changed since the account was last read;
	// busy, that somebody is at it (work).
	changed bool
	busy    bool
	// asks are the asks for its connections, in the order they came, and last
	// is what was last read, where the device that asks has its name.
	asks []store.DeviceMessage
	last *List
	// wake reads the account again when what was read runs out by itself.
	wake *time.Timer
}

// New is the hub of an instance on st, which listens at listenURL.
func New(st *store.Store, listenURL string) *Hub {
	return &Hub{st: st, listenURL: listenURL, every: store.DeviceRefreshEvery, late: pulseLate, ID: newID(), accounts: map[string]*account{}, waits: map[string]*waiting{}}
}

// newID is 16 random bytes in hex.
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Proven reports whether devices can be told of each other here: a message
// the server sent itself has arrived. It stays true where the server later
// does not hear for a while. False for no hub.
func (h *Hub) Proven() bool { return h != nil && h.proven.Load() }

// Listening reports whether the server hears of the devices just now, so that
// it can ask one. False for no hub.
func (h *Hub) Listening() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.listening
}

// Conn is a device's connection.
type Conn struct {
	// ID is this connection's.
	ID      string
	hub     *Hub
	account *account
	device  string
	// there is that the database has the device there by this connection. The
	// hub's mu guards it.
	there bool

	lists chan *List
	queue chan Event
	done  chan struct{}
	why   string
	// saved, where the hub closes the row with those of others, is closed
	// once it has.
	saved chan struct{}
	once  sync.Once

	// mu guards what waits for the first event, which is the list.
	mu      sync.Mutex
	greeted bool
	early   []Event
}

// List is what an account's devices are and play, as of At.
type List struct {
	Here  []store.DeviceHere
	Plays []store.DevicePlay
	At    time.Time
}

// Event is one event for an app. Data is what its line says at the moment it
// is written.
type Event struct {
	Name string
	Data func() any
	// Until is when it is no longer written; zero for one that always is.
	Until time.Time
}

// Join opens a connection for userID's device d, whose Instance and Conn it
// sets, and says in the database that the device is there. The caller ends it
// with Leave.
func (h *Hub) Join(ctx context.Context, userID string, d store.Device) (*Conn, error) {
	if !h.Proven() {
		return nil, ErrOff
	}
	c := &Conn{ID: newID(), hub: h, device: d.ID, lists: make(chan *List, 1), queue: make(chan Event, Queue), done: make(chan struct{})}
	h.mu.Lock()
	if !h.listening {
		h.mu.Unlock()
		return nil, ErrNotNow
	}
	a := h.accounts[userID]
	if a == nil {
		a = &account{id: userID, conns: map[*Conn]struct{}{}}
		h.accounts[userID] = a
	}
	// Before the row is written: from then on the account is read here.
	a.conns[c], c.account = struct{}{}, a
	h.mu.Unlock()
	metrics.DevicesConnected.Inc()
	d.Instance, d.Conn = h.ID, c.ID
	if err := h.st.ConnectDevice(ctx, userID, d); err != nil {
		// Written or not, where the answer was lost: closed either way.
		h.Leave(c)
		return nil, err
	}
	h.mu.Lock()
	c.there = true
	h.mu.Unlock()
	return c, nil
}

// Leave ends the connection c: its row says when it closed.
func (h *Hub) Leave(c *Conn) {
	h.mu.Lock()
	a := c.account
	if _, in := a.conns[c]; !in {
		h.mu.Unlock()
		return
	}
	delete(a.conns, c)
	if len(a.conns) == 0 {
		if a.wake != nil {
			a.wake.Stop()
		}
		delete(h.accounts, a.id)
	}
	saved := c.saved
	h.mu.Unlock()
	metrics.DevicesConnected.Dec()
	c.end("")
	if saved != nil {
		select {
		case <-saved:
		case <-time.After(closeLimit):
		}
		return
	}
	if c.why == WhyReplaced || c.why == WhyGone {
		return // no row is this connection's
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeLimit)
	defer cancel()
	if err := h.st.CloseDevices(ctx, []string{c.ID}); err != nil {
		// Nobody refreshes the row: it goes by itself.
		slog.Warn("devices: a connection's end was not written", "err", logline.Quote(err.Error()))
	}
}

// end closes c for why; the first why stays.
func (c *Conn) end(why string) {
	c.once.Do(func() {
		c.why = why
		close(c.done)
	})
}

// Done is closed when the hub has closed c, for Why.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Why is why c was closed; asked after Done.
func (c *Conn) Why() string { return c.why }

// Lists are what the account's devices are and play, the newest alone.
func (c *Conn) Lists() <-chan *List { return c.lists }

// Events are what the app is to be told, in order.
func (c *Conn) Events() <-chan Event { return c.queue }

// Greet sends the first event, the list; what came before it follows.
func (c *Conn) Greet(e Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.greeted = true
	c.push(e)
	for _, e := range c.early {
		c.push(e)
	}
	c.early = nil
}

// Send sends e after what waits already. It never waits: false where the app
// is too far behind, and c is closed.
func (c *Conn) Send(e Event) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.greeted {
		return c.push(e)
	}
	if len(c.early) >= Queue-1 {
		c.end(WhySlow)
		return false
	}
	c.early = append(c.early, e)
	return true
}

func (c *Conn) push(e Event) bool {
	select {
	case c.queue <- e:
		return true
	default:
		c.end(WhySlow)
		return false
	}
}

// Run listens until ctx ends, and again whenever it no longer hears.
func (h *Hub) Run(ctx context.Context) {
	if h == nil || h.st == nil {
		return
	}
	pause := firstPause
	for {
		heard, err := h.listen(ctx)
		h.closeAll()
		if ctx.Err() != nil {
			return
		}
		if heard {
			pause = firstPause
		}
		slog.Warn("devices: the server does not hear of people's devices; it listens again after a pause",
			"pause", pause.String(), "err", logline.Quote(err.Error()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(2*pause, longestPause)
	}
}

// errNotHeard: a message the server sent itself did not arrive.
var errNotHeard = errors.New("a message sent through the database did not arrive: PG_URL may be a pooler's, and PG_LISTEN_URL has to name the database itself")

// listen hears what the instances send each other until it no longer does or
// ctx ends. heard is that it did.
func (h *Hub) listen(ctx context.Context) (heard bool, err error) {
	dialing, cancel := context.WithTimeout(ctx, dbLimit)
	l, err := store.ListenDevices(dialing, h.listenURL)
	cancel()
	if err != nil {
		return false, err
	}
	reading, stop := context.WithCancel(ctx)
	pulses, lost := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		defer l.Close()
		for {
			m, err := l.Next(reading)
			if err != nil {
				lost <- err
				return
			}
			switch {
			case m.K == store.DevicePulse && m.I == h.ID:
				now := time.Now()
				h.heard.Store(&now)
				select {
				case pulses <- struct{}{}:
				default:
				}
			case m.K == store.DeviceChanged:
				h.change(ctx, m.A)
			case m.K == store.DeviceAsked:
				h.asked(ctx, m)
			case m.K == store.DeviceAnswered:
				h.answered(m)
			}
		}
	}()
	// The reader has ended, and its connection with it, before the next.
	ended := false
	defer func() {
		stop()
		if !ended {
			<-lost
		}
	}()

	proving, cancel := context.WithTimeout(ctx, proofLimit)
	defer cancel()
	before := time.Now()
	at, err := h.st.PulseDevices(proving, h.ID)
	if err != nil {
		return false, err
	}
	h.clock.say(before, time.Now(), at)
	select {
	case <-pulses:
	case err := <-lost:
		ended = true
		return false, err
	case <-proving.Done():
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errNotHeard
	}
	if !h.proven.Swap(true) {
		slog.Info("devices: a person's devices are told of each other")
	}
	h.mu.Lock()
	h.listening = true
	h.mu.Unlock()

	refreshed := time.Now()
	refresh := time.NewTicker(h.every)
	defer refresh.Stop()
	for {
		if h.refresh(ctx) == nil {
			refreshed = time.Now()
		} else if time.Since(refreshed) > store.DeviceStale-store.DeviceRefreshEvery {
			// By the next turn the others take these devices for gone.
			return true, errors.New("the devices could not be refreshed")
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case err := <-lost:
			ended = true
			return true, err
		case <-refresh.C:
			if time.Since(*h.heard.Load()) > h.late {
				return true, errNotHeard
			}
		}
	}
}

// refresh says that the devices of every connection here are there, and
// closes the connections of those the database has no more.
func (h *Hub) refresh(ctx context.Context) error {
	var conns []*Conn
	var ids []string
	h.mu.Lock()
	for _, a := range h.accounts {
		for c := range a.conns {
			if c.there {
				conns, ids = append(conns, c), append(ids, c.ID)
			}
		}
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, dbLimit)
	defer cancel()
	before := time.Now()
	have, at, err := h.st.RefreshDevices(ctx, h.ID, ids)
	if err == nil {
		h.clock.say(before, time.Now(), at)
	} else {
		if ctx.Err() == nil {
			slog.Warn("devices: the refresh failed", "err", logline.Quote(err.Error()))
		}
		return err
	}
	there := make(map[string]bool, len(have))
	for _, id := range have {
		there[id] = true
	}
	for _, c := range conns {
		if !there[c.ID] {
			// Taken over, or gone: the app that is still there comes back.
			c.end(WhyGone)
		}
	}
	return nil
}

// closeAll closes every connection, and says so in the database in one
// statement, which the Leave of those that are there waits for.
func (h *Hub) closeAll() {
	saved := make(chan struct{})
	defer close(saved)
	var ids []string
	var conns []*Conn
	h.mu.Lock()
	h.listening = false
	h.dropWaits()
	for _, a := range h.accounts {
		for c := range a.conns {
			conns, ids = append(conns, c), append(ids, c.ID)
			// The row of one that is only just connecting may be written after
			// this: it closes its own (Leave).
			if c.there {
				c.saved = saved
			}
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.end(WhyServer)
	}
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeLimit)
	defer cancel()
	if err := h.st.CloseDevices(ctx, ids); err != nil {
		slog.Warn("devices: the connections' end was not written", "connections", len(ids), "err", logline.Quote(err.Error()))
	}
}

// change has the account id read again, where it has connections here.
func (h *Hub) change(ctx context.Context, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.accounts[id]
	if a == nil {
		return
	}
	a.changed = true
	if !a.busy {
		a.busy = true
		go h.work(ctx, a)
	}
}

// work reads the account a until nothing has changed since it began to, and
// sends the asks for its connections on, each behind what was read after it
// came: the device that asks is known by then.
func (h *Hub) work(ctx context.Context, a *account) {
	for {
		h.mu.Lock()
		changed, asks := a.changed && len(a.conns) > 0, a.asks
		if !changed && len(asks) == 0 || ctx.Err() != nil {
			a.busy = false
			h.mu.Unlock()
			return
		}
		a.changed, a.asks = false, nil
		// Those the database had there before it is read: of the others, what
		// is read says nothing.
		there := map[*Conn]bool{}
		for c := range a.conns {
			if c.there {
				there[c] = true
			}
		}
		h.mu.Unlock()
		if changed {
			h.read(ctx, a, there)
		}
		h.deliver(ctx, a, asks)
	}
}

// read tells a's connections what the database holds of the account.
func (h *Hub) read(ctx context.Context, a *account, there map[*Conn]bool) {
	reading, cancel := context.WithTimeout(ctx, dbLimit)
	here, plays, err := h.st.AccountDevices(reading, a.id)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("devices: an account's devices could not be read; its connections are closed", "err", logline.Quote(err.Error()))
		}
		// What changed is not known: a whole list, once there is one.
		h.mu.Lock()
		defer h.mu.Unlock()
		for c := range a.conns {
			c.end(WhyServer)
		}
		return
	}
	l := &List{Here: here, Plays: plays, At: time.Now()}
	by := make(map[string]string, len(here))
	for _, d := range here {
		by[d.ID] = d.Conn
	}
	// The next moment something ends that nobody says.
	next := time.Duration(-1)
	soonest := func(d time.Duration) {
		if next < 0 || d < next {
			next = max(d, 0)
		}
	}
	for _, d := range here {
		if d.Closed {
			soonest(d.Leaves)
		}
	}
	for _, p := range plays {
		soonest(p.RunsOut)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	a.last = l
	if a.wake != nil {
		a.wake.Stop()
		a.wake = nil
	}
	if next >= 0 && len(a.conns) > 0 {
		a.wake = time.AfterFunc(next+50*time.Millisecond, func() { h.change(ctx, a.id) })
	}
	for c := range a.conns {
		switch conn, is := by[c.device]; {
		case there[c] && !is:
			c.end(WhyGone)
			continue
		case there[c] && conn != c.ID:
			c.end(WhyReplaced)
			continue
		}
		// The newest alone: nobody else puts one in.
		select {
		case <-c.lists:
		default:
		}
		c.lists <- l
	}
}
