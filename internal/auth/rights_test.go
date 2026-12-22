package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

// fromPass is r as a pass carries it: said to be a pass's, with downloads
// off and one stream, the strictest values, as a pass carries neither.
func fromPass(r Rights) Rights {
	r.FromPass, r.NoDownloads, r.MaxStreams = true, true, intp(1)
	return r
}

// manyLibraries is n library ids of 32 characters, the longest there are,
// each its own.
func manyLibraries(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("l%031d", i)
	}
	return ids
}

// A pass names at most 64 libraries: 64 are minted and read back, 65 are
// ErrPassLibraries and no token, never a pass with one left out. A library
// named twice is named once. The longest pass there can be (a subject of 255
// bytes, a download's play session, 64 libraries of 32 characters, the height
// and a cap of the most digits) is within MaxPassLength, 3,428 bytes, and one
// of no title within the 3,372 the API says of it; a longer subject
// is ErrPassSubject.
func TestAPassNamesAtMost64Libraries(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	if MaxPassLibraries != 64 || MaxPassLength != 3428 {
		t.Fatalf("MaxPassLibraries %d, MaxPassLength %d; want 64 and 3428", MaxPassLibraries, MaxPassLength)
	}
	at64 := manyLibraries(64)
	tok, _, err := s.MintPass("kid-1", Rights{Libraries: at64}, time.Hour)
	if _, back, verr := s.VerifyPass(tok); err != nil || verr != nil || !reflect.DeepEqual(back.Libraries, at64) {
		t.Errorf("64 libraries: %v, %v; read back %d of them", err, verr, len(back.Libraries))
	}
	for name, libraries := range map[string][]string{
		"65 libraries":          manyLibraries(65),
		"65 short ones":         strings.Split("a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q,r,s,t,u,v,w,x,y,z,"+strings.Join(manyLibraries(39), ","), ","),
		"65, one of them twice": append(manyLibraries(65), "l"+fmt.Sprintf("%031d", 3)),
	} {
		if tok, _, err := s.MintPass("kid-1", Rights{Libraries: libraries}, time.Hour); !errors.Is(err, ErrPassLibraries) || tok != "" {
			t.Errorf("%s: %q, %v; want no token and ErrPassLibraries", name, tok, err)
		}
	}
	twice := append(manyLibraries(64), at64[0], at64[63])
	tok, _, err = s.MintPass("kid-1", Rights{Libraries: twice}, time.Hour)
	if _, back, verr := s.VerifyPass(tok); err != nil || verr != nil || !reflect.DeepEqual(back.Libraries, at64) {
		t.Errorf("64 libraries, two of them twice: %v, %v; read back %v", err, verr, back.Libraries)
	}

	most, until := Rights{Libraries: at64, MaxHeight: intp(2160), MaxRating: intp(math.MaxInt32)}, time.Now().Add(100*365*24*time.Hour)
	longest, err := s.MintDownload(strings.Repeat("s", MaxSubject), strings.Repeat("f", 32), aTitle, most, until)
	if err != nil || len(longest) > MaxPassLength || len(longest) < MaxPassLength-100 {
		t.Errorf("the longest pass: %d bytes (%v), want at most %d", len(longest), err, MaxPassLength)
	}
	if tok, err := s.MintSession(strings.Repeat("s", MaxSubject), strings.Repeat("f", 32), most, until); err != nil || len(tok) > 3372 {
		t.Errorf("the longest pass of no title: %d bytes (%v), want at most 3372", len(tok), err)
	}
	if tok, _, err := s.MintPass(strings.Repeat("s", MaxSubject+1), Rights{}, time.Hour); !errors.Is(err, ErrPassSubject) || tok != "" {
		t.Errorf("a subject of 256 bytes: %q, %v; want no token and ErrPassSubject", tok, err)
	}
}

// No pass is minted for a subject that holds a ";", which would read back as
// a shorter subject with marks of its own (another account, and a limit it
// does not have), or a "|", which ends the user part: by none of the three
// ways to mint one.
func TestAPassIsNotMintedForASubjectThatLooksLikeAMark(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"x;libraries=kids", "x;max_rating=18", "x;max_height=2160", "a;b", ";", "a|b", "victim|9999999999", "x;max_rating=6|1"} {
		mints := map[string]func() (string, time.Time, error){
			"Mint":       func() (string, time.Time, error) { return s.Mint(sub, time.Hour) },
			"MintCapped": func() (string, time.Time, error) { return s.MintCapped(sub, 6, time.Hour) },
			"MintPass": func() (string, time.Time, error) {
				return s.MintPass(sub, Rights{Libraries: []string{"kids"}, MaxHeight: intp(720)}, time.Hour)
			},
		}
		for name, mint := range mints {
			if tok, _, err := mint(); !errors.Is(err, ErrPassSubject) || tok != "" {
				t.Errorf("%s(%q): %q, %v; want no token and ErrPassSubject", name, sub, tok, err)
			}
		}
	}
	// A subject as identity providers make them is minted as before.
	for _, sub := range []string{"0b6f3c2e-8a1d-4e5f-9c7b-2d4a6e8f0a1c", "f:9:kid@1", "kid-1"} {
		tok, _, err := s.MintPass(sub, Rights{MaxRating: intp(6)}, time.Hour)
		if got, _, verr := s.VerifyPass(tok); err != nil || verr != nil || got != sub {
			t.Errorf("%q: read back %q (%v, %v)", sub, got, err, verr)
		}
	}
}

