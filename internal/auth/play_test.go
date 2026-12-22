package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// P.C7: the pass of a play session, and who takes it.

const aSession = "0123456789abcdef0123456789abcdef"

// A session's pass is a stream pass with ;sid= and the session's id straight
// after the account's id, then the marks of the person's rights, the cap
// last. It reads back as the person, those rights and the session, and only
// where the reader asks for the session (ReadPass): VerifyPass, Verify and
// VerifyCapped, which know of none, refuse it.
func TestPC7TheSessionsPassNamesItsSession(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	for user, r := range map[string]Rights{
		"kid-1;sid=" + aSession: {},
		"kid-1;sid=" + aSession + ";libraries=kids,shows;max_height=1080;max_rating=12": {
			Libraries: []string{"kids", "shows"}, MaxHeight: intp(1080), MaxRating: intp(12)},
	} {
		tok, err := s.MintSession("kid-1", aSession, r, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if got := passPayload(t, tok); got != user {
			t.Errorf("user part %q, want %q", got, user)
		}
		p, err := s.ReadPass(tok)
		if want := (Pass{User: "kid-1", Rights: fromPass(r), Session: aSession}); err != nil || !reflect.DeepEqual(p, want) {
			t.Errorf("read back %+v (%v), want %+v", p, err, want)
		}
		if sub, _, err := s.VerifyPass(tok); err == nil || sub != "" {
			t.Errorf("VerifyPass took a session's pass, of %q", sub)
		}
		if sub, err := s.Verify(tok); err == nil || sub != "" {
			t.Errorf("Verify took a session's pass, of %q", sub)
		}
		if sub, _, err := s.VerifyCapped(tok); err == nil || sub != "" {
			t.Errorf("VerifyCapped took a session's pass, of %q", sub)
		}
	}

	// Refused as MintPass refuses, and for an id that is none.
	for what, c := range map[string]struct {
		sub, id string
		rights  Rights
		want    error
	}{
		"a subject with a mark": {"x;sid=" + aSession, aSession, Rights{}, ErrPassSubject},
		"65 libraries":          {"kid-1", aSession, Rights{Libraries: manyLibraries(65)}, ErrPassLibraries},
		"no id":                 {"kid-1", "", Rights{}, nil},
		"an id with a mark":     {"kid-1", aSession + ";max_rating=18", Rights{}, nil},
		"an id with a line":     {"kid-1", aSession + "\n", Rights{}, nil},
	} {
		if tok, err := s.MintSession(c.sub, c.id, c.rights, time.Now().Add(time.Hour)); err == nil || tok != "" || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: %q, %v; want no pass", what, tok, err)
		}
	}
}

// aTitle is the id of a title of the catalog's.
const aTitle = "0f000000-0000-4000-8000-000000000001"

