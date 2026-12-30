package http

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/metrics"
	"github.com/zaentrum/chino-api/internal/store"
)

// What one of a person's devices asks of another (14.C12; people.md, An ask):
//
//   - POST /api/v1/me/devices/{ref}/ask asks the device ref for one thing of
//     a closed list, and answers when that device has;
//   - POST /api/v1/me/devices/asks/{askId} is the asked device's answer.
//
// An ask goes to a device of the bearer's own account that is there, is shown
// and says that it can. Every other device, another account's among them, is
// answered as one there is not, after the same read of the bearer's own
// devices. The ask travels in the message between the instances and is kept
// nowhere; one that has not gone out to the device within devices.AskFresh of
// its arrival is dropped, and the device is told until when it holds.

const (
	// askWait is how long an ask waits for its answer, and askStartWait one
	// that starts a title, which has to load.
	askWait, askStartWait = 3 * time.Second, 20 * time.Second
	// asksASecond is how many asks a device sends in a second.
	asksASecond = 10
)

var (
	askUnknown = codeAnswer{Error: "ask_unknown",
		Detail: "there is no such ask, or it does not take what was sent with it"}
	deviceGone = codeAnswer{Error: "device_gone",
		Detail: "the account has no such device that is there and is shown"}
	deviceNoAnswer = codeAnswer{Error: "device_no_answer",
		Detail: "the device did not answer in time; what was asked is not kept"}
	tooManyAsks = codeAnswer{Error: "too_many_asks",
		Detail: "a device asks at most 10 times a second"}
)

// errAskAnswer is the answer, with 400 and as plain text, to a device's
// answer that is none.
const errAskAnswer = "done is true or false, with a reason where it is false; state is playing, paused or loading; positionSec is a whole number from 0 up"

// deviceRefusal is the answer, with 409, where the device can't do it.
type deviceRefusal struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

func deviceRefused(reason string) deviceRefusal {
	return deviceRefusal{Error: "device_refused", Reason: reason, Detail: "the device can't do what was asked"}
}

// askValue reads one of an ask's values, and whether it is one.
type askValue func(raw json.RawMessage) (any, bool)

func askIs[T any](is func(T) bool) askValue {
	return func(raw json.RawMessage) (any, bool) {
		var v T
		ok := string(raw) != "null" && json.Unmarshal(raw, &v) == nil && is(v)
		return v, ok
	}
}

func orNull(value askValue) askValue {
	return func(raw json.RawMessage) (any, bool) {
		if string(raw) == "null" {
			return nil, true
		}
		return value(raw)
	}
}

var (
	askSeconds = askIs(func(n int) bool { return n >= 0 && n <= math.MaxInt32 })
	askTrack   = askIs(playTrack.MatchString)
	askBool    = askIs(func(bool) bool { return true })
	askTitle   = askIs(auth.CastItemID)
	askExtra   = askIs(extraID.MatchString)
	askPart    = askIs(playPart)
	askLevel   = askIs(func(n int) bool { return n >= 0 && n <= 100 })
	askSession = askIs(auth.PlaySessionID)
)

// asks is the closed list: what each takes, and which of it has to be there.
var asks = map[string]struct {
	takes map[string]askValue
	needs []string
}{
	"play": {}, "pause": {}, "back": {}, "forward": {}, "next": {}, "previous": {}, "stop": {},
	"seek":      {takes: map[string]askValue{"positionSec": askSeconds}, needs: []string{"positionSec"}},
	"skip":      {takes: map[string]askValue{"part": askPart}, needs: []string{"part"}},
	"audio":     {takes: map[string]askValue{"track": askTrack}, needs: []string{"track"}},
	"subtitles": {takes: map[string]askValue{"track": orNull(askTrack)}, needs: []string{"track"}},
	// One of the two (readAsk).
	"volume": {takes: map[string]askValue{"level": askLevel, "muted": askBool}},
	"start": {takes: map[string]askValue{"itemId": askTitle, "extraId": orNull(askExtra), "positionSec": orNull(askSeconds),
		"audio": orNull(askTrack), "subtitle": orNull(askTrack), "paused": orNull(askBool),
		// The session to take over (14.C13).
		"session": orNull(askSession)}, needs: []string{"itemId"}},
}

// readAsk is the ask body holds: what it asks for, its values as they go to
// the device, and by, the ref of the device that asks, "" where the body does
// not say. False for anything that is not on the list, handover among it,
// which is chino-api's own. A start may name a session to take over
// (session, 14.C13).
func readAsk(body map[string]json.RawMessage) (do, by string, values map[string]any, ok bool) {
	if raw, is := body["by"]; is && json.Unmarshal(raw, &by) != nil {
		return "", "", nil, false
	}
	if json.Unmarshal(body["do"], &do) != nil {
		return "", "", nil, false
	}
	ask, is := asks[do]
	if !is {
		return "", "", nil, false
	}
	values = map[string]any{"do": do}
	for name, raw := range body {
		if name == "do" || name == "by" {
			continue
		}
		value := ask.takes[name]
		if value == nil {
			return "", "", nil, false
		}
		if values[name], ok = value(raw); !ok {
			return "", "", nil, false
		}
	}
	for _, name := range ask.needs {
		if _, there := values[name]; !there {
			return "", "", nil, false
		}
	}
	if do == "volume" && len(values) != 2 {
		return "", "", nil, false
	}
	return do, by, values, true
}

// askRate counts the asks of each device, at this instance.
type askRate struct {
	mu    sync.Mutex
	at    map[string][]time.Time
	swept time.Time
}

