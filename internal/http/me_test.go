package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// P.C4: chino-api reads the five rights from every bearer, says them in
// GET /api/v1/me with the account's id, name and whether it has a code, and
// puts a mark for each right into the stream pass, the cap's last
// (people.md, What chino-api does with them).

// mia's claims: every right, each of the type the realm gives it.
var mia = map[string]any{
	"name":        "Mia",
	"libraries":   []string{"kids", "shows"},
	"max_rating":  12,
	"downloads":   false,
	"max_height":  1080,
	"max_streams": 2,
}

// me is what GET /api/v1/me answers the bearer of is for sub with claims,
// decoded; it fails t unless the answer is 200 and JSON.
func me(t *testing.T, h http.Handler, is *issuer, sub string, claims map[string]any) map[string]any {
	t.Helper()
	w := do(h, http.MethodGet, "/api/v1/me",
		http.Header{"Authorization": {"Bearer " + is.tokenWith(t, sub, "chino", claims)}})
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET /me with %v: %d %q %s, want 200 and JSON", claims, w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	return answer(t, w)
}

// jsonOf is v as JSON decodes it, to compare with an answer.
func jsonOf(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// noRights is what GET /api/v1/me says of a person the bearer limits in
// nothing: every right null, downloads true.
var noRights = map[string]any{"libraries": nil, "maxRating": nil, "downloads": true, "maxHeight": nil, "maxStreams": nil}

// with is noRights with the rights of set.
func with(set map[string]any) map[string]any {
	r := map[string]any{}
	for k, v := range noRights {
		r[k] = v
	}
	for k, v := range set {
		r[k] = v
	}
	return r
}

// Each claim is read with its type: libraries a list of library ids, the cap
// and the two limits whole numbers, downloads the value false; and /me says
// them, with the account's id and name, as the section draws it.
func TestPC4EachClaimIsReadWithItsType(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is)

	got := me(t, h, is, "5f0c-kid", mia)
	want := map[string]any{
		"sub":  "5f0c-kid",
		"name": "Mia",
		"rights": map[string]any{
			"libraries":  []any{"kids", "shows"},
			"maxRating":  12.0,
			"downloads":  false,
			"maxHeight":  1080.0,
			"maxStreams": 2.0,
		},
		"lock": map[string]any{"set": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET /me for every right:\n got %v\nwant %v", got, want)
	}

	for name, c := range map[string]struct {
		claims map[string]any
		rights map[string]any
	}{
		"one library":           {map[string]any{"libraries": []string{"kids-movies"}}, with(map[string]any{"libraries": []any{"kids-movies"}})},
		"a library id of 32":    {map[string]any{"libraries": []string{"a" + strings.Repeat("0", 31)}}, with(map[string]any{"libraries": []any{"a" + strings.Repeat("0", 31)}})},
		"downloads true":        {map[string]any{"downloads": true}, with(nil)},
		"downloads false":       {map[string]any{"downloads": false}, with(map[string]any{"downloads": false})},
		"max_height 480":        {map[string]any{"max_height": 480}, with(map[string]any{"maxHeight": 480.0})},
		"max_height 720":        {map[string]any{"max_height": 720}, with(map[string]any{"maxHeight": 720.0})},
		"max_height 2160":       {map[string]any{"max_height": 2160}, with(map[string]any{"maxHeight": 2160.0})},
		"max_height 1080.0":     {map[string]any{"max_height": json.RawMessage("1080.0")}, with(map[string]any{"maxHeight": 1080.0})},
		"max_streams 1":         {map[string]any{"max_streams": 1}, with(map[string]any{"maxStreams": 1.0})},
		"max_streams 10":        {map[string]any{"max_streams": 10}, with(map[string]any{"maxStreams": 10.0})},
		"max_streams 3.0":       {map[string]any{"max_streams": json.RawMessage("3.0")}, with(map[string]any{"maxStreams": 3.0})},
		"max_rating 0":          {map[string]any{"max_rating": 0}, with(map[string]any{"maxRating": 0.0})},
		"a name not in ASCII":   {map[string]any{"name": "Z\u00e9lie \u00d6"}, with(nil)},
		"the rights, no name":   {map[string]any{"max_streams": 1, "max_height": 720}, with(map[string]any{"maxStreams": 1.0, "maxHeight": 720.0})},
		"a claim of no right":   {map[string]any{"max_bitrate": 1}, with(nil)},
		"the name of a library": {map[string]any{"libraries": []string{"shows"}, "max_rating": 16}, with(map[string]any{"libraries": []any{"shows"}, "maxRating": 16.0})},
	} {
		got := me(t, h, is, "kid-1", c.claims)
		if !reflect.DeepEqual(got["rights"], c.rights) {
			t.Errorf("%s: rights %v, want %v", name, got["rights"], c.rights)
		}
	}
	if got := me(t, h, is, "kid-1", map[string]any{"name": "Z\u00e9lie \u00d6"}); got["name"] != "Z\u00e9lie \u00d6" {
		t.Errorf("a name not in ASCII: %v", got["name"])
	}
}

// A claim the bearer does not carry limits nothing: its right is null and
// downloads is true; a name it does not give is null; without a database
// the account has no code.
func TestPC4AMissingClaimLimitsNothing(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is)
	got := me(t, h, is, "parent-1", nil)
	want := map[string]any{"sub": "parent-1", "name": nil, "rights": noRights, "lock": map[string]any{"set": false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET /me without a claim:\n got %v\nwant %v", got, want)
	}
	for name, claims := range map[string]map[string]any{
		"a name of another type": {"name": 12},
		"an empty name":          {"name": ""},
	} {
		if got := me(t, h, is, "parent-1", claims); got["name"] != nil {
			t.Errorf("%s: name %v, want null", name, got["name"])
		}
	}
}

// A claim gone wrong counts as the strictest value, and is said once for
// each claim: libraries that are no list of library ids let no library
// through, downloads that is neither true nor false refuses downloads, a
// max_height that is none of the four counts as 480, a max_streams that is
// no whole number from 1 up counts as 1. (The cap's, as built, is
// TestTheStreamTokenCarriesTheBearersCap.)
func TestPC4AClaimGoneWrongCountsAsTheStrictestValue(t *testing.T) {
	logged := levelled(t)
	is := newIssuer(t)
	h := oidcRouter(t, is)
	cases := map[string][]any{
		"libraries": {
			"kids", "kids,shows", json.RawMessage("null"), []string{}, []any{"kids", 3}, []any{"kids", nil},
			[]string{"Kids"}, []string{"kids,shows"}, []string{"kids;max_rating=18"}, []string{"kids|1"},
			[]string{"7kids"}, []string{"-kids"}, []string{""}, []string{"a" + strings.Repeat("0", 32)},
			[]string{"k\u00efds"}, map[string]any{"kids": true}, true, 3,
		},
		"downloads": {"false", "true", 0, 1, json.RawMessage("null"), []bool{false}, map[string]any{}},
		"max_height": {
			"1080", 1000, 1440, 4320, 0, -480, 1080.5, json.RawMessage("null"), true, []int{1080}, 1e300,
			json.RawMessage("1080.0000000000001"), json.RawMessage("2160.0000000000001"),
		},
		"max_streams": {0, -1, 1.5, "2", json.RawMessage("null"), true, []int{2}, 1e300, map[string]any{},
			json.RawMessage("2.0000000000000001")},
	}
	want := map[string]map[string]any{
		"libraries":   with(map[string]any{"libraries": []any{}}),
		"downloads":   with(map[string]any{"downloads": false}),
		"max_height":  with(map[string]any{"maxHeight": 480.0}),
		"max_streams": with(map[string]any{"maxStreams": 1.0}),
	}
	for claim, values := range cases {
		for _, v := range values {
			got := me(t, h, is, "kid-1", map[string]any{claim: v})
			if !reflect.DeepEqual(got["rights"], want[claim]) {
				t.Errorf("%s %s: rights %v, want %v", claim, jsonText(t, v), got["rights"], want[claim])
			}
		}
		// Said once in the process (TestAClaimGoneWrongIsSaidOnceForEachClaim,
		// in internal/auth): here at most once, as a test before this one
		// may have said it already.
		if n := strings.Count(logged.String(), "a "+claim+" claim is not what the realm puts there"); n > 1 {
			t.Errorf("a %s claim gone wrong said %d times, want once at most:\n%s", claim, n, logged)
		}
	}
	// What is no limit stays one: true downloads nothing off.
	if got := me(t, h, is, "kid-1", map[string]any{"downloads": true}); !reflect.DeepEqual(got["rights"], noRights) {
		t.Errorf("downloads true: rights %v", got["rights"])
	}
}

// No stream pass is minted for a bearer whose subject holds a ";", which
// the pass would read back as another account with marks of its own, or a
// "|", which ends its user part: 403, as plain text, and no token. A
// subject as identity providers make them gets its pass as before.
func TestNoStreamPassForASubjectThatLooksLikeAMark(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is)
	logged := levelled(t)
	for _, sub := range []string{"x;libraries=kids", "x;max_rating=18", "a|b"} {
		w := do(h, http.MethodPost, "/api/v1/me/stream-token", bearerWith(t, is, sub, nil))
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "stream_token") {
			t.Errorf("%s: %d %s, want 403 and no token", sub, w.Code, w.Body)
		}
	}
	if n := strings.Count(logged.String(), "none is minted for a subject that holds a ; or a |"); n != 3 {
		t.Errorf("%d lines logged, want one for each of the 3:\n%s", n, logged)
	}
	if w := do(h, http.MethodPost, "/api/v1/me/stream-token", bearerWith(t, is, "0b6f3c2e-8a1d-4e5f-9c7b-2d4a6e8f0a1c", 12)); w.Code != http.StatusOK {
		t.Errorf("a subject of an identity provider: %d %s", w.Code, w.Body)
	}
}

