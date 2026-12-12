package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The account lock's routes (P.C13). The rules of the code itself - the
// hash, the count by account and device, tries at once - have their tests
// beside the store; these are the routes' own: who may call them, what they
// take and what they answer. A code kept here is hashed at the cost the
// server keeps it at, so the tests set and check few.

const (
	lockRoute      = "/api/v1/me/lock"
	lockCheckRoute = "/api/v1/me/lock/check"
	// Two devices: an app's installation id is 16 random bytes in hex.
	tvDevice    = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	phoneDevice = "00112233445566778899aabbccddeeff"
)

// accountLockRoute is an admin's route of sub's code.
func accountLockRoute(sub string) string { return "/api/v1/admin/accounts/" + sub + "/lock" }

// lockJSON is a lock route's body: fields, each as JSON.
func lockJSON(fields map[string]any) string {
	b, _ := json.Marshal(fields)
	return string(b)
}

// signedIn is a bearer of is for sub whose sign-in, its auth_time, was ago
// before now; the token itself is issued now.
func signedIn(t *testing.T, is *issuer, sub string, ago time.Duration) http.Header {
	t.Helper()
	return withAuthTime(t, is, sub, time.Now().Add(-ago).Unix())
}

// withAuthTime is a bearer of is for sub whose auth_time claim is claim.
func withAuthTime(t *testing.T, is *issuer, sub string, claim any) http.Header {
	t.Helper()
	return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, sub, "chino", map[string]any{auth.AuthTimeClaim: claim})}}
}

// refusedAs fails t unless w is status with the code want, in the form of
// ADR-0023, part 4, and answers its values.
func refusedAs(t *testing.T, what string, w *httptest.ResponseRecorder, status int, want string) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("%s: %d %s, want %d %s", what, w.Code, w.Body, status, want)
	}
	body := answer(t, w)
	if body["error"] != want || body["detail"] == nil || body["detail"] == "" {
		t.Fatalf("%s: %s, want the code %s and a detail", what, w.Body, want)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("%s: Content-Type %q", what, got)
	}
	values, _ := body["values"].(map[string]any)
	return values
}

// sendLock is send for a lock route, sent again, as a client does, while it
// answers 503 "account lock busy": every hash's slot was taken for as long
// as the request waited, and no try was. A test that sends many at once
// hashes at the server's cost and may find them so.
func sendLock(h http.Handler, method, path string, header http.Header, body string) *httptest.ResponseRecorder {
	for range 100 {
		w := send(h, method, path, header, body)
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != errLockBusy+"\n" {
			return w
		}
	}
	return send(h, method, path, header, body)
}

// done fails t unless w is 204 without a body.
func done(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("%s: %d %q, want 204 and no body", what, w.Code, w.Body)
	}
}

// Without a database the four routes answer 503.
func TestPC13WithoutADatabaseTheLockAnswers503(t *testing.T) {
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	person := bearerWith(t, is, "parent-1", nil)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin"))}}
	for what, w := range map[string]*httptest.ResponseRecorder{
		"setting a code":      send(h, http.MethodPut, lockRoute, person, lockJSON(map[string]any{"code": "1234", "device": tvDevice})),
		"removing a code":     send(h, http.MethodPut, lockRoute, person, lockJSON(map[string]any{"code": nil, "device": tvDevice})),
		"checking a code":     send(h, http.MethodPost, lockCheckRoute, person, lockJSON(map[string]any{"code": "1234", "device": tvDevice})),
		"an admin's look":     do(h, http.MethodGet, accountLockRoute("parent-1"), admin),
		"an admin's clearing": do(h, http.MethodDelete, accountLockRoute("parent-1"), admin),
	} {
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != errNoLock+"\n" {
			t.Errorf("%s without a database: %d %q, want 503 %q", what, w.Code, w.Body, errNoLock)
		}
	}
}

