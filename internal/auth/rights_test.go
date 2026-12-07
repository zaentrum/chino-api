package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// P.C4: the five rights read from every bearer, a claim gone wrong counted
// as the strictest value, and the stream pass with a mark for each right,
// the cap's last (people.md, What chino-api does with them).

func intp(n int) *int { return &n }

// claimsJSON is claims as a token's claims are read, each as JSON.
func claimsJSON(t *testing.T, claims string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(claims), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// strictest are the rights of a token whose five claims all went wrong.
var strictest = Rights{Libraries: []string{}, MaxRating: intp(0), NoDownloads: true, MaxHeight: intp(480), MaxStreams: intp(1)}

// Each claim is read with its type; one the token does not carry limits
// nothing; one gone wrong is the strictest value.
func TestPC4TheRightsAreReadFromTheClaims(t *testing.T) {
	for claims, want := range map[string]Rights{
		`{}`: {},
		`{"libraries":["kids","shows"],"max_rating":12,"downloads":false,"max_height":1080,"max_streams":2}`: {
			Libraries: []string{"kids", "shows"}, MaxRating: intp(12), NoDownloads: true, MaxHeight: intp(1080), MaxStreams: intp(2)},
		`{"libraries":["kids-movies"]}`:        {Libraries: []string{"kids-movies"}},
		`{"downloads":true}`:                   {},
		`{"downloads":false}`:                  {NoDownloads: true},
		`{"max_height":480}`:                   {MaxHeight: intp(480)},
		`{"max_height":720}`:                   {MaxHeight: intp(720)},
		`{"max_height":2160.0}`:                {MaxHeight: intp(2160)},
		`{"max_streams":1}`:                    {MaxStreams: intp(1)},
		`{"max_streams":10}`:                   {MaxStreams: intp(10)},
		`{"max_streams":11}`:                   {MaxStreams: intp(11)}, // a whole number from 1 up
		`{"max_rating":0}`:                     {MaxRating: intp(0)},
		`{"name":"Mia","sub":"kid-1"}`:         {},
		`{"libraries":"kids"}`:                 {Libraries: []string{}},
		`{"libraries":"kids,shows"}`:           {Libraries: []string{}},
		`{"libraries":[]}`:                     {Libraries: []string{}},
		`{"libraries":null}`:                   {Libraries: []string{}},
		`{"libraries":["kids",3]}`:             {Libraries: []string{}},
		`{"libraries":["kids",null]}`:          {Libraries: []string{}},
		`{"libraries":["kids","Shows"]}`:       {Libraries: []string{}},
		`{"libraries":["kids,shows"]}`:         {Libraries: []string{}},
		`{"libraries":["kids;x"]}`:             {Libraries: []string{}},
		`{"libraries":["kids|1"]}`:             {Libraries: []string{}},
		`{"libraries":["1kids"]}`:              {Libraries: []string{}},
		`{"libraries":["k\u00efds"]}`:          {Libraries: []string{}},
		`{"libraries":{"kids":true}}`:          {Libraries: []string{}},
		`{"downloads":"false"}`:                {NoDownloads: true},
		`{"downloads":"true"}`:                 {NoDownloads: true},
		`{"downloads":0}`:                      {NoDownloads: true},
		`{"downloads":1}`:                      {NoDownloads: true},
		`{"downloads":null}`:                   {NoDownloads: true},
		`{"max_height":"1080"}`:                {MaxHeight: intp(480)},
		`{"max_height":1000}`:                  {MaxHeight: intp(480)},
		`{"max_height":1080.5}`:                {MaxHeight: intp(480)},
		`{"max_height":null}`:                  {MaxHeight: intp(480)},
		`{"max_height":-1080}`:                 {MaxHeight: intp(480)},
		`{"max_streams":0}`:                    {MaxStreams: intp(1)},
		`{"max_streams":-2}`:                   {MaxStreams: intp(1)},
		`{"max_streams":2.5}`:                  {MaxStreams: intp(1)},
		`{"max_streams":"2"}`:                  {MaxStreams: intp(1)},
		`{"max_streams":null}`:                 {MaxStreams: intp(1)},
		`{"max_streams":1e300}`:                {MaxStreams: intp(1)},
		`{"max_rating":"12","downloads":true}`: {MaxRating: intp(0)},
	} {
		if got := rightsOf(claimsJSON(t, claims), true, "kid-1"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", claims, got, want)
		}
	}
	if got := rightsOf(nil, false, "kid-1"); !reflect.DeepEqual(got, strictest) {
		t.Errorf("claims that could not be read: %+v, want the strictest %+v", got, strictest)
	}
	for claims, want := range map[string]string{`{"name":"Mia"}`: "Mia", `{}`: "", `{"name":12}`: "", `{"name":null}`: "", `{"name":["Mia"]}`: ""} {
		if got := nameIn(claimsJSON(t, claims)); got != want {
			t.Errorf("the name of %s: %q, want %q", claims, got, want)
		}
	}
}

// passPayload is the user part of a pass, as chino-stream and
// katalog-manager read it: up to the first "|".
func passPayload(t *testing.T, token string) string {
	t.Helper()
	payload, err := base64.RawURLEncoding.DecodeString(token[:strings.IndexByte(token, '.')])
	if err != nil {
		t.Fatal(err)
	}
	return string(payload[:strings.IndexByte(string(payload), '|')])
}

// The pass names the person and carries a mark for each right they have,
// in the section's order, the cap's last; it reads back as the account's id
// and the rights it carries, signed. A mark whose value chino-api does not
// write counts as the strictest; a subject that holds a ";" stays whole.
func TestPC4APassCarriesAMarkForEachRightTheCapLast(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	all := Rights{Libraries: []string{"kids", "shows"}, MaxRating: intp(12), NoDownloads: true, MaxHeight: intp(1080), MaxStreams: intp(2)}
	for _, c := range []struct {
		name, sub string
		rights    Rights
		user      string
		back      Rights
	}{
		{"every right", "kid-1", all, "kid-1;play=session;libraries=kids,shows;max_height=1080;max_rating=12",
			Rights{Libraries: []string{"kids", "shows"}, MaxRating: intp(12), MaxHeight: intp(1080), PlaySession: true}},
		{"none", "user-1", Rights{}, "user-1", Rights{}},
		{"downloads off", "kid-1", Rights{NoDownloads: true}, "kid-1;play=session", Rights{PlaySession: true}},
		{"streams limited", "kid-1", Rights{MaxStreams: intp(1)}, "kid-1;play=session", Rights{PlaySession: true}},
		{"no library", "kid-1", Rights{Libraries: []string{}}, "kid-1;libraries=", Rights{Libraries: []string{}}},
		{"a height", "kid-1", Rights{MaxHeight: intp(480)}, "kid-1;max_height=480", Rights{MaxHeight: intp(480)}},
		{"the cap", "kid-1", Rights{MaxRating: intp(0)}, "kid-1;max_rating=0", Rights{MaxRating: intp(0)}},
		{"a subject with a ;", "odd;max_rating=99", Rights{MaxHeight: intp(720), MaxRating: intp(6)},
			"odd;max_rating=99;max_height=720;max_rating=6", Rights{MaxHeight: intp(720), MaxRating: intp(6)}},
		{"a subject with a ; alone", "a;b", Rights{}, "a;b", Rights{}},
	} {
		tok, _ := s.MintPass(c.sub, c.rights, time.Hour)
		if got := passPayload(t, tok); got != c.user {
			t.Errorf("%s: user part %q, want %q", c.name, got, c.user)
		}
		sub, back, err := s.VerifyPass(tok)
		if err != nil || sub != c.sub || !reflect.DeepEqual(back, c.back) {
			t.Errorf("%s: read back %q %+v (%v), want %q %+v", c.name, sub, back, err, c.sub, c.back)
		}
		if back.SessionNeeded() != c.rights.SessionNeeded() {
			t.Errorf("%s: a session needed %v, the bearer's %v", c.name, back.SessionNeeded(), c.rights.SessionNeeded())
		}
		// The pass of today reads as before: the subject and the cap.
		if sub, maxRating, err := s.VerifyCapped(tok); err != nil || sub != c.sub || !reflect.DeepEqual(maxRating, c.back.MaxRating) {
			t.Errorf("%s: VerifyCapped %q %v (%v)", c.name, sub, maxRating, err)
		}
	}

	// Marks of values chino-api does not write read as the strictest.
	for user, want := range map[string]Rights{
		"kid-1;max_height=999":        {MaxHeight: intp(480)},
		"kid-1;max_height=":           {MaxHeight: intp(480)},
		"kid-1;libraries=Kids":        {Libraries: []string{}},
		"kid-1;libraries=kids,,shows": {Libraries: []string{}},
		"kid-1;max_rating=x":          {MaxRating: intp(0)},
		"kid-1;max_rating=-3":         {MaxRating: intp(0)},
		"kid-1;play=sessions":         {},
	} {
		tok, _ := s.mint(user, time.Hour)
		_, got, err := s.VerifyPass(tok)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", user, got, want)
		}
	}

	// The marks are signed: changed, the pass is refused.
	tok, _ := s.MintPass("kid-1", Rights{Libraries: []string{"kids"}}, time.Hour)
	dot := strings.IndexByte(tok, '.')
	payload, _ := base64.RawURLEncoding.DecodeString(tok[:dot])
	forged := base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(payload), "=kids|", "=kids,adults|", 1))) + tok[dot:]
	if _, _, err := s.VerifyPass(forged); err == nil {
		t.Error("a pass whose libraries were changed was taken")
	}
}