// A person whose right libraries names 64 libraries gets a pass that names
// them, within auth.MaxPassLength; one whose right names 65 gets none: 403
// and the sentence that says why, as plain text, never a pass with one left
// out. A person without the right, every library, gets a pass.
func TestAStreamPassNamesAtMost64Libraries(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is)
	_ = levelled(t)
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("l%031d", i)
		}
		return out
	}
	mint := func(claims map[string]any) *httptest.ResponseRecorder {
		return do(h, http.MethodPost, "/api/v1/me/stream-token",
			http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", claims)}})
	}
	w := mint(map[string]any{"libraries": ids(64)})
	token, _ := answer(t, w)["stream_token"].(string)
	if w.Code != http.StatusOK || token == "" || len(token) > auth.MaxPassLength {
		t.Errorf("64 libraries: %d, a pass of %d bytes; want 200 and at most %d", w.Code, len(token), auth.MaxPassLength)
	}
	w = mint(map[string]any{"libraries": ids(65)})
	if w.Code != http.StatusForbidden || w.Body.String() != errPassLibraries+"\n" || strings.Contains(w.Body.String(), "stream_token") {
		t.Errorf("65 libraries: %d %q, want 403 %q", w.Code, w.Body, errPassLibraries)
	}
	if !strings.Contains(errPassLibraries, "more libraries than a stream pass can hold (64)") || !strings.Contains(errPassLibraries, "An admin can narrow its libraries") {
		t.Errorf("the sentence: %q", errPassLibraries)
	}
	if w := mint(nil); w.Code != http.StatusOK {
		t.Errorf("every library: %d %s", w.Code, w.Body)
	}
}