// A code that is no code, anything but 4 to 8 digits as a string, answers
// 400 code_form, a current code alike; a body that is no JSON object or is
// too long "bad json"; a device that is no installation id its own 400. None
// says what was sent.
func TestPC13ACodeThatIsNoCodeAnswersCodeForm(t *testing.T) {
	is := newIssuer(t)
	// Without a database: a body that is taken answers 503, so each case
	// here is refused for its form before anything is looked up.
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	person := bearerWith(t, is, "parent-1", nil)
	raw := func(code, rest string) string { return `{"code":` + code + rest + `,"device":"` + tvDevice + `"}` }

	noCodes := []string{`"123"`, `"123456789"`, `"12a4"`, `"１２３４"`, `" 1234"`, `"1234 "`, `"-1234"`, `"12.34"`, `""`,
		`1234`, `482913`, `true`, `["1234"]`, `{"code":"1234"}`}
	for _, c := range noCodes {
		for what, w := range map[string]*httptest.ResponseRecorder{
			"a new code":      send(h, http.MethodPut, lockRoute, person, raw(c, "")),
			"a current code":  send(h, http.MethodPut, lockRoute, person, raw(`"5678"`, `,"current":`+c)),
			"a code to check": send(h, http.MethodPost, lockCheckRoute, person, raw(c, "")),
		} {
			if values := refusedAs(t, what+" "+c, w, http.StatusBadRequest, "code_form"); values != nil {
				t.Errorf("%s %s: code_form sends values: %s", what, c, w.Body)
			}
			noValues(t, what+" "+c, w.Body.Bytes())
			if sent := strings.Trim(c, `"`); len(sent) > 2 && strings.Contains(w.Body.String(), sent) {
				t.Errorf("%s %s: the answer says what was sent: %s", what, c, w.Body)
			}
		}
	}
	// A change names its code, as a code or as null; a check has one.
	for what, w := range map[string]*httptest.ResponseRecorder{
		"a change without code": send(h, http.MethodPut, lockRoute, person, `{"current":"1234","device":"`+tvDevice+`"}`),
		"a check without code":  send(h, http.MethodPost, lockCheckRoute, person, `{"device":"`+tvDevice+`"}`),
		"a check of null":       send(h, http.MethodPost, lockCheckRoute, person, raw(`null`, "")),
	} {
		refusedAs(t, what, w, http.StatusBadRequest, "code_form")
	}

	for _, body := range []string{``, `null`, `"1234"`, `[{"code":"1234"}]`, `{"code":"1234"`,
		`{"code":"1234","code":null,"device":"` + tvDevice + `"}`,
		raw(`"1234"`, "") + `{}`,
		raw(`"1234"`, `,"pad":"`+strings.Repeat("0", maxLockBody)+`"`)} {
		for _, w := range []*httptest.ResponseRecorder{
			send(h, http.MethodPut, lockRoute, person, body),
			send(h, http.MethodPost, lockCheckRoute, person, body),
		} {
			if w.Code != http.StatusBadRequest || w.Body.String() != "bad json\n" {
				t.Errorf("the body %.40q: %d %q, want 400 bad json", body, w.Code, w.Body)
			}
		}
	}

	for _, device := range []string{``, `,"device":null`, `,"device":""`, `,"device":"tv"`, `,"device":7`,
		`,"device":"` + tvDevice[:31] + `"`, `,"device":"` + tvDevice + `0"`, `,"device":"` + tvDevice[:31] + `g"`,
		`,"device":"` + tvDevice[:30] + `' "`} {
		for _, w := range []*httptest.ResponseRecorder{
			send(h, http.MethodPut, lockRoute, person, `{"code":"1234"`+device+`}`),
			send(h, http.MethodPost, lockCheckRoute, person, `{"code":"1234"`+device+`}`),
		} {
			if w.Code != http.StatusBadRequest || w.Body.String() != errDevice+"\n" {
				t.Errorf("the device %q: %d %q, want 400 %q", device, w.Code, w.Body, errDevice)
			}
		}
	}

	// What is taken: 4 and 8 digits, null to remove, a current code, a
	// device in capitals, a field the routes do not know.
	for what, w := range map[string]*httptest.ResponseRecorder{
		"4 digits":             send(h, http.MethodPut, lockRoute, person, raw(`"0000"`, "")),
		"8 digits":             send(h, http.MethodPut, lockRoute, person, raw(`"48291357"`, `,"current":"1234"`)),
		"null":                 send(h, http.MethodPut, lockRoute, person, raw(`null`, `,"current":null`)),
		"a device in capitals": send(h, http.MethodPost, lockCheckRoute, person, `{"code":"1234","device":"`+strings.ToUpper(tvDevice)+`"}`),
		"another field":        send(h, http.MethodPost, lockCheckRoute, person, raw(`"1234"`, `,"name":"Living Room TV"`)),
	} {
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s, want it taken (503 without a database)", what, w.Code, w.Body)
		}
	}
}

// The person's routes take the bearer of the account itself: no bearer and
// a stream token are 401, and so is a request with sign-in off, which has no
// account. The admin's take the admin role.
func TestPC13TheLockRoutesTakeABearer(t *testing.T) {
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	off := router(t, "http://katalog-api.invalid", "http://katalog-manager.invalid", false)
	body := lockJSON(map[string]any{"code": "1234", "device": tvDevice})

	stream := "?stream=" + streamToken(t)

	for what, w := range map[string]*httptest.ResponseRecorder{
		"a change without a bearer":       send(h, http.MethodPut, lockRoute, nil, body),
		"a check without a bearer":        send(h, http.MethodPost, lockCheckRoute, nil, body),
		"a change with a stream token":    send(h, http.MethodPut, lockRoute+stream, nil, body),
		"a check with a stream token":     send(h, http.MethodPost, lockCheckRoute+stream, nil, body),
		"a change with sign-in off":       send(off, http.MethodPut, lockRoute, nil, body),
		"a check with sign-in off":        send(off, http.MethodPost, lockCheckRoute, nil, body),
		"an admin's look, no bearer":      do(h, http.MethodGet, accountLockRoute("parent-1"), nil),
		"an admin's clearing, no bearer":  do(h, http.MethodDelete, accountLockRoute("parent-1"), nil),
		"an admin's look, sign-in off":    do(off, http.MethodGet, accountLockRoute("parent-1"), nil),
		"an admin's look, a stream token": do(h, http.MethodGet, accountLockRoute("parent-1")+stream, nil),
	} {
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", what, w.Code, w.Body)
		}
	}

	// The admin role, in the realm's roles: not a user's, not the person's
	// own, whose code it is.
	for what, header := range map[string]http.Header{
		"a user":           {"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", realm("zaentrum-user"))}},
		"the person":       {"Authorization": {"Bearer " + is.tokenWith(t, "parent-1", "chino", realm("zaentrum-user"))}},
		"no roles":         bearerWith(t, is, "parent-1", nil),
		"a role of a name": {"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", realm("admin"))}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			if w := do(h, method, accountLockRoute("parent-1"), header); w.Code != http.StatusForbidden {
				t.Errorf("%s of an account's code by %s: %d %s, want 403", method, what, w.Code, w.Body)
			}
		}
	}
}

