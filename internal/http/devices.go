package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// A person's own devices (14.C11; people.md, A person's own devices).
//
// POST /api/v1/me/devices/connect says that a device is there for as long as
// the request stays open, and answers a stream of events: hello, which of the
// account's other devices are there and what each plays; then device, one of
// them whole, for each that comes or changes, and gone for each that leaves;
// and catalog, what GET /api/v1/events sends. Nobody is told of another
// account's devices, an admin neither.
//
// A device is told of what the database holds (internal/devices), and a title
// is named to it by the catalog's answer to its own bearer, as the opening of
// a player is.

const (
	// deviceComment is how often a comment goes out on a connection.
	deviceComment = 20 * time.Second
	// deviceWrite is how long one write to an app may take.
	deviceWrite = 10 * time.Second
	// devicePeer is how long what was sent may stay unacknowledged: an app
	// that vanished without closing its connection is given up within a minute,
	// by the first comment it does not acknowledge.
	devicePeer = 40 * time.Second
	// deviceTitles is how long an event waits for the catalog to name its
	// titles: it goes out without those it has not named by then, and again
	// once it has.
	deviceTitles = 1500 * time.Millisecond
	// deviceTitleKnown is how long the catalog's answer for a title is taken:
	// one that was removed, or that the person may no longer see, is not named
	// for as long as the connection lives.
	deviceTitleKnown = time.Minute
	// The pauses before the catalog is asked again for a title it could not
	// say, doubled each time.
	firstTitlePause, longestTitlePause = 5 * time.Second, time.Minute
)

// deviceCan are the asks there are (people.md, An ask).
var deviceCan = []string{"play", "pause", "back", "forward", "next", "previous", "stop", "seek", "skip", "audio", "subtitles", "volume", "start"}

// devicesCanTold is can as the account's other devices are told of it:
// without handover, which is chino-api's own to ask (14.C13).
func devicesCanTold(can []string) []string {
	return slices.DeleteFunc(slices.Clone(can), func(ask string) bool { return ask == store.PlayHandoverAsk })
}

var (
	devicesOff = codeAnswer{Error: "devices_off",
		Detail: "this server does not tell a person's devices of each other (features.devices)"}
	devicesNotNow = codeAnswer{Error: "devices_not_now",
		Detail: "the server does not hear of the devices just now: connect again"}
	tooManyDevices = codeAnswer{Error: "too_many_devices",
		Values: map[string]any{"maxDevices": store.MaxDevices},
		Detail: "the account has as many devices connected as may be"}
)

// errDeviceForm is the answer, with 400 and as plain text, to a connection
// whose device is none.
const errDeviceForm = "device is id (32 hex digits), name, and kind: tv, phone, tablet or computer"

// deviceConnecting is the body of POST /api/v1/me/devices/connect.
type deviceConnecting struct {
	Device struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	} `json:"device"`
	Client string `json:"client"`
	// Shown left out is that the device is shown.
	Shown *bool    `json:"shown"`
	Can   []string `json:"can"`
}

// deviceTold is a device as another of its account's is told of it.
type deviceTold struct {
	Ref       string       `json:"ref"`
	Name      string       `json:"name"`
	Kind      string       `json:"kind"`
	Connected bool         `json:"connected"`
	Can       []string     `json:"can"`
	Playing   *devicePlays `json:"playing"`
}

// devicePlays is what a device plays. Of a title the catalog has not given the
// person nothing is said (unnamed).
type devicePlays struct {
	Session     string  `json:"session"`
	ItemID      *string `json:"itemId"`
	ExtraID     *string `json:"extraId"`
	Title       *string `json:"title"`
	Code        *string `json:"code"`
	State       *string `json:"state"`
	PositionSec *int    `json:"positionSec"`
	// AgeMs is how old the position is as the event is written.
	AgeMs *int64 `json:"ageMs"`
	store.PlaySaid
	StartedAt string `json:"startedAt"`
}