// allow is whether the device named by key may ask now.
func (a *askRate) allow(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := func(t time.Time) bool { return now.Sub(t) >= time.Second }
	if now.Sub(a.swept) > time.Minute {
		a.swept = now
		maps.DeleteFunc(a.at, func(_ string, at []time.Time) bool { return old(at[len(at)-1]) })
	}
	at := slices.DeleteFunc(a.at[key], old)
	if len(at) >= asksASecond {
		a.at[key] = at
		return false
	}
	a.at[key] = append(at, now)
	return true
}

// askDevice -> POST /api/v1/me/devices/{ref}/ask. In this order: 404
// devices_off as the connection has it; 400 ask_unknown; 429 too_many_asks;
// 404 device_gone; 409 device_refused for what the device does not say it
// can; then what the device answers, 200 with its state or 409
// device_refused with its reason; 504 device_no_answer where it does not.
func askDevice(hub *devices.Hub, st *store.Store, signer *auth.Signer) http.HandlerFunc {
	rate := &askRate{at: map[string][]time.Time{}}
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
		counted := func(outcome string) { metrics.DeviceAsks.WithLabelValues(outcome).Inc() }
		var body map[string]json.RawMessage
		if !playBody(w, r, &body) {
			counted("unknown")
			return
		}
		do, by, values, ok := readAsk(body)
		if !ok {
			counted("unknown")
			writeJSON(w, http.StatusBadRequest, askUnknown)
			return
		}
		here, plays, err := st.AccountDevices(r.Context(), userID)
		if err != nil {
			counted("failed")
			storeFailed(w, r, err)
			return
		}
		// Every device of the account's is looked at, whichever is asked.
		var target, asker *store.DeviceHere
		cast, ref := false, chi.URLParam(r, "ref")
		is := func(ref, id string) bool {
			return subtle.ConstantTimeCompare([]byte(ref), []byte(signer.DeviceRef(userID, id))) == 1
		}
		for i := range here {
			d := &here[i]
			if is(ref, d.ID) {
				target = d
			}
			// A cast is asked of the phone that casts.
			if is(ref, d.ID+"/cast") && slices.ContainsFunc(plays, func(p store.DevicePlay) bool { return p.DeviceID == d.ID+"/cast" }) {
				target, cast = d, true
			}
			if is(by, d.ID) && !d.Closed {
				asker = d
			}
		}
		// A by that is no device of the account's that is there is as none. One
		// that is left out has asks of its own, and is not named: the others
		// are told nothing of it.
		key, from := userID+"\x00", ""
		if asker != nil {
			key += asker.ID
			if asker.Shown {
				from = asker.Conn
			}
		}
		if !rate.allow(key, arrived) {
			counted("too_many")
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, tooManyAsks)
			return
		}
		if target == nil || !target.Shown || target.Closed {
			counted("gone")
			writeJSON(w, http.StatusNotFound, deviceGone)
			return
		}
		if !slices.Contains(target.Can, do) {
			reason := "not_now"
			if do == "start" {
				reason = "cannot_play"
			}
			counted("refused")
			writeJSON(w, http.StatusConflict, deviceRefused(reason))
			return
		}
		if cast {
			values["cast"] = true
		}
		wait := askWait
		if do == "start" {
			wait = askStartWait
		}
		answer, err := hub.Ask(r.Context(), userID, target.Device, from, values, arrived, wait)
		switch {
		case errors.Is(err, devices.ErrGone):
			counted("gone")
			writeJSON(w, http.StatusNotFound, deviceGone)
		case errors.Is(err, devices.ErrNoAnswer):
			counted("no_answer")
			writeJSON(w, http.StatusGatewayTimeout, deviceNoAnswer)
		case errors.Is(err, devices.ErrNotNow):
			counted("failed")
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, devicesNotNow)
		case r.Context().Err() != nil:
			counted("left")
		case err != nil:
			counted("failed")
			storeFailed(w, r, err)
		case !answer.Done:
			counted("refused")
			writeJSON(w, http.StatusConflict, deviceRefused(answer.Reason))
		default:
			counted("done")
			writeJSON(w, http.StatusOK, map[string]any{"state": answer.State, "positionSec": answer.PositionSec})
		}
	}
}

// askReason is the shape of why a device can't: cannot_play, needs_click,
// not_now, or the code its session was refused with.
var askReason = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// answerAsk -> POST /api/v1/me/devices/asks/{askId}: 204 whether anybody still
// waits for the answer or not, and for an ask there is none of, which says
// nothing of it; 400 for a body it does not take; 404 devices_off.
func answerAsk(hub *devices.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if !hub.Proven() {
			writeJSON(w, http.StatusNotFound, devicesOff)
			return
		}
		var body struct {
			Done        *bool   `json:"done"`
			State       *string `json:"state"`
			PositionSec *int    `json:"positionSec"`
			Reason      string  `json:"reason"`
		}
		if !playBody(w, r, &body) {
			return
		}
		switch {
		case body.Done == nil, !*body.Done && !askReason.MatchString(body.Reason),
			body.State != nil && !slices.Contains([]string{"playing", "paused", store.PlayStateLoading}, *body.State),
			body.PositionSec != nil && (*body.PositionSec < 0 || *body.PositionSec > math.MaxInt32):
			http.Error(w, errAskAnswer, http.StatusBadRequest)
			return
		}
		a := store.DeviceAnswer{Done: *body.Done, State: body.State, PositionSec: body.PositionSec}
		if !a.Done {
			a.Reason = body.Reason
		}
		if id := strings.ToLower(chi.URLParam(r, "askId")); auth.PlaySessionID(id) {
			if err := hub.Answer(r.Context(), userID, id, a); err != nil {
				storeFailed(w, r, err)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