// Against Postgres: a code set, checked, changed and removed over the
// routes. A wrong code answers 403 wrong_code with the tries left, 4 down to
// 1, and wrong codes sent at the same moment get no free try; the fifth, and
// then every try, answers 429 locked with retryAfterSeconds and the same
// Retry-After, a right code as a wrong one; another account is not held, and
// a changed code ends the count of the device that was. No answer and no log
// line says a code, or a hash.
func TestPC13TheCodeOverItsRoutes(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	logged := levelled(t)
	parent, kid := bearerWith(t, is, "parent-1", nil), bearerWith(t, is, "kid-1", nil)
	const first, second, guess = "48291357", "13572468", "11111111"
	var answers []string
	call := func(method, route string, header http.Header, fields map[string]any) *httptest.ResponseRecorder {
		w := send(h, method, route, header, lockJSON(fields))
		answers = append(answers, w.Body.String(), fmt.Sprint(w.Header()))
		return w
	}
	check := func(header http.Header, device, c string) *httptest.ResponseRecorder {
		return call(http.MethodPost, lockCheckRoute, header, map[string]any{"code": c, "device": device})
	}

	// No code yet: the account is chosen without one.
	if values := refusedAs(t, "a check before a code is set", check(parent, tvDevice, first), http.StatusConflict, "no_code"); values != nil {
		t.Error("no_code sends values")
	}
	done(t, "a first code", call(http.MethodPut, lockRoute, parent, map[string]any{"code": first, "device": tvDevice}))

	// The first wrong code leaves 4 tries.
	w := check(parent, tvDevice, guess)
	if values := refusedAs(t, "a wrong code", w, http.StatusForbidden, "wrong_code"); values["triesLeft"] != float64(4) || len(values) != 1 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("a wrong code: %s, Retry-After %q; want triesLeft 4 alone", w.Body, w.Header().Get("Retry-After"))
	}
	// Seven more at the same moment: four are taken, the count's next four.
	// Three of them answer their tries left, 3 down to 1; the fifth wrong
	// code and the three not taken answer that no try is taken, for the 15
	// minutes.
	atOnce := make([]*httptest.ResponseRecorder, 7)
	var wg sync.WaitGroup
	for i := range atOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			atOnce[i] = sendLock(h, http.MethodPost, lockCheckRoute, parent, lockJSON(map[string]any{"code": guess, "device": tvDevice}))
		}()
	}
	wg.Wait()
	var left []int
	notTaken := 0
	for _, w := range atOnce {
		answers = append(answers, w.Body.String(), fmt.Sprint(w.Header()))
		if w.Code == http.StatusTooManyRequests {
			values := refusedAs(t, "the fifth wrong code, or one past it", w, http.StatusTooManyRequests, "locked")
			if seconds, _ := values["retryAfterSeconds"].(float64); seconds < 14*60 || seconds > 15*60 {
				t.Errorf("the fifth wrong code, or one past it: %s, want retryAfterSeconds of 15 minutes", w.Body)
			}
			notTaken++
			continue
		}
		values := refusedAs(t, "a wrong code sent with six others", w, http.StatusForbidden, "wrong_code")
		n, _ := values["triesLeft"].(float64)
		left = append(left, int(n))
	}
	sort.Ints(left)
	if fmt.Sprint(left) != "[1 2 3]" || notTaken != 4 {
		t.Fatalf("seven wrong codes at once after one: %v tries left, %d answered locked; want 1 to 3 left, and 4 locked", left, notTaken)
	}
	for what, w := range map[string]*httptest.ResponseRecorder{
		"the right code":             check(parent, tvDevice, first),
		"a wrong code":               check(parent, tvDevice, guess),
		"a change, the current code": call(http.MethodPut, lockRoute, parent, map[string]any{"code": second, "current": first, "device": tvDevice}),
	} {
		values := refusedAs(t, "after five wrong codes, "+what, w, http.StatusTooManyRequests, "locked")
		seconds, _ := values["retryAfterSeconds"].(float64)
		if seconds < 14*60 || seconds > 15*60 || len(values) != 1 {
			t.Errorf("after five wrong codes, %s: %s, want retryAfterSeconds of 15 minutes alone", what, w.Body)
		}
		if got := w.Header().Get("Retry-After"); got != strconv.Itoa(int(seconds)) {
			t.Errorf("after five wrong codes, %s: Retry-After %q, the body says %v", what, got, seconds)
		}
	}

	// The count is by account and device: another account on the TV is not
	// held, and the same account's phone has its own count, below, of the
	// tries the account's devices have left together.
	refusedAs(t, "another account on the device", check(kid, tvDevice, first), http.StatusConflict, "no_code")

	// A change takes the current code: without it 403 current_needed, which
	// is no try; a wrong one is a wrong try; the right one changes it.
	change := map[string]any{"code": second, "device": phoneDevice}
	if values := refusedAs(t, "a change without the current code", call(http.MethodPut, lockRoute, parent, change), http.StatusForbidden, "current_needed"); values != nil {
		t.Error("current_needed sends values")
	}
	change["current"] = guess
	if values := refusedAs(t, "a change with a wrong current code", call(http.MethodPut, lockRoute, parent, change), http.StatusForbidden, "wrong_code"); values["triesLeft"] != float64(4) {
		t.Errorf("a change with a wrong current code: %v tries left, want 4", values["triesLeft"])
	}
	change["current"] = first
	done(t, "a change with the current code", call(http.MethodPut, lockRoute, parent, change))
	// The changed code ends every count of the account: the TV, whose tries
	// were used up, takes the new code.
	done(t, "the new code on the device whose tries were used up", check(parent, tvDevice, second))
	// Removed with the code it was changed to: null, and then there is none.
	done(t, "a removal with the new code", call(http.MethodPut, lockRoute, parent, map[string]any{"code": nil, "current": second, "device": phoneDevice}))
	refusedAs(t, "a check after the removal", check(parent, phoneDevice, second), http.StatusConflict, "no_code")

	for _, said := range append(answers, logged.String()) {
		for _, secret := range []string{first, second, guess, "$2a$", "$2b$"} {
			if strings.Contains(said, secret) {
				t.Errorf("an answer or the log says %q: %.200s", secret, said)
			}
		}
	}
}

