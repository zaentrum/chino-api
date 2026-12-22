package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// The account lock. A person may guard their account with a code of 4 to 8
// digits; where several accounts are signed in on one device, an app asks
// for the code of the account being chosen and has chino-api check it, with
// that account's bearer. chino-api keeps the code as a salted hash and
// never answers it, or the hash (store, lock.go).
//
//   - PUT /api/v1/me/lock {"code": "482913", "current": "1234", "device": "…"}
//     sets, changes or removes (code null) the person's own code: 204. While
//     a code is set it needs current, or a sign-in at most freshSignIn old.
//   - POST /api/v1/me/lock/check {"code": "1234", "device": "…"} checks it:
//     204 when it is right, 409 no_code when the account has none.
//   - GET /api/v1/admin/accounts/{sub}/lock, for an admin: {"set": true,
//     "setAt": "…"}, or {"set": false}.
//   - DELETE /api/v1/admin/accounts/{sub}/lock, for an admin, clears the
//     code: 204, also when there was none.
//
// A wrong code to the check, and a wrong current, answer 403 wrong_code with
// triesLeft, counted by account and device, 4 down to 1. The fifth from a
// device answers 429 locked with retryAfterSeconds and Retry-After itself,
// and so does every try from it for store.LockedFor, whatever is sent. The
// wrong tries of all an account's devices are counted together too: the
// tenth, and every try from any of its devices for store.LockedFor after
// it, answers 429 alike, so a caller who makes up a device for each try has
// ten. A count ends with a right code from its device, with a code set anew
// or cleared, and by itself store.LockedFor after its last wrong try. A
// code that is not 4 to 8 digits answers 400 code_form and is no try. The
// refusals are in the form of ADR-0023, part 4 (codeAnswer). Without a
// database the four routes answer 503.
//
// The code comes in the body alone, which nothing here logs; no answer, no
// error and no log line carries it. The bearer comes in the Authorization
// header: the deprecated ?token= of the other routes is refused here
// (bearerInHeader).
//
// A hash keeps a processor busy, and chino-api proxies streams beside it:
// the store makes and compares as many at the same time as the process has
// processors. A request that waited for one of them in vain answers 503
// with Retry-After, lockBusyRetry: no try was taken and nothing changed
// (store.ErrLockBusy).

const (
	// maxLockBody bounds what a lock route reads: a longer body is refused.
	maxLockBody = 1024
	// freshSignIn is how old a sign-in may be to stand in for the current
	// code.
	freshSignIn = 5 * time.Minute
	// errNoLock is the answer, with 503, of the lock's routes on a server
	// without a database, which keeps no code.
	errNoLock = "no database: this server keeps no account codes"
	// errDevice is the answer, with 400, to a body whose device is not an
	// app's installation id.
	errDevice = "device is the app's installation id: 32 hex digits"
	// errBearerInURL is the answer, with 401, to a lock route, or a route of
	// an admin's deletion, asked for with a bearer in its URL.
	errBearerInURL = "missing bearer token: this route takes none in the URL"
	// errLockBusy is the answer, with 503, to a request that found every
	// hash's slot taken for as long as it waited; lockBusyRetry, in seconds,
	// is when to send it again (Retry-After).
	errLockBusy   = "account lock busy"
	lockBusyRetry = "1"
)

// The lock's refusals that need no values.
var (
	codeForm = codeAnswer{Error: "code_form",
		Detail: "a code is 4 to 8 digits"}
	noCode = codeAnswer{Error: "no_code",
		Detail: "the account has no code: it is chosen without one"}
	currentNeeded = codeAnswer{Error: "current_needed",
		Detail: "the account has a code: changing it takes the current one, or a sign-in at most 5 minutes old"}
)