// A download's pass names its session and then its one title, before the
// marks of the person's rights, and reads back as both; what is no title's id
// mints none. A title's mark anywhere else, one of another shape and a second
// one open nothing: a cast session's upstream pass among them.
func TestADownloadsPassNamesItsTitle(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	for marks, r := range map[string]Rights{"": {}, ";libraries=kids;max_rating=12": {Libraries: []string{"kids"}, MaxRating: intp(12)}} {
		tok, err := s.MintDownload("kid-1", aSession, aTitle, r, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := passPayload(t, tok), "kid-1;sid="+aSession+";item="+aTitle+marks; got != want {
			t.Errorf("user part %q, want %q", got, want)
		}
		if p, err := s.ReadPass(tok); err != nil || !reflect.DeepEqual(p, Pass{User: "kid-1", Rights: fromPass(r), Session: aSession, Item: aTitle}) {
			t.Errorf("read back %+v (%v)", p, err)
		}
		if _, _, err := s.VerifyPass(tok); err == nil {
			t.Error("VerifyPass took a download's pass")
		}
	}
	for _, id := range []string{"", "film", strings.ToUpper(aTitle), aTitle + ";max_rating=18", aTitle + "\n"} {
		if tok, err := s.MintDownload("kid-1", aSession, id, Rights{}, time.Now().Add(time.Hour)); !errors.Is(err, ErrCastItem) || tok != "" {
			t.Errorf("the title %q: %q, %v; want no pass", id, tok, err)
		}
	}
	for _, user := range []string{"kid-1;item=" + aTitle, "kid-1;item=" + aTitle + ";sid=" + aSession, "kid-1;cast=7;item=" + aTitle,
		"kid-1;sid=" + aSession + ";item=", "kid-1;sid=" + aSession + ";item=film", "kid-1;sid=" + aSession + ";item=" + strings.ToUpper(aTitle),
		"kid-1;sid=" + aSession + ";item=" + aTitle + ";item=" + aTitle, "kid-1;sid=" + aSession + ";max_rating=12;item=" + aTitle} {
		tok, _ := s.mint(user, time.Hour)
		if p, err := s.ReadPass(tok); err == nil {
			t.Errorf("%q read as %+v", user, p)
		}
	}
	late, err := s.MintDownload("kid-1", aSession, aTitle, Rights{}, time.Now().Add(-5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := s.ReadPass(late); !errors.Is(err, errPassRunOut) || p.Session != aSession || p.User != "" {
		t.Errorf("one that ran out: %+v (%v), want its session alone", p, err)
	}
}

// A pass whose session's mark is not one chino-api writes, or not where it
// writes it, opens nothing, as a pass with any other mark it does not know;
// and one without a mark reads as it did, as of no session.
func TestPC7AMarkThatIsNoSessionsOpensNothing(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"kid-1;sid=", "kid-1;sid=" + aSession[1:], "kid-1;sid=" + strings.ToUpper(aSession), "kid-1;sid=" + aSession + "0",
		"kid-1;max_rating=12;sid=" + aSession, "kid-1;sid=" + aSession + ";sid=" + aSession, "kid-1;cast=x;item=y;sid=" + aSession} {
		tok, _ := s.mint(user, time.Hour)
		if p, err := s.ReadPass(tok); err == nil {
			t.Errorf("%q read as %+v", user, p)
		}
	}
	tok, _, err := s.MintPass("kid-1", Rights{MaxRating: intp(12)}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := s.ReadPass(tok); err != nil || !reflect.DeepEqual(p, Pass{User: "kid-1", Rights: fromPass(Rights{MaxRating: intp(12)})}) {
		t.Errorf("a stream pass: %+v (%v)", p, err)
	}
}

// The media routes' middleware says which session a request's pass is of; no
// other route takes the pass. One that ran out says its session and nothing
// else, and is 410 there; one with another signature says nothing, and is
// 401, as a stream pass is in both cases.
func TestPC7TheMediaRoutesAreToldTheSession(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewSigner("")
	if err != nil {
		t.Fatal(err)
	}
	v := NewVerifier("http://127.0.0.1:1", "chino", true).WithStreamSigner(s)
	mint := func(s *Signer, ttl time.Duration) string {
		tok, err := s.MintSession("kid-1", aSession, Rights{MaxRating: intp(12)}, time.Now().Add(ttl))
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	var sub, session string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub, _ = SubjectFromContext(r.Context())
		session = PlaySessionFromContext(r.Context())
	})
	ask := func(h http.Handler, pass string) int {
		sub, session = "", ""
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x?stream="+pass, nil))
		return w.Code
	}
	media, bearer := v.PlayMiddleware(func(*http.Request) bool { return true })(next), v.Middleware(next)
	// A media route that is no play route, and the routes beside them.
	notPlay := []http.Handler{v.PlayMiddleware(func(*http.Request) bool { return false })(next), v.StreamMiddleware(next)}
	if code := ask(media, mint(s, time.Hour)); code != http.StatusOK || sub != "kid-1" || session != aSession {
		t.Errorf("a session's pass: %d, of %q, session %q", code, sub, session)
	}
	plain, _, err := s.Mint("kid-1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if code := ask(media, plain); code != http.StatusOK || sub != "kid-1" || session != "" {
		t.Errorf("a stream pass: %d, of %q, session %q", code, sub, session)
	}
	if code := ask(bearer, mint(s, time.Hour)); code != http.StatusUnauthorized || sub != "" {
		t.Errorf("a session's pass on a route that takes a bearer: %d, of %q", code, sub)
	}
	ranOut := mint(s, -5*time.Second)
	if p, err := s.ReadPass(ranOut); !errors.Is(err, errPassRunOut) || !reflect.DeepEqual(p, Pass{Session: aSession}) {
		t.Errorf("a session's pass that ran out: %+v (%v)", p, err)
	}
	for what, c := range map[string]struct {
		pass string
		code int
	}{
		"a session's pass that ran out":  {ranOut, http.StatusGone},
		"another key's":                  {mint(other, time.Hour), http.StatusUnauthorized},
		"another key's that ran out too": {mint(other, -5*time.Second), http.StatusUnauthorized},
	} {
		if code := ask(media, c.pass); code != c.code || sub != "" {
			t.Errorf("%s: %d, of %q; want %d", what, code, sub, c.code)
		}
	}
	for _, h := range notPlay {
		if code := ask(h, ranOut); code != http.StatusUnauthorized || sub != "" {
			t.Errorf("a session's pass that ran out, on no play route: %d, of %q; want 401", code, sub)
		}
	}
}