// Against Postgres: a sign-in at most 5 minutes old stands in for the
// current code, by the token's auth_time: not by when the token was issued,
// so a token an app renewed is no fresher than its sign-in; not without the
// claim, with one that is no number, or with one more than a minute after
// now; one up to a minute after it, an issuer's clock that runs ahead,
// counts as now. A current code that is sent is checked all the same.
func TestPC13AFreshSignInStandsInForTheCurrentCode(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	const sub = "parent-1"
	put := func(header http.Header, fields map[string]any) *httptest.ResponseRecorder {
		fields["device"] = tvDevice
		return send(h, http.MethodPut, lockRoute, header, lockJSON(fields))
	}
	// A first code takes no fresh sign-in: this one is an hour old.
	done(t, "a first code", put(signedIn(t, is, sub, time.Hour), map[string]any{"code": "1234"}))

	now := time.Now().Unix()
	for what, header := range map[string]http.Header{
		"no auth_time, the token issued now": bearerWith(t, is, sub, nil),
		"a sign-in 5 minutes 30 old":         signedIn(t, is, sub, 5*time.Minute+30*time.Second),
		"a sign-in an hour old":              signedIn(t, is, sub, time.Hour),
		"a sign-in a month old":              signedIn(t, is, sub, 30*24*time.Hour),
		"a sign-in 10 minutes from now":      signedIn(t, is, sub, -10*time.Minute),
		"a sign-in 90 seconds from now":      signedIn(t, is, sub, -90*time.Second),
		"an auth_time in milliseconds":       withAuthTime(t, is, sub, now*1000),
		"an auth_time as a string":           withAuthTime(t, is, sub, strconv.FormatInt(now, 10)),
		"an auth_time of null":               withAuthTime(t, is, sub, json.RawMessage("null")),
		"an auth_time of true":               withAuthTime(t, is, sub, true),
		"an auth_time of 0":                  withAuthTime(t, is, sub, 0),
		"an auth_time below 0":               withAuthTime(t, is, sub, -now),
		"an auth_time in a list":             withAuthTime(t, is, sub, []int64{now}),
	} {
		for change, to := range map[string]any{"a change": "5678", "a removal": nil} {
			refusedAs(t, change+" with "+what, put(header, map[string]any{"code": to}), http.StatusForbidden, "current_needed")
		}
	}
	// Nothing changed, and none of them was a try.
	fresh := signedIn(t, is, sub, 4*time.Minute+30*time.Second)
	if values := refusedAs(t, "a wrong current code with a fresh sign-in", put(fresh, map[string]any{"code": "5678", "current": "0000"}),
		http.StatusForbidden, "wrong_code"); values["triesLeft"] != float64(4) {
		t.Errorf("a wrong current code with a fresh sign-in: %v tries left, want 4", values["triesLeft"])
	}

	done(t, "a change with a sign-in 4 minutes 30 old", put(fresh, map[string]any{"code": "5678"}))
	w := send(h, http.MethodPost, lockCheckRoute, bearerWith(t, is, sub, nil), lockJSON(map[string]any{"code": "5678", "device": phoneDevice}))
	done(t, "the code it was changed to", w)
	done(t, "a removal with a sign-in 30 seconds from now", put(signedIn(t, is, sub, -30*time.Second), map[string]any{"code": nil}))
	refusedAs(t, "a check after the removal", send(h, http.MethodPost, lockCheckRoute, bearerWith(t, is, sub, nil),
		lockJSON(map[string]any{"code": "5678", "device": phoneDevice})), http.StatusConflict, "no_code")
}