// bearerWith is an Authorization header with an access token of is for sub
// with the claims extra adds.
func (is *testIssuer) bearerWith(t *testing.T, sub string, extra map[string]any) string {
	t.Helper()
	part := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return enc(b)
	}
	claims := map[string]any{"iss": is.URL, "sub": sub, "aud": "chino", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		claims[k] = v
	}
	signed := part(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + part(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, is.rsaKey, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + signed + "." + enc(sig)
}

// A request is its person's, with the rights and the name of its bearer, or
// with the rights its pass carries and no name.
func TestPC4ARequestHasTheRightsOfItsBearerOrItsPass(t *testing.T) {
	is := newTestIssuer(t)
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	v := NewVerifier(is.URL, "chino", true).WithStreamSigner(s)
	type seen struct {
		sub, name string
		rights    Rights
		capped    bool
		age       int
	}
	var got seen
	h := v.StreamMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub, _ := SubjectFromContext(r.Context())
		age, capped := MaxRatingFromContext(r.Context())
		got = seen{sub, NameFromContext(r.Context()), RightsFromContext(r.Context()), capped, age}
	}))
	ask := func(header, query string) seen {
		got = seen{}
		r := httptest.NewRequest(http.MethodGet, "/x"+query, nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		return got
	}

	bearer := is.bearerWith(t, "kid-1", map[string]any{"name": "Mia", "libraries": []string{"kids"},
		"max_rating": 12, "downloads": false, "max_height": 720, "max_streams": 2})
	want := seen{"kid-1", "Mia", Rights{Libraries: []string{"kids"}, MaxRating: intp(12), NoDownloads: true,
		MaxHeight: intp(720), MaxStreams: intp(2)}, true, 12}
	if g := ask(bearer, ""); !reflect.DeepEqual(g, want) {
		t.Errorf("the bearer: %+v, want %+v", g, want)
	}
	if g := ask(is.bearerWith(t, "parent-1", nil), ""); !reflect.DeepEqual(g, seen{sub: "parent-1"}) {
		t.Errorf("a bearer without rights: %+v", g)
	}

	pass, _ := s.MintPass("kid-1", want.rights, time.Hour)
	wantPass := seen{"kid-1", "", Rights{Libraries: []string{"kids"}, MaxRating: intp(12), MaxHeight: intp(720),
		PlaySession: true}, true, 12}
	if g := ask("", "?stream="+pass); !reflect.DeepEqual(g, wantPass) {
		t.Errorf("the pass: %+v, want %+v", g, wantPass)
	}
	plain, _ := s.Mint("user-1", time.Hour)
	if g := ask("", "?stream="+plain); !reflect.DeepEqual(g, seen{sub: "user-1"}) {
		t.Errorf("a pass without marks: %+v", g)
	}
	// With OIDC off a request has no rights.
	off := NewVerifier(is.URL, "chino", false).Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = seen{rights: RightsFromContext(r.Context())}
	}))
	got = seen{rights: Rights{NoDownloads: true}}
	off.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	if !reflect.DeepEqual(got.rights, Rights{}) {
		t.Errorf("OIDC off: %+v", got.rights)
	}
}