// POST /api/v1/me/stream-token is described, with what it answers: the
// pass, and 403 for a subject a pass cannot carry and for more libraries
// than a pass holds, the limit said.
func TestOpenAPIDescribesTheStreamToken(t *testing.T) {
	op := yamlBlock(yamlBlock(string(openapi), "  /v1/me/stream-token:"), "    post:")
	for _, want := range []string{"stream_token", "expires_at", `"401":`, `"403":`, `"503":`, "64 libraries", "255 bytes", "3,372 bytes"} {
		if !strings.Contains(op, want) {
			t.Errorf("POST /v1/me/stream-token in openapi.yaml lacks %q:\n%s", want, op)
		}
	}
}

// A value that may be null and is one of a list has null in its list, as
// strict validators of OpenAPI 3.0 ask: rights.maxHeight among them.
func TestPC4OpenAPIListsNullWhereAValueMayBeNull(t *testing.T) {
	seen := 0
	for i, line := range strings.Split(string(openapi), "\n") {
		start := strings.Index(line, "enum: [")
		if !strings.Contains(line, "nullable: true") || start < 0 {
			continue
		}
		seen++
		values := line[start+len("enum: [") : start+strings.IndexByte(line[start:], ']')]
		if !slices.Contains(strings.Split(strings.ReplaceAll(values, " ", ""), ","), "null") {
			t.Errorf("openapi.yaml, line %d: a value that may be null whose enum lacks null:\n%s", i+1, line)
		}
	}
	if seen == 0 {
		t.Error("openapi.yaml has no nullable value with an enum: rights.maxHeight is one")
	}
}