// unnamed takes everything out of p that says something of the title. That
// the device plays stays, with the player's own speed and level.
func (p *devicePlays) unnamed() {
	p.ItemID, p.ExtraID, p.Title, p.Code, p.PositionSec = nil, nil, nil, nil, nil
	p.DurationSec, p.Audio, p.Subtitle, p.Part = nil, nil, nil, nil
}

// deviceSeen is a device as it is told, and what its age is counted from.
type deviceSeen struct {
	deviceTold
	play *store.DevicePlay
	// at is when it was read.
	at time.Time
}

// told is d with its position's age as of now.
func (d deviceSeen) told() deviceTold {
	if d.Playing == nil || d.Playing.PositionSec == nil {
		return d.deviceTold
	}
	p, age := *d.Playing, (d.play.PositionAge + time.Since(d.at)).Milliseconds()
	p.AgeMs = &age
	t := d.deviceTold
	t.Playing = &p
	return t
}

// same is what d is but for the age of its position: two that are the same
// need no event.
func (d deviceSeen) same() string {
	b, _ := json.Marshal(d.deviceTold)
	if d.Playing != nil && d.Playing.PositionSec != nil && d.play.PositionAt != nil {
		return string(b) + d.play.PositionAt.String()
	}
	return string(b)
}

// devicesSeen are the devices of l that the device own of userID's is told
// of, by their refs, their titles not yet named: those that are there and
// those that play, but for own and the ones left out. A cast is the screen's,
// a device of its own, there by the phone that casts, which answers for it;
// the phone is told of its own cast too.
func devicesSeen(signer *auth.Signer, userID, own string, l *devices.List) []deviceSeen {
	here := make(map[string]store.DeviceHere, len(l.Here))
	for _, d := range l.Here {
		here[d.ID] = d
	}
	seen := map[string]*deviceSeen{}
	add := func(id, name, kind string, connected bool, can []string) *deviceSeen {
		d := &deviceSeen{at: l.At, deviceTold: deviceTold{Ref: signer.DeviceRef(userID, id), Name: name, Kind: kind,
			Connected: connected, Can: devicesCanTold(can)}}
		if d.Can == nil {
			d.Can = []string{}
		}
		seen[id] = d
		return d
	}
	for _, d := range l.Here {
		if d.ID != own && d.Shown {
			add(d.ID, d.Name, d.Kind, true, d.Can)
		}
	}
	for _, p := range l.Plays {
		d := seen[p.DeviceID]
		if d == nil {
			phone, _ := strings.CutSuffix(p.DeviceID, "/cast")
			by, there := here[phone]
			switch {
			case p.DeviceID == own, there && !by.Shown && phone != own, !there && (p.Shown == nil || !*p.Shown):
				continue
			}
			d = add(p.DeviceID, p.DeviceName, p.DeviceKind, there, by.Can)
		}
		d.play = &p
		d.Playing = &devicePlays{Session: p.ID, ItemID: &p.ItemID, ExtraID: p.ExtraID, State: p.State, PositionSec: p.PositionSec,
			PlaySaid: p.Said, StartedAt: p.StartedAt.UTC().Format(time.RFC3339)}
	}
	out := make([]deviceSeen, 0, len(seen))
	for _, d := range seen {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b deviceSeen) int {
		return strings.Compare(a.Name+"\x00"+a.Ref, b.Name+"\x00"+b.Ref)
	})
	return out
}

// deviceNames names the titles to one connection: each asked of the catalog
// with the connection's bearer, again where the catalog could not say, and
// again deviceTitleKnown later, when there is something to tell.
type deviceNames struct {
	r     *http.Request
	kc    *katalog.Client
	known map[string]knownTitle
}

// knownTitle is what the catalog said of a title, nil where the person has
// none such, and until when that is taken.
type knownTitle struct {
	title *playTitle
	until time.Time
}

