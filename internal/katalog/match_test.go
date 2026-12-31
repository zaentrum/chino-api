package katalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// K.C52: a title's match is read where katalog-api sends one, an object; the word a
// search sends under that name stays the search's, and an older katalog-api, or a
// match it cannot read, is none. It is not sent on.
func TestKC52ATitlesMatchIsRead(t *testing.T) {
	body := ""
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
	defer kat.Close()
	c := New(kat.URL)
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	for match, want := range map[string]*TitleMatch{
		`,"match":{"of":"show","revision":3,"answered":"checked","at":"2026-01-02T03:04:05.123456Z"}`: {"show", 3, "checked", &at},
		`,"match":{"of":"","revision":0,"answered":null,"at":null}`:                                   {},
		`,"match":"title"`:             nil,
		`,"match":null`:                nil,
		`,"match":{"revision":"many"}`: nil,
		``:                             nil,
	} {
		body = `{"id":"film","type":"movie","title":"A Film"` + match + `}`
		it, err := c.GetItem(context.Background(), "", "film")
		if err != nil || it == nil {
			t.Fatalf("%s: %v", match, err)
		}
		got := it.TitleMatch
		if (got == nil) != (want == nil) || got != nil && (got.Of != want.Of || got.Revision != want.Revision || got.Answered != want.Answered ||
			(got.At == nil) != (want.At == nil) || got.At != nil && !got.At.Equal(*want.At)) {
			t.Errorf("%s: %+v, want %+v", match, got, want)
		}
		var sent map[string]any
		b, _ := json.Marshal(it)
		if err := json.Unmarshal(b, &sent); err != nil || sent["match"] != nil || sent["wrong"] != nil {
			t.Errorf("%s: sent on as %s", match, b)
		}
	}
	body = `{"items":[{"id":"film","type":"movie","title":"A Film","match":"title"}],"people":[]}`
	found, err := c.Search(context.Background(), "", SearchOpts{Query: "a"})
	if err != nil || len(found.Items) != 1 || found.Items[0].Match != "title" || found.Items[0].TitleMatch != nil {
		t.Errorf("a search: %+v, %v", found, err)
	}

	for features, want := range map[string]bool{newerHealthz: false, `{"features":{"match":true}}`: true} {
		body = features
		c := New(kat.URL)
		c.SaysMatch()
		settled(t, c)
		if got := c.SaysMatch(); got != want {
			t.Errorf("%s: says a title's match: %v", features, got)
		}
	}
}
