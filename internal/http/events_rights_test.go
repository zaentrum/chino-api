package http

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// eventStream is an open GET /api/v1/events: the notes it gets, closed when
// the stream ends.
func eventStream(t *testing.T, base, query string, header http.Header) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/v1/events"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events%s: %d", query, resp.StatusCode)
	}
	notes := make(chan string, 1024)
	go func() {
		defer close(notes)
		defer resp.Body.Close()
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			if data, is := strings.CutPrefix(lines.Text(), "data: "); is {
				notes <- data
			}
		}
	}()
	return notes
}

// An event stream is held to the rights of the credential it was opened with,
// so it ends when that runs out: the app connects again with one renewed
// since, and the person's rights as they are then. One whose credential has
// not run out stays open, and so does everyone's else.
func TestAnEventStreamEndsWithItsCredential(t *testing.T) {
	is := newIssuer(t)
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: "http://katalog-api.invalid", StreamSigningKey: signingKey}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	soon := func() map[string]any { return map[string]any{"exp": time.Now().Add(3 * time.Second).Unix()} }
	bearer := func(extra map[string]any) http.Header {
		return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "adult-1", "chino", extra)}}
	}
	pass := func(ttl time.Duration) string {
		p, _, err := signer.MintPass("kid-1", auth.Rights{Libraries: []string{"kids"}}, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return url.QueryEscape(p)
	}
	ends := map[string]<-chan string{
		"a bearer":           eventStream(t, srv.URL, "", bearer(soon())),
		"a bearer in ?token": eventStream(t, srv.URL, "?token="+is.tokenWith(t, "adult-1", "chino", soon()), nil),
		"a stream pass":      eventStream(t, srv.URL, "?stream="+pass(2*time.Second), nil),
		// The pass is what such a request is let in with, not the bearer.
		"a stream pass beside a bearer": eventStream(t, srv.URL, "?stream="+pass(2*time.Second), bearer(nil)),
	}
	stay := map[string]<-chan string{
		"a bearer good for an hour": eventStream(t, srv.URL, "", bearer(nil)),
		"a pass good for an hour":   eventStream(t, srv.URL, "?stream="+pass(time.Hour), nil),
	}
	late := time.After(20 * time.Second)
	for name, notes := range ends {
		select {
		case <-notes:
		case <-late:
			t.Fatalf("%s: the stream goes on after its credential ran out", name)
		}
	}
	for name, notes := range stay {
		select {
		case note, open := <-notes:
			t.Errorf("%s: %q, open %v: want it open, with nothing sent", name, note, open)
		default:
		}
	}
}

// A title that becomes a person's own while its package gets ready is
// announced to them: what was said of it before, that it is not theirs, does
// not decide a note of something that happened since.
func TestATitleThatBecomesTheirsIsAnnounced(t *testing.T) {
	is := newIssuer(t)
	var mu sync.Mutex
	theirs := map[string]bool{"k-film": true}
	kat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Katalog-Held-To", "libraries")
		mu.Lock()
		defer mu.Unlock()
		out := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if theirs[id] {
				out = append(out, id)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
	})
	broker := eventsse.NewBroker()
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: kat.URL, StreamSigningKey: signingKey}, nil, broker)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	notes := eventStream(t, srv.URL, "", limitedTo(t, is, "kid-1", []string{"kids"}))
	upTo := func(phase string) []string {
		t.Helper()
		return heardUpTo(t, broker, notes, "k-film", phase)
	}

	upTo("connected")
	broker.Publish(eventsse.Note{ItemID: "new-film", Phase: "discovered"})
	for _, got := range upTo("enriched") {
		if strings.Contains(got, "new-film") {
			t.Fatalf("a title not theirs was named: %s", got)
		}
	}
	mu.Lock()
	theirs["new-film"] = true
	mu.Unlock()
	broker.Publish(eventsse.Note{ItemID: "new-film", Phase: "packaged"})
	if heard := upTo("analyzed"); !slices.Contains(heard, noteOfTitle("new-film", "packaged")) {
		t.Errorf("the title that became theirs was not announced: heard %q", heard)
	}
}

// noteOfTitle is the note of a title and phase as a stream says it.
func noteOfTitle(id, phase string) string {
	return `{"type":"catalog.updated","itemId":"` + id + `","phase":"` + phase + `"}`
}

// heardUpTo publishes a note of own, a title the person of notes may be told
// of, and reads up to it: what was published before it has been decided by
// then, and is what it answers.
func heardUpTo(t *testing.T, broker *eventsse.Broker, notes <-chan string, own, phase string) (before []string) {
	t.Helper()
	marker := noteOfTitle(own, phase)
	late := time.After(10 * time.Second)
	for {
		// Subscribed a moment after it is connected: said again until it is
		// heard.
		broker.Publish(eventsse.Note{ItemID: own, Phase: phase})
		again := time.After(200 * time.Millisecond)
	reading:
		for {
			select {
			case got := <-notes:
				if got == marker {
					return before
				}
				before = append(before, got)
			case <-again:
				break reading
			case <-late:
				t.Fatalf("%s is not heard", marker)
			}
		}
	}
}

// A person with an age cap is told of no title above it, whether or not they
// are limited to some libraries too.
func TestANoteOfATitleAboveTheCapIsNotTold(t *testing.T) {
	is := newIssuer(t)
	kat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Katalog-Held-To", "libraries")
		out := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			// adults is rated above a cap of 6.
			if id != "adults" || r.URL.Query().Get("max_rating") == "" {
				out = append(out, id)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
	})
	for name, claims := range map[string]map[string]any{
		"an age cap":               {auth.MaxRatingClaim: 6},
		"an age cap and libraries": {auth.MaxRatingClaim: 6, auth.LibrariesClaim: []string{"kids"}},
	} {
		broker := eventsse.NewBroker()
		h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
			KatalogBaseURL: kat.URL, StreamSigningKey: signingKey}, nil, broker)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		notes := eventStream(t, srv.URL, "", http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", claims)}})
		heardUpTo(t, broker, notes, "cartoon", "connected")
		broker.Publish(eventsse.Note{ItemID: "adults", ItemType: "movie", Phase: "packaged"})
		for _, got := range heardUpTo(t, broker, notes, "cartoon", "enriched") {
			if strings.Contains(got, "adults") {
				t.Errorf("%s: a title above the cap was named: %s", name, got)
			}
		}
	}
}