// Against Postgres: the wrong tries of all an account's devices are counted
// together. Of 14 wrong codes sent at the same moment, each from a device
// its caller made up, ten are taken: nine answer 403 with the tries left,
// the tenth and the four not taken 429 locked. Then no try is taken from
// any device of the account, a right code from a fifteenth neither. A fresh
// sign-in still sets a new code, which that device then opens with.
func TestPC13TenWrongCodesOverMadeUpDevicesLockTheAccount(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	const sub = "parent-1"
	parent := bearerWith(t, is, sub, nil)
	madeUp := func(i int) string { return fmt.Sprintf("%032x", 0xabcdef00+i) }
	check := func(device, c string) *httptest.ResponseRecorder {
		return sendLock(h, http.MethodPost, lockCheckRoute, parent, lockJSON(map[string]any{"code": c, "device": device}))
	}
	done(t, "a first code", send(h, http.MethodPut, lockRoute, parent, lockJSON(map[string]any{"code": "482913", "device": tvDevice})))

	atOnce := make([]*httptest.ResponseRecorder, 14)
	var wg sync.WaitGroup
	for i := range atOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			atOnce[i] = check(madeUp(i), "0000")
		}()
	}
	wg.Wait()
	var left []int
	lockedOut := 0
	for _, w := range atOnce {
		if w.Code == http.StatusTooManyRequests {
			refusedAs(t, "the tenth wrong code, or one past it", w, http.StatusTooManyRequests, "locked")
			lockedOut++
			continue
		}
		values := refusedAs(t, "a wrong code from a device made up for it", w, http.StatusForbidden, "wrong_code")
		n, _ := values["triesLeft"].(float64)
		left = append(left, int(n))
	}
	sort.Ints(left)
	if fmt.Sprint(left) != "[1 2 3 4 4 4 4 4 4]" || lockedOut != 5 {
		t.Fatalf("14 wrong codes at once from 14 devices: %v tries left, %d answered locked; want nine, 1 to 4 left, and 5 locked", left, lockedOut)
	}

	// No try from any device of the account: a fifteenth, with the right
	// code, waits the account's 15 minutes.
	w := check(madeUp(14), "482913")
	values := refusedAs(t, "the right code from a fifteenth device", w, http.StatusTooManyRequests, "locked")
	seconds, _ := values["retryAfterSeconds"].(float64)
	if seconds < 14*60 || seconds > 15*60 || w.Header().Get("Retry-After") != strconv.Itoa(int(seconds)) {
		t.Errorf("the right code from a fifteenth device: %s, Retry-After %q; want 15 minutes in both", w.Body, w.Header().Get("Retry-After"))
	}
	refusedAs(t, "a change with the current code", send(h, http.MethodPut, lockRoute, parent,
		lockJSON(map[string]any{"code": "2468", "current": "482913", "device": madeUp(14)})), http.StatusTooManyRequests, "locked")

	// A fresh sign-in takes no try: it sets a new code, and every count of
	// the account is over.
	done(t, "a new code by a fresh sign-in", send(h, http.MethodPut, lockRoute, signedIn(t, is, sub, time.Minute),
		lockJSON(map[string]any{"code": "2468", "device": madeUp(14)})))
	done(t, "the new code from the fifteenth device", check(madeUp(14), "2468"))
}

// The lock's routes take the bearer in the Authorization header alone: the
// deprecated ?token= of the other routes is refused with 401, as it is where
// an account is deleted, also where a header came with it, and nothing is
// set, checked, told or cleared.
func TestPC13TheLockRoutesTakeNoBearerInTheURL(t *testing.T) {
	is := newIssuer(t)
	// Without a database: a request that is let through answers 503.
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	person := is.tokenWith(t, "parent-1", "chino", realm("zaentrum-user"))
	admin := is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin"))
	header := func(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }
	body := lockJSON(map[string]any{"code": "1234", "device": tvDevice})

	// The bearer in the URL is taken where it is still allowed.
	if w := do(h, http.MethodGet, "/api/v1/me?token="+person, nil); w.Code != http.StatusOK {
		t.Fatalf("the deprecated ?token= on another route: %d %s, want it taken", w.Code, w.Body)
	}
	for what, w := range map[string]*httptest.ResponseRecorder{
		"a change":                      send(h, http.MethodPut, lockRoute+"?token="+person, nil, body),
		"a check":                       send(h, http.MethodPost, lockCheckRoute+"?token="+person, nil, body),
		"an admin's look":               do(h, http.MethodGet, accountLockRoute("parent-1")+"?token="+admin, nil),
		"an admin's clearing":           do(h, http.MethodDelete, accountLockRoute("parent-1")+"?token="+admin, nil),
		"a change, a header too":        send(h, http.MethodPut, lockRoute+"?token="+person, header(person), body),
		"a check, a header too":         send(h, http.MethodPost, lockCheckRoute+"?token="+person, header(person), body),
		"an admin's look, a header too": do(h, http.MethodGet, accountLockRoute("parent-1")+"?token="+admin, header(admin)),
		"a check, an empty token":       send(h, http.MethodPost, lockCheckRoute+"?token=", header(person), body),
	} {
		if w.Code != http.StatusUnauthorized || w.Body.String() != errBearerInURL+"\n" {
			t.Errorf("%s with the bearer in the URL: %d %q, want 401 %q", what, w.Code, w.Body, errBearerInURL)
		}
		if strings.Contains(w.Body.String(), person) || strings.Contains(w.Body.String(), admin) {
			t.Errorf("%s: the answer says the bearer", what)
		}
	}
	// In the header they are let through.
	for what, w := range map[string]*httptest.ResponseRecorder{
		"a change":        send(h, http.MethodPut, lockRoute, header(person), body),
		"an admin's look": do(h, http.MethodGet, accountLockRoute("parent-1"), header(admin)),
	} {
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with the bearer in the header: %d %s, want it let through (503 without a database)", what, w.Code, w.Body)
		}
	}
}

