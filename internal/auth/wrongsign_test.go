package auth

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const wrongTestBody = `{"count":2,"revision":3,"at":null,"seq":4}`

func signedWrong(t *testing.T, key, method, url, body string, at time.Time) string {
	t.Helper()
	s, err := NewWrongSigner(base64.StdEncoding.EncodeToString([]byte(key)))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, url, nil)
	s.Sign(r, []byte(body), at)
	return r.Header.Get("Zaentrum-Wrong-Signature")
}

// K.C52: the one example katalog-manager's test holds as well.
func TestKC52TheExampleBothServicesHold(t *testing.T) {
	const want = "v1 1700000000 WsOHTMBTEYs7z1qIiCiHnEwmfmJiKKND4kiXXXb6rWk"
	got := signedWrong(t, "0123456789abcdef0123456789abcdef", http.MethodPut, "http://catalog:8080/api/library/items/a-title/wrong",
		wrongTestBody, time.Unix(1700000000, 0))
	if got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// K.C52: another key, method, path, query, body or time is another signature.
func TestKC52TheSignatureCoversTheWholeRequest(t *testing.T) {
	const key, path = "0123456789abcdef0123456789abcdef", "/api/library/items/a-title/wrong"
	at := time.Unix(1700000000, 0)
	mac := func(s string) string { return s[strings.LastIndex(s, " ")+1:] }
	seen := map[string]string{}
	for what, s := range map[string]string{
		"as it is":       signedWrong(t, key, http.MethodPut, path, wrongTestBody, at),
		"another key":    signedWrong(t, "another key of thirty-two bytes!", http.MethodPut, path, wrongTestBody, at),
		"another method": signedWrong(t, key, http.MethodGet, path, wrongTestBody, at),
		"another title":  signedWrong(t, key, http.MethodPut, "/api/library/items/b-title/wrong", wrongTestBody, at),
		"a query":        signedWrong(t, key, http.MethodPut, path+"?x=1", wrongTestBody, at),
		"another body":   signedWrong(t, key, http.MethodPut, path, strings.Replace(wrongTestBody, "2", "3", 1), at),
		"another time":   signedWrong(t, key, http.MethodPut, path, wrongTestBody, at.Add(time.Second)),
	} {
		if other, twice := seen[mac(s)]; twice {
			t.Errorf("%s and %s have one signature", what, other)
		}
		seen[mac(s)] = what
	}
}

// K.C52: a signature is no stream token here either, and without a key there is
// no signer: the one the stream tokens then get is made up.
func TestKC52NoSignatureIsAStreamTokenAndNoKeyNoSigner(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	stream, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	signed := signedWrong(t, "0123456789abcdef0123456789abcdef", http.MethodPut, "/x", wrongTestBody, time.Now())
	mac := signed[strings.LastIndex(signed, " ")+1:]
	token, _, err := stream.Mint("somebody", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, _ := strings.Cut(token, ".")
	for _, tok := range []string{signed, mac, payload + "." + mac} {
		if _, err := stream.ReadPass(tok); err == nil {
			t.Errorf("%q is taken as a stream token", tok)
		}
	}
	if s, err := NewWrongSigner(""); s != nil || err != nil {
		t.Errorf("without a key: %v, %v", s, err)
	}
	for _, bad := range []string{"no base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if s, err := NewWrongSigner(bad); s != nil || err == nil {
			t.Errorf("%q is a key", bad)
		}
	}
}