// jsonText is v as JSON, for a test's line.
func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// /me says whether the account has a code, and never the code; where the
// database fails it answers that, not a lock it could not read.
func TestPC4MeSaysWhetherTheAccountHasACode(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	logged := levelled(t)

	if got := me(t, h, is, "parent-1", nil); !reflect.DeepEqual(got["lock"], map[string]any{"set": false}) {
		t.Errorf("before a code: lock %v, want {set: false}", got["lock"])
	}
	parent := http.Header{"Authorization": {"Bearer " + is.token(t, "parent-1", "chino")}}
	done(t, "setting a code", sendLock(h, http.MethodPut, lockRoute, parent, lockJSON(map[string]any{"code": "482913", "device": tvDevice})))
	w := do(h, http.MethodGet, "/api/v1/me", parent)
	if got := answer(t, w); !reflect.DeepEqual(got["lock"], map[string]any{"set": true}) {
		t.Errorf("with a code: lock %v, want {set: true}", got["lock"])
	}
	if strings.Contains(w.Body.String(), "482913") {
		t.Errorf("GET /me says the code: %s", w.Body)
	}
	if got := me(t, h, is, "kid-1", mia); !reflect.DeepEqual(got["lock"], map[string]any{"set": false}) ||
		!reflect.DeepEqual(got["rights"], jsonOf(t, map[string]any{"libraries": []string{"kids", "shows"}, "maxRating": 12, "downloads": false, "maxHeight": 1080, "maxStreams": 2})) {
		t.Errorf("another account: %v", got)
	}
	done(t, "removing it", sendLock(h, http.MethodPut, lockRoute, parent, lockJSON(map[string]any{"code": nil, "current": "482913", "device": tvDevice})))
	if got := me(t, h, is, "parent-1", nil); !reflect.DeepEqual(got["lock"], map[string]any{"set": false}) {
		t.Errorf("after removing the code: lock %v, want {set: false}", got["lock"])
	}

	st.Close() // every read of the store fails from now on
	if w := do(h, http.MethodGet, "/api/v1/me", parent); w.Code != http.StatusInternalServerError || w.Body.String() != errDatabase+"\n" {
		t.Errorf("the database down: %d %q, want 500 %q", w.Code, w.Body, errDatabase)
	}
	if n := strings.Count(logged.String(), "the database failed"); n != 1 {
		t.Errorf("%d failures logged, want 1: %s", n, logged)
	}
}