// deviceForm is an app's installation id: 16 random bytes in hex.
var deviceForm = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// bearerInHeader refuses, with 401, a request whose URL has the deprecated
// ?token= bearer, which the verifier still takes on the other routes: a
// bearer in a URL stays in a browser's history and in the logs on its way,
// and a code is set, checked and cleared with the header alone, as an
// account is deleted, by its person or by an admin. It refuses the URL with
// it also where a header came too.
func bearerInHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("token") {
			http.Error(w, errBearerInURL, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// lockBody is the fields of the JSON object r's body holds; else it has
// answered "bad json", as the settings do.
func lockBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	defer r.Body.Close()
	body, ok := jsonObject(http.MaxBytesReader(w, r.Body, maxLockBody))
	if !ok {
		http.Error(w, "bad json", http.StatusBadRequest)
	}
	return body, ok
}

// codeIn is the code a body's field holds, a string of 4 to 8 digits; nil
// for null and for a field the body does not name. False for anything else:
// a number, a string of another length or with anything but the digits 0 to
// 9.
func codeIn(raw json.RawMessage) (*string, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	var code *string
	if err := json.Unmarshal(raw, &code); err != nil {
		return nil, false
	}
	if code == nil {
		return nil, true
	}
	if len(*code) < 4 || len(*code) > 8 {
		return nil, false
	}
	for _, c := range []byte(*code) {
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	return code, true
}

// deviceIn is the device a body's field holds, in lower case; false for
// anything but 32 hex digits.
func deviceIn(raw json.RawMessage) (string, bool) {
	var device string
	if len(raw) == 0 || json.Unmarshal(raw, &device) != nil || !deviceForm.MatchString(device) {
		return "", false
	}
	return strings.ToLower(device), true
}

// putLock handles PUT /api/v1/me/lock.
func putLock(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		body, ok := lockBody(w, r)
		if !ok {
			return
		}
		// code is named, as a code or as null: a body without it removes
		// nothing.
		raw, named := body["code"]
		code, isCode := codeIn(raw)
		current, isCurrent := codeIn(body["current"])
		if !named || !isCode || !isCurrent {
			writeJSON(w, http.StatusBadRequest, codeForm)
			return
		}
		device, ok := deviceIn(body["device"])
		if !ok {
			http.Error(w, errDevice, http.StatusBadRequest)
			return
		}
		if st == nil {
			http.Error(w, errNoLock, http.StatusServiceUnavailable)
			return
		}
		fresh := auth.SignedInWithin(r.Context(), time.Now(), freshSignIn)
		lockAnswer(w, r, st.ChangeLock(r.Context(), userID, device, code, current, fresh))
	}
}

// postLockCheck handles POST /api/v1/me/lock/check.
func postLockCheck(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		body, ok := lockBody(w, r)
		if !ok {
			return
		}
		code, isCode := codeIn(body["code"])
		if !isCode || code == nil {
			writeJSON(w, http.StatusBadRequest, codeForm)
			return
		}
		device, ok := deviceIn(body["device"])
		if !ok {
			http.Error(w, errDevice, http.StatusBadRequest)
			return
		}
		if st == nil {
			http.Error(w, errNoLock, http.StatusServiceUnavailable)
			return
		}
		lockAnswer(w, r, st.CheckLock(r.Context(), userID, device, *code))
	}
}

// lockAnswer answers r by what the store made of its code: 204 for nil, the
// lock's refusals by their codes, and anything else as a write that failed
// (storeFailed: an account whose deletion has begun, the database).
func lockAnswer(w http.ResponseWriter, r *http.Request, err error) {
	var (
		wrong  *store.WrongCode
		locked *store.LockedOut
	)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNoCode):
		writeJSON(w, http.StatusConflict, noCode)
	case errors.As(err, &wrong):
		writeJSON(w, http.StatusForbidden, codeAnswer{Error: "wrong_code",
			Values: map[string]any{"triesLeft": wrong.TriesLeft},
			Detail: "that is not the account's code"})
	case errors.As(err, &locked):
		seconds := max(int(locked.RetryAfter/time.Second), 1)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeJSON(w, http.StatusTooManyRequests, codeAnswer{Error: "locked",
			Values: map[string]any{"retryAfterSeconds": seconds},
			Detail: "too many wrong codes: no try is taken until the time is up"})
	case errors.Is(err, store.ErrCurrentNeeded):
		writeJSON(w, http.StatusForbidden, currentNeeded)
	case errors.Is(err, store.ErrLockBusy):
		w.Header().Set("Retry-After", lockBusyRetry)
		http.Error(w, errLockBusy, http.StatusServiceUnavailable)
	default:
		storeFailed(w, r, err)
	}
}

// accountOf is the account an admin's route names, its {sub} as the caller
// meant it: on the lock's two routes, and on the deletion's data and its
// undo (account.go). chi routes a request by its path as it was sent wherever that
// differs from the plain one (URL.RawPath): an @, a colon, = or + sent as an
// escape. The parameter then comes still escaped, kid%401 for kid@1, and
// names no account. So it is unescaped there, and only there: a path
// without such an escape is routed by its plain form, already unescaped, in
// which a % is the subject's own.
func accountOf(r *http.Request) string {
	sub := chi.URLParam(r, "sub")
	if r.URL.RawPath == "" {
		return sub
	}
	// RawPath is kept only where it is a path's valid escaping, so this
	// reads every escape in it.
	if plain, err := url.PathUnescape(sub); err == nil {
		return plain
	}
	return sub
}

// lockSet is what an admin is told of an account's code: whether one is set
// and since when, never the code.
type lockSet struct {
	Set   bool   `json:"set"`
	SetAt string `json:"setAt,omitempty"`
}

// getAccountLock handles GET /api/v1/admin/accounts/{sub}/lock.
func getAccountLock(st *store.Store, admin adminAccess) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		if st == nil {
			http.Error(w, errNoLock, http.StatusServiceUnavailable)
			return
		}
		state, err := st.LockOf(r.Context(), accountOf(r))
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		answer := lockSet{Set: state.Set}
		if state.Set {
			answer.SetAt = state.SetAt.UTC().Format(time.RFC3339)
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

// deleteAccountLock handles DELETE /api/v1/admin/accounts/{sub}/lock.
func deleteAccountLock(st *store.Store, admin adminAccess) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		if st == nil {
			http.Error(w, errNoLock, http.StatusServiceUnavailable)
			return
		}
		if err := st.ClearLock(r.Context(), accountOf(r)); err != nil {
			storeFailed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