// name names what the devices of seen play. Of a title the catalog does not
// give the person nothing is told, and nothing of one it could not say of,
// which is false.
func (n *deviceNames) name(seen []deviceSeen) (all bool) {
	all = true
	var titles *playTitles
	for _, d := range seen {
		if d.Playing == nil {
			continue
		}
		key := d.play.ItemID
		if d.play.ExtraID != nil {
			key += "/" + *d.play.ExtraID
		}
		k := n.known[key]
		if !time.Now().Before(k.until) {
			if titles == nil {
				var done context.CancelFunc
				titles, done = newPlayTitlesWithin(n.r, n.kc, deviceTitles)
				defer done()
			}
			titles.failed = false
			k = knownTitle{title: titles.of(d.play.ItemID, d.play.ExtraID), until: time.Now().Add(deviceTitleKnown)}
			if x := d.play.ExtraID; k.title != nil && x != nil &&
				!slices.ContainsFunc(titles.item(d.play.ItemID, true).Extras, func(e katalog.Extra) bool { return e.ID == *x }) {
				k.title = nil // no extra of the title's
			}
			if titles.failed {
				// What it kept as none may be the failure: the next is asked
				// afresh, within the same time.
				clear(titles.items)
				all = false
				k = knownTitle{}
				delete(n.known, key)
			} else {
				n.known[key] = k
			}
		}
		t := k.title
		if t == nil {
			d.Playing.unnamed()
			continue
		}
		title := t.Name
		if t.Show != "" {
			title = t.Show
		}
		if t.Extra != "" {
			title += " · " + t.Extra
		}
		d.Playing.Title = &title
		if t.Code != "" {
			d.Playing.Code = &t.Code
		}
	}
	return all
}

// connectDevice -> POST /api/v1/me/devices/connect: 200 and the stream of
// events, until the app or the sign-in ends it, the device connects again, or
// the server does not hear or ends; 400 for a body it does not take; 401
// account_deleted; 404 devices_off where /api/config does not say
// features.devices for want of what it needs; 429 too_many_devices; 503
// devices_not_now, with Retry-After.
func connectDevice(hub *devices.Hub, kc *katalog.Client, signer *auth.Signer, events *eventsse.Broker, notes func(*http.Request) eventsse.Visible) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		arrived := time.Now()
		w.Header().Set("Cache-Control", "no-store")
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if !hub.Proven() {
			writeJSON(w, http.StatusNotFound, devicesOff)
			return
		}
		var body deviceConnecting
		if !playBody(w, r, &body) {
			return
		}
		if !deviceForm.MatchString(body.Device.ID) || !playDeviceKind(body.Device.Kind) {
			http.Error(w, errDeviceForm, http.StatusBadRequest)
			return
		}
		own := strings.ToLower(body.Device.ID)
		// An ask of a later app's that this server does not know is none it
		// will carry.
		var can []string
		for _, ask := range append(slices.Clip(deviceCan), store.PlayHandoverAsk) {
			if slices.Contains(body.Can, ask) {
				can = append(can, ask)
			}
		}
		c, err := hub.Join(r.Context(), userID, store.Device{ID: own, Name: playText(body.Device.Name), Kind: body.Device.Kind,
			Client: playText(body.Client), Shown: body.Shown == nil || *body.Shown, Can: can})
		switch {
		case errors.Is(err, devices.ErrOff):
			writeJSON(w, http.StatusNotFound, devicesOff)
			return
		case errors.Is(err, devices.ErrNotNow):
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, devicesNotNow)
			return
		case errors.Is(err, store.ErrTooManyDevices):
			writeJSON(w, http.StatusTooManyRequests, tooManyDevices)
			return
		case err != nil:
			storeFailed(w, r, err)
			return
		}
		defer hub.Leave(c)

		ctx, cancel := context.WithCancel(r.Context())
		r = r.WithContext(ctx)
		var telling sync.WaitGroup
		defer telling.Wait()
		defer cancel()
		telling.Add(2)
		go func() {
			defer telling.Done()
			tellDevices(ctx, c, signer, userID, own, arrived, &deviceNames{r: r, kc: kc, known: map[string]knownTitle{}})
		}()
		go func() {
			defer telling.Done()
			// It ends by itself only where the app does not keep up with the
			// notes: what it missed of the catalog it asks for when it is back.
			defer cancel()
			events.Tell(ctx, notes(r), func(payload []byte) bool {
				return c.Send(devices.Event{Name: "catalog", Data: func() any { return json.RawMessage(payload) }})
			})
		}()
		giveUpPeer(r, devicePeer)
		writeDevices(ctx, w, c)
	}
}