// A number is read from its text, exactly: one whose fraction is anything
// but zeros, however far down, is no whole number, where a float64 reads it
// as one; 12.0, 1.2e1 and 120e-1 are 12.
func TestPC4ANumberIsWholeOnlyWhereItIsExactly(t *testing.T) {
	for raw, want := range map[string]int64{
		"12": 12, "0": 0, "-0": 0, "0.0": 0, "0e5": 0, "12.0": 12, "12.000": 12, "1.2e1": 12, "1.2E+1": 12, "120e-1": 12,
		"1e3": 1000, "2160": 2160, "21.6e2": 2160, " 12 ": 12,
		"12.0000000000000001": -1, "1080.0000000000001": -1, "2160.0000000000001": -1, "11.9999999999999999": -1,
		"12.5": -1, "0.5": -1, "5e-1": -1, "1e-70": -1, "-1": -1, "-12.0": -1, "1e70": -1, "1e999999999999": -1,
		"2161": -1, `"12"`: -1, "null": -1, "true": -1, "[12]": -1, "": -1, "1e": -1, ".5": -1, "12.": -1,
	} {
		got, ok := wholeNumber(json.RawMessage(raw), 2160)
		if want < 0 && ok {
			t.Errorf("%q: read as %d, want no whole number", raw, got)
		}
		if want >= 0 && (!ok || got != want) {
			t.Errorf("%q: %d %v, want %d", raw, got, ok, want)
		}
	}
	for raw, want := range map[string]bool{"1080": true, "1080.0": true, "1.08e3": true, "1080.0000000000001": false, "1000": false} {
		if h, ok := height(json.RawMessage(raw)); ok != want || (ok && h != 1080) {
			t.Errorf("the height %s: %d %v, want %v", raw, h, ok, want)
		}
	}
	for raw, want := range map[string]bool{"12": true, "12.0": true, "12.0000000000000001": false, "2147483647": true, "2147483648": false} {
		if _, ok := wholeYears(json.RawMessage(raw)); ok != want {
			t.Errorf("the years %s: %v, want %v", raw, ok, want)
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

// The pass names the person and carries a mark for each of their libraries,
// height and cap, in the section's order, the cap's last, and none for
// downloads or streams (P.C8 marks those); it reads back as the account's id
// and the rights it carries, signed, said to be a pass's (FromPass), with
// downloads off and one stream. A mark whose value chino-api does not write
// counts as the strictest.
func TestPC4APassCarriesTheLibrariesTheHeightAndTheCapLast(t *testing.T) {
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
		{"every right", "kid-1", all, "kid-1;libraries=kids,shows;max_height=1080;max_rating=12",
			Rights{Libraries: []string{"kids", "shows"}, MaxRating: intp(12), MaxHeight: intp(1080)}},
		{"none", "user-1", Rights{}, "user-1", Rights{}},
		{"downloads off", "kid-1", Rights{NoDownloads: true}, "kid-1", Rights{}},
		{"streams limited", "kid-1", Rights{MaxStreams: intp(1)}, "kid-1", Rights{}},
		{"no library", "kid-1", Rights{Libraries: []string{}}, "kid-1;libraries=", Rights{Libraries: []string{}}},
		{"a height", "kid-1", Rights{MaxHeight: intp(480)}, "kid-1;max_height=480", Rights{MaxHeight: intp(480)}},
		{"the cap", "kid-1", Rights{MaxRating: intp(0)}, "kid-1;max_rating=0", Rights{MaxRating: intp(0)}},
	} {
		c.back = fromPass(c.back)
		tok, _, err := s.MintPass(c.sub, c.rights, time.Hour)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := passPayload(t, tok); got != c.user {
			t.Errorf("%s: user part %q, want %q", c.name, got, c.user)
		}
		sub, back, err := s.VerifyPass(tok)
		if err != nil || sub != c.sub || !reflect.DeepEqual(back, c.back) {
			t.Errorf("%s: read back %q %+v (%v), want %q %+v", c.name, sub, back, err, c.sub, c.back)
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
	} {
		tok, _ := s.mint(user, time.Hour)
		_, got, err := s.VerifyPass(tok)
		if err != nil {
			t.Fatal(err)
		}
		if want = fromPass(want); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", user, got, want)
		}
	}

	// The marks are signed: changed, the pass is refused.
	tok, _, _ := s.MintPass("kid-1", Rights{Libraries: []string{"kids"}}, time.Hour)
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

	pass, _, _ := s.MintPass("kid-1", want.rights, time.Hour)
	wantPass := seen{"kid-1", "", fromPass(Rights{Libraries: []string{"kids"}, MaxRating: intp(12), MaxHeight: intp(720)}), true, 12}
	if g := ask("", "?stream="+pass); !reflect.DeepEqual(g, wantPass) {
		t.Errorf("the pass: %+v, want %+v", g, wantPass)
	}
	plain, _, _ := s.Mint("user-1", time.Hour)
	if g := ask("", "?stream="+plain); !reflect.DeepEqual(g, seen{sub: "user-1", rights: fromPass(Rights{})}) {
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
