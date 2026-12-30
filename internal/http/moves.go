package http

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/metrics"
	"github.com/zaentrum/chino-api/internal/store"
)

// Moving a stream (14.C13; people.md, A person's own devices, Moving).
// POST /api/v1/play/sessions/{sessionId}/take takes the stream of the session
// in the path over to the session in the body, which was opened with from and
// waits for it (store/moves.go):
//
//  1. under the person's lock, the take is looked at, and done where the old
//     device is not asked: it has ended, is not connected or can't;
//  2. else the old device is asked to hand over, for store.PlayHandover from
//     the arrival, with no transaction and no lock held;
//  3. under the lock again, everything is read anew, the old session ends,
//     marked moved, and the new one has taken over.
//
// Once the first step has begun to ask, the take goes on whether the caller
// is still there or not: the old device has paused by then. A repeat is
// answered with what is written.

const (
	// takeLimit bounds what a take does after its first step, on a context of
	// its own.
	takeLimit = 10 * time.Second
	// takeLook is how often a take that waits for another of its session
	// looks whether that one has written.
	takeLook = 100 * time.Millisecond
)

var (
	takeNotWaiting = codeAnswer{Error: "not_waiting",
		Detail: "the session in the body does not wait to take this one over"}
	takeOtherTitle = codeAnswer{Error: "other_title",
		Detail: "that device has gone on to another title: it plays on, and the new session has ended"}
)

// errTakeForm is the answer, with 400 and as plain text, to a take whose body
// names no session.
const errTakeForm = "session is the id of the play session that takes over"

// takeAnswer is the answer to a take that is done.
type takeAnswer struct {
	PositionSec *int   `json:"positionSec"`
	State       string `json:"state"`
}

// takePlaySession -> POST /api/v1/play/sessions/{sessionId}/take. In this
// order: 404 devices_off; 400 for a body that names no session; 503
// devices_not_now; 410 session_ended for a session in the body that has
// ended, or is none of the bearer's; 409 not_waiting; 409 other_title; 200
// with where the new device goes on.
func takePlaySession(st *store.Store, hub *devices.Hub) http.HandlerFunc {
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
		var body struct {
			Session string `json:"session"`
		}
		if !playBody(w, r, &body) {
			return
		}
		if body.Session == "" {
			http.Error(w, errTakeForm, http.StatusBadRequest)
			return
		}
		if !hub.Listening() {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, devicesNotNow)
			return
		}
		// An id that is no session's is of none: the database takes no such
		// bytes as a path can carry, and none waits for "".
		own, old := body.Session, chi.URLParam(r, "sessionId")
		if !auth.PlaySessionID(own) {
			metrics.PlayTakes.WithLabelValues(store.PlayTakeRefused).Inc()
			auth.WriteSessionEnded(w, store.PlayEndedByTimeout, "")
			return
		}
		if !auth.PlaySessionID(old) {
			old = ""
		}
		take, err := st.BeginPlayTake(r.Context(), userID, own, old, arrived)
		if err == nil && (take.Ask != nil || take.Wait > 0) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), takeLimit)
			defer cancel()
			take, err = finishTake(ctx, st, hub, userID, own, old, take, arrived)
		}
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		if take.Outcome != "" {
			metrics.PlayTakes.WithLabelValues(take.Outcome).Inc()
		}
		switch {
		case take.Ended != nil:
			writeEnd(w, take.Ended)
		case take.NotWaiting:
			writeJSON(w, http.StatusConflict, takeNotWaiting)
		case take.OtherTitle:
			writeJSON(w, http.StatusConflict, takeOtherTitle)
		default:
			writeJSON(w, http.StatusOK, takeAnswer{PositionSec: take.Taken.PositionSec, State: take.Taken.State})
		}
	}
}

// finishTake is what follows a first step that did not end the take: it asks
// the old device, or waits for the take that asks it, and writes the end.
func finishTake(ctx context.Context, st *store.Store, hub *devices.Hub, userID, own, old string, take store.PlayTake, arrived time.Time) (store.PlayTake, error) {
	var answer *store.DeviceAnswer
	if ask := take.Ask; ask != nil {
		values := map[string]any{"do": store.PlayHandoverAsk, "itemId": ask.ItemID, "extraId": ask.ExtraID}
		if ask.Cast {
			values["cast"] = true
		}
		// A device that says nothing, is gone or says it can't is taken where
		// it was.
		if a, err := hub.Ask(ctx, userID, ask.To, ask.From, values, arrived, store.PlayHandover); err == nil {
			answer = &a
		}
	} else {
		look := time.NewTicker(takeLook)
		defer look.Stop()
		late := time.After(take.Wait)
	waiting:
		for {
			select {
			case <-late:
				break waiting
			case <-ctx.Done():
				return store.PlayTake{}, ctx.Err()
			case <-look.C:
				written, err := st.PlayTakeWritten(ctx, userID, own)
				if err != nil {
					return store.PlayTake{}, err
				}
				if written {
					break waiting
				}
			}
		}
	}
	return st.FinishPlayTake(ctx, userID, own, old, answer)
}