// tellDevices sends c what its lists say that it has not been told: the first
// whole, as hello, and of each later one what is new. hello has the time
// arrived, when the connection's request did: by it the app knows the server's
// clock, and so until when an ask holds.
func tellDevices(ctx context.Context, c *devices.Conn, signer *auth.Signer, userID, own string, arrived time.Time, names *deviceNames) {
	var (
		told  map[string]string
		last  *devices.List
		again <-chan time.Time
		pause = firstTitlePause
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.Done():
			return
		case last = <-c.Lists():
		case <-again:
		}
		again = nil
		seen := devicesSeen(signer, userID, own, last)
		if names.name(seen) {
			pause = firstTitlePause
		} else {
			again = time.After(pause)
			pause = min(2*pause, longestTitlePause)
		}
		now := make(map[string]string, len(seen))
		for _, d := range seen {
			now[d.Ref] = d.same()
		}
		if told == nil {
			c.Greet(devices.Event{Name: "hello", Data: func() any {
				all := make([]deviceTold, len(seen))
				for i, d := range seen {
					all[i] = d.told()
				}
				return map[string]any{"arrived": arrived.UnixMilli(), "ref": signer.DeviceRef(userID, own), "devices": all}
			}})
			told = now
			continue
		}
		for ref := range told {
			if _, still := now[ref]; !still && !c.Send(devices.Event{Name: "gone", Data: func() any { return map[string]string{"ref": ref} }}) {
				return
			}
		}
		for _, d := range seen {
			if told[d.Ref] != now[d.Ref] && !c.Send(devices.Event{Name: "device", Data: func() any { return d.told() }}) {
				return
			}
		}
		told = now
	}
}

// writeDevices writes c's events as they come, and a comment every
// deviceComment, until ctx or c ends. A write that takes longer than
// deviceWrite ends it.
func writeDevices(ctx context.Context, w http.ResponseWriter, c *devices.Conn) {
	out := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	// The deadline of its last write stays on the connection, so that an app
	// that takes nothing does not hold up its end: it carries no other
	// request.
	w.Header().Set("Connection", "close")
	write := func(text string) bool {
		_ = out.SetWriteDeadline(time.Now().Add(deviceWrite))
		if _, err := w.Write([]byte(text)); err != nil {
			return false
		}
		return out.Flush() == nil
	}
	w.WriteHeader(http.StatusOK)
	if !write(": connected\n\n") {
		return
	}
	comment := time.NewTicker(deviceComment)
	defer comment.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.Done():
			// Why, for whoever reads the stream by hand; an app connects again
			// but where another connection of its own took its place.
			if why := c.Why(); why != "" && why != devices.WhySlow {
				write(": " + why + "\n\n")
			}
			return
		case <-comment.C:
			if !write(": hb\n\n") {
				return
			}
		case e := <-c.Events():
			if !e.Until.IsZero() && !time.Now().Before(e.Until) {
				continue
			}
			data, err := json.Marshal(e.Data())
			if err != nil || !write(fmt.Sprintf("event: %s\ndata: %s\n\n", e.Name, data)) {
				return
			}
		}
	}
}