// Against Postgres: an admin is told whether an account has a code and since
// when, and nothing else of it, and clears it, also where there is none.
func TestPC13AnAdminSeesWhetherACodeIsSetAndClearsIt(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin", "zaentrum-user"))}}
	kid := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", realm("zaentrum-user"))}}
	began := time.Now()
	done(t, "a first code", send(h, http.MethodPut, lockRoute, kid, lockJSON(map[string]any{"code": "482913", "device": tvDevice})))

	w := do(h, http.MethodGet, accountLockRoute("kid-1"), admin)
	var fields map[string]json.RawMessage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &fields) != nil || len(fields) != 2 || string(fields["set"]) != "true" {
		t.Fatalf("an account with a code: %d %s, want set and setAt alone", w.Code, w.Body)
	}
	var setAt string
	_ = json.Unmarshal(fields["setAt"], &setAt)
	at, err := time.Parse(time.RFC3339, setAt)
	if err != nil || !strings.HasSuffix(setAt, "Z") || at.Before(began.Add(-time.Minute)) || at.After(time.Now().Add(time.Minute)) {
		t.Errorf("setAt %q, %v; want just now, in UTC", setAt, err)
	}
	if strings.Contains(w.Body.String(), "482913") || strings.Contains(w.Body.String(), "$2") {
		t.Errorf("an admin's look says more than whether a code is set: %s", w.Body)
	}
	if w := do(h, http.MethodGet, accountLockRoute("parent-1"), admin); w.Code != http.StatusOK || w.Body.String() != `{"set":false}`+"\n" {
		t.Errorf("an account without a code: %d %q", w.Code, w.Body)
	}

	// A user is told nothing and clears nothing.
	if w := do(h, http.MethodDelete, accountLockRoute("kid-1"), kid); w.Code != http.StatusForbidden {
		t.Errorf("a user's clearing: %d", w.Code)
	}
	if w := do(h, http.MethodGet, accountLockRoute("kid-1"), admin); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"set":true`) {
		t.Errorf("after a user's clearing: %d %s", w.Code, w.Body)
	}
	for range 2 {
		done(t, "an admin's clearing", do(h, http.MethodDelete, accountLockRoute("kid-1"), admin))
		if w := do(h, http.MethodGet, accountLockRoute("kid-1"), admin); w.Body.String() != `{"set":false}`+"\n" {
			t.Errorf("after an admin's clearing: %d %q", w.Code, w.Body)
		}
	}
	done(t, "clearing an account without a code", do(h, http.MethodDelete, accountLockRoute("parent-1"), admin))
	refusedAs(t, "the person's check after the clearing", send(h, http.MethodPost, lockCheckRoute, kid,
		lockJSON(map[string]any{"code": "482913", "device": tvDevice})), http.StatusConflict, "no_code")
}

// Against Postgres: an admin's route names the account by its subject as it
// is, also where the caller escaped an @ or a colon in the path: the code of
// that account is told and cleared, not that of an account whose subject is
// the escaped text. A subject that holds a % itself is not unescaped twice.
func TestPC13AnAdminNamesAnAccountByItsSubjectAsItIs(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin"))}}
	// Two accounts: one whose subject holds colons and an @, and one whose
	// subject is that one's escaped text, % and all.
	const sub, escapedText = "f:9:kid@1", "f:9:kid%401"
	bearers := map[string]http.Header{}
	for _, s := range []string{sub, escapedText} {
		bearers[s] = bearerWith(t, is, s, nil)
		done(t, "a first code", send(h, http.MethodPut, lockRoute, bearers[s], lockJSON(map[string]any{"code": "482913", "device": tvDevice})))
	}
	set := func(path string) bool {
		t.Helper()
		w := do(h, http.MethodGet, "/api/v1/admin/accounts/"+path+"/lock", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("an admin's look at %s: %d %s", path, w.Code, w.Body)
		}
		return answer(t, w)["set"] == true
	}
	// The paths that name the first account, and those that name the second.
	first := []string{"f:9:kid@1", "f%3A9%3Akid%401", "f:9:kid%401", "f%3a9%3akid@1"}
	second := []string{"f:9:kid%25401", "f%3A9%3Akid%25401"}

	// Cleared by its escaped path: the first account's code is gone, by
	// every path that names it, and the second's is there.
	done(t, "an admin's clearing, the subject escaped", do(h, http.MethodDelete, "/api/v1/admin/accounts/f%3A9%3Akid%401/lock", admin))
	for _, path := range first {
		if set(path) {
			t.Errorf("the account %s, looked at as %s, has a code after its clearing", sub, path)
		}
	}
	for _, path := range second {
		if !set(path) {
			t.Errorf("the account %s, looked at as %s, lost its code to the clearing of %s", escapedText, path, sub)
		}
	}
	refusedAs(t, "the person's check after the clearing", send(h, http.MethodPost, lockCheckRoute, bearers[sub],
		lockJSON(map[string]any{"code": "482913", "device": tvDevice})), http.StatusConflict, "no_code")

	// And the second by its own.
	done(t, "an admin's clearing, a % of the subject's own escaped", do(h, http.MethodDelete, "/api/v1/admin/accounts/f:9:kid%25401/lock", admin))
	for _, path := range second {
		if set(path) {
			t.Errorf("the account %s, looked at as %s, has a code after its clearing", escapedText, path)
		}
	}
}

// A request that found every hash's slot taken for as long as it waited
// answers 503 "account lock busy" with Retry-After: 1, as plain text; that
// no try is taken then and nothing changes has its test beside the store.
func TestPC13ABusyLockAnswers503(t *testing.T) {
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, lockCheckRoute, nil),
		httptest.NewRequest(http.MethodPut, lockRoute, nil),
	} {
		w := httptest.NewRecorder()
		lockAnswer(w, r, fmt.Errorf("checking the code: %w", store.ErrLockBusy))
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != errLockBusy+"\n" || w.Header().Get("Retry-After") != "1" {
			t.Errorf("%s %s: %d %q, Retry-After %q; want 503 %q, 1", r.Method, r.URL.Path, w.Code, w.Body, w.Header().Get("Retry-After"), errLockBusy)
		}
	}
}

// Against Postgres: the code is deleted with the account by the person's
// own deletion, and nobody else's; an admin's deletion, which portal-api
// asks for before it deletes the account, keeps it until the account is gone
// (the store's TestAnAdminsDeletionKeepsTheCodeUntilTheAccountIsGone).
// After either nothing more is kept or checked for the account, and where
// portal-api has the admin's deletion forgotten, the person, who still has
// their account, has its code.
func TestPC13TheCodeIsDeletedWithTheAccount(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := accountRouter(t, is, fp.URL, deletionToken, st)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin"))}}
	people := map[string]http.Header{}
	for _, sub := range []string{"kid-1", "parent-1", "guest-1"} {
		people[sub] = http.Header{"Authorization": {"Bearer " + is.tokenWith(t, sub, "chino", realm("zaentrum-user"))}}
		done(t, "a first code", send(h, http.MethodPut, lockRoute, people[sub], lockJSON(map[string]any{"code": "482913", "device": tvDevice})))
	}
	set := func(sub string) bool {
		t.Helper()
		w := do(h, http.MethodGet, accountLockRoute(sub), admin)
		if w.Code != http.StatusOK {
			t.Fatalf("an admin's look at %s: %d %s", sub, w.Code, w.Body)
		}
		return answer(t, w)["set"] == true
	}

	// The person deletes their own account.
	if w := do(h, http.MethodDelete, "/api/v1/me", people["kid-1"]); w.Code != http.StatusOK {
		t.Fatalf("a person's deletion: %d %s", w.Code, w.Body)
	}
	// An admin deletes one, through portal-api.
	withToken := admin.Clone()
	withToken.Set(portal.DeletionHeader, deletionToken)
	w := do(h, http.MethodDelete, "/api/v1/admin/accounts/parent-1/data", withToken)
	deletion, _ := answer(t, w)["deletion"].(string)
	if w.Code != http.StatusOK || deletion == "" {
		t.Fatalf("an admin's deletion: %d %s", w.Code, w.Body)
	}
	if set("kid-1") {
		t.Error("a code is kept of an account its person deleted")
	}
	if !set("parent-1") {
		t.Error("an admin's deletion took the code before the account was gone")
	}
	if !set("guest-1") {
		t.Error("another account's code went with them")
	}
	for _, sub := range []string{"kid-1", "parent-1"} {
		for what, w := range map[string]*httptest.ResponseRecorder{
			"a removal": send(h, http.MethodPut, lockRoute, people[sub], lockJSON(map[string]any{"code": nil, "device": tvDevice})),
			"a check":   send(h, http.MethodPost, lockCheckRoute, people[sub], lockJSON(map[string]any{"code": "482913", "device": tvDevice})),
		} {
			if w.Code != http.StatusUnauthorized || w.Body.String() != accountDeletedAnswer {
				t.Errorf("%s for the deleted %s: %d %q, want 401 account_deleted", what, sub, w.Code, w.Body)
			}
		}
	}
	// portal-api could not delete the account, and has the deletion
	// forgotten: the person checks their code as before.
	if w := do(h, http.MethodDelete, "/api/v1/admin/accounts/parent-1/deleted?deletion="+deletion, withToken); w.Code != http.StatusNoContent {
		t.Fatalf("the admin's deletion, forgotten: %d %s", w.Code, w.Body)
	}
	done(t, "the code checked after the deletion was forgotten", send(h, http.MethodPost, lockCheckRoute, people["parent-1"],
		lockJSON(map[string]any{"code": "482913", "device": tvDevice})))
	done(t, "an admin clearing a deleted account's code", do(h, http.MethodDelete, accountLockRoute("kid-1"), admin))
}

// Against Postgres: a failure of the database answers the lock's routes 500
// with the fixed line, and neither the answer nor the line logged says the
// code that was sent.
func TestPC13ADatabaseErrorSaysNothingOfTheCode(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	logged := levelled(t)
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin"))}}
	person := bearerWith(t, is, "parent-1", nil)
	st.Close() // every read and write of the store fails from now on

	for what, w := range map[string]*httptest.ResponseRecorder{
		"a change":            send(h, http.MethodPut, lockRoute, person, lockJSON(map[string]any{"code": "48291357", "current": "13572468", "device": tvDevice})),
		"a check":             send(h, http.MethodPost, lockCheckRoute, person, lockJSON(map[string]any{"code": "48291357", "device": tvDevice})),
		"an admin's look":     do(h, http.MethodGet, accountLockRoute("parent-1"), admin),
		"an admin's clearing": do(h, http.MethodDelete, accountLockRoute("parent-1"), admin),
	} {
		if w.Code != http.StatusInternalServerError || w.Body.String() != errDatabase+"\n" {
			t.Errorf("%s: %d %q, want 500 %q", what, w.Code, w.Body, errDatabase)
		}
	}
	if n := strings.Count(logged.String(), "the database failed"); n != 4 {
		t.Errorf("%d failures logged, want 4: %s", n, logged)
	}
	for _, secret := range []string{"48291357", "13572468"} {
		if strings.Contains(logged.String(), secret) {
			t.Errorf("the log says the code %s: %s", secret, logged)
		}
	}
}

// openapi.yaml documents the lock: its four operations, their codes, the
// 429's Retry-After, the 401 of a bearer in the URL and the 503 of a server
// without a database.
func TestPC13OpenAPIDocumentsTheLock(t *testing.T) {
	doc := string(openapi)
	put := yamlBlock(yamlBlock(doc, "  /v1/me/lock:"), "    put:")
	check := yamlBlock(yamlBlock(doc, "  /v1/me/lock/check:"), "    post:")
	admin := yamlBlock(doc, "  /v1/admin/accounts/{sub}/lock:")
	for what, c := range map[string]struct {
		op   string
		want []string
	}{
		"PUT /v1/me/lock":                      {put, []string{`"204":`, `"400":`, `"403":`, `"429":`, `"503":`, "LockChange", "LockRefusal", "LockedOut", "LockUnauthorized"}},
		"POST /v1/me/lock/check":               {check, []string{`"204":`, `"400":`, `"403":`, `"409":`, `"429":`, `"503":`, "LockCheck", "LockRefusal", "LockedOut", "LockUnauthorized"}},
		"GET /v1/admin/accounts/{sub}/lock":    {yamlBlock(admin, "    get:"), []string{`"200":`, `"403":`, `"503":`, "LockSet"}},
		"DELETE /v1/admin/accounts/{sub}/lock": {yamlBlock(admin, "    delete:"), []string{`"204":`, `"403":`, `"503":`}},
		"the refusals' codes":                  {yamlBlock(doc, "    LockRefusal:"), []string{"enum: [code_form, wrong_code, locked, no_code, current_needed]", "required: [error, detail]", "triesLeft", "retryAfterSeconds"}},
		"the response of a device held":        {yamlBlock(yamlBlock(doc, "  responses:"), "    LockedOut:"), []string{"Retry-After:", "LockRefusal"}},
		"the 401 of a bearer in the URL":       {yamlBlock(yamlBlock(doc, "  responses:"), "    LockUnauthorized:"), []string{"?token=", "AccountDeleted"}},
		"the 503 of a busy lock, a change's":   {put, []string{"account lock busy", "Retry-After:"}},
		"the 503 of a busy lock, a check's":    {check, []string{"account lock busy", "Retry-After:"}},
		"what an admin is told":                {yamlBlock(doc, "    LockSet:"), []string{"required: [set]", "setAt"}},
		"the body of a change":                 {yamlBlock(doc, "    LockChange:"), []string{"required: [code, device]", "current", "nullable: true"}},
		"the body of a check":                  {yamlBlock(doc, "    LockCheck:"), []string{"required: [code, device]"}},
	} {
		for _, want := range c.want {
			if !strings.Contains(c.op, want) {
				t.Errorf("%s in openapi.yaml lacks %s", what, want)
			}
		}
	}
}