// passUser is the user part of the stream pass POST /api/v1/me/stream-token
// mints for header: what chino-stream and katalog-manager read up to its
// first "|", after which the expiry follows.
func passUser(t *testing.T, h http.Handler, header http.Header) (user, pass string) {
	t.Helper()
	w := do(h, http.MethodPost, "/api/v1/me/stream-token", header)
	var body struct {
		Token string `json:"stream_token"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("POST /me/stream-token: %d %s", w.Code, w.Body)
	}
	payload, err := base64.RawURLEncoding.DecodeString(body.Token[:strings.IndexByte(body.Token, '.')])
	if err != nil {
		t.Fatal(err)
	}
	pipe := strings.IndexByte(string(payload), '|')
	if pipe < 1 {
		t.Fatalf("the pass %q has no expiry", payload)
	}
	return string(payload[:pipe]), body.Token
}

// The stream pass names the person and carries a mark for each of the
// libraries, the height and the cap the bearer gives them, in the section's
// order, the cap's last: ;libraries= and the ids joined by commas,
// ;max_height= and the height, ;max_rating= and the age; before them
// ;play=session where downloads are switched off (P.C7), and none for streams
// (P.C8 marks those). A claim gone wrong is marked as its
// strictest value; a person without such rights gets the pass of today. A
// request the pass authorizes is the person's, without the marks.
func TestPC4TheStreamPassCarriesTheLibrariesTheHeightAndTheCapLast(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is)
	for name, c := range map[string]struct {
		claims map[string]any
		user   string
	}{
		"every right":           {mia, "kid-1;play=session;libraries=kids,shows;max_height=1080;max_rating=12"},
		"no right":              {nil, "kid-1"},
		"a name alone":          {map[string]any{"name": "Mia"}, "kid-1"},
		"downloads true":        {map[string]any{"downloads": true}, "kid-1"},
		"downloads false":       {map[string]any{"downloads": false}, "kid-1;play=session"},
		"streams limited":       {map[string]any{"max_streams": 3}, "kid-1"},
		"both of them":          {map[string]any{"max_streams": 1, "downloads": false}, "kid-1;play=session"},
		"libraries":             {map[string]any{"libraries": []string{"kids-movies"}}, "kid-1;libraries=kids-movies"},
		"a height":              {map[string]any{"max_height": 720}, "kid-1;max_height=720"},
		"the cap, as built":     {map[string]any{"max_rating": 12}, "kid-1;max_rating=12"},
		"libraries and the cap": {map[string]any{"libraries": []string{"kids"}, "max_rating": 6}, "kid-1;libraries=kids;max_rating=6"},
		"a height and a limit":  {map[string]any{"max_height": 2160, "max_streams": 2}, "kid-1;max_height=2160"},
		"libraries gone wrong":  {map[string]any{"libraries": "kids"}, "kid-1;libraries="},
		"a height gone wrong":   {map[string]any{"max_height": "1080"}, "kid-1;max_height=480"},
		"downloads gone wrong":  {map[string]any{"downloads": "false"}, "kid-1;play=session"},
		"streams gone wrong":    {map[string]any{"max_streams": 0}, "kid-1"},
	} {
		user, _ := passUser(t, h, http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", c.claims)}})
		if user != c.user {
			t.Errorf("%s: the pass's user part %q, want %q", name, user, c.user)
		}
		// katalog-manager reads the cap after the last mark and the rest
		// as the account's id: the cap's mark is last.
		if i := strings.LastIndex(user, ";max_rating="); i >= 0 && strings.Contains(user[i+1:], ";") {
			t.Errorf("%s: a mark after the cap's: %q", name, user)
		}
	}

	// A request the pass authorizes is the person's: the telemetry beacon
	// writes the account's id, not the marks.
	var telemetry bytes.Buffer
	log.SetOutput(&telemetry)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	_, pass := passUser(t, h, http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", mia)}})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/play/events?stream="+pass,
		strings.NewReader(`{"sessionId":"s1","events":[{"ts":1,"kind":"play","itemId":"i1"}]}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || !strings.Contains(telemetry.String(), `"user":"kid-1"`) || strings.Contains(telemetry.String(), "libraries=") {
		t.Errorf("POST /play/events with the pass: %d, telemetry %s", w.Code, telemetry.String())
	}
}

// A bearer of another issuer, or made for another audience, is refused as
// before, whatever rights it carries: /me and the pass answer 401, and
// nothing of its claims is said. The same claims from the issuer and for
// the audience chino-api takes are read.
func TestPC4ATokenOfAnotherIssuerOrAudienceIsRefused(t *testing.T) {
	is := newIssuer(t)
	other := newIssuer(t)
	h := oidcRouter(t, is)
	if got := me(t, h, is, "kid-1", mia); got["name"] != "Mia" || !reflect.DeepEqual(got["rights"],
		jsonOf(t, map[string]any{"libraries": []string{"kids", "shows"}, "maxRating": 12, "downloads": false, "maxHeight": 1080, "maxStreams": 2})) {
		t.Errorf("the issuer's bearer for chino: %v", got)
	}
	for name, c := range map[string]struct {
		token, answer string
	}{
		"another issuer":                  {other.tokenWith(t, "kid-1", "chino", mia), "invalid token\n"},
		"another issuer, naming this one": {other.tokenWith(t, "kid-1", "chino", map[string]any{"iss": is.URL, "libraries": []string{"kids"}}), "invalid token\n"},
		"another audience":                {is.tokenWith(t, "kid-1", "chino-web", mia), "invalid token: wrong audience\n"},
		"another audience, a cap of 21":   {is.tokenWith(t, "kid-1", "katalog", map[string]any{"max_rating": 21}), "invalid token: wrong audience\n"},
		"expired":                         {is.tokenWith(t, "kid-1", "chino", map[string]any{"exp": time.Now().Add(-time.Hour).Unix(), "max_rating": 12}), "invalid token\n"},
	} {
		header := http.Header{"Authorization": {"Bearer " + c.token}}
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/me"},
			{http.MethodPost, "/api/v1/me/stream-token"},
		} {
			w := do(h, route.method, route.path, header)
			if w.Code != http.StatusUnauthorized || w.Body.String() != c.answer {
				t.Errorf("%s, %s %s: %d %q, want 401 %q", name, route.method, route.path, w.Code, w.Body, c.answer)
			}
		}
	}
}
