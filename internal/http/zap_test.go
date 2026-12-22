package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// zapWorld is a chino-api over a catalog of packaged movies, each in one
// library, and a chino-stream whose pool holds the cards pool.
type zapWorld struct {
	h            http.Handler
	is           *issuer
	kat, stream  *recorder
	catalogDown  atomic.Bool // katalog-api's titles fail
	packagedDown atomic.Bool // chino-stream's packaged ids fail
}

// zapTitle is a title of zapWorld: its library, and what keeps it out of a
// feed.
type zapTitle struct {
	library, coveredBy string
	durationMs         int64
}

func newZapWorld(t *testing.T, titles map[string]zapTitle, pool []string) *zapWorld {
	t.Helper()
	return newZapWorldOn(t, nil, titles, pool)
}

// newZapWorldOn is newZapWorld with chino-api's own store st.
func newZapWorldOn(t *testing.T, st *store.Store, titles map[string]zapTitle, pool []string) *zapWorld {
	t.Helper()
	zw := &zapWorld{is: newIssuer(t)}
	ids := make([]string, 0, len(titles))
	for id := range titles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	zw.kat = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		inTheirs := heldToLibraries(w, r)
		may := func(id string) bool { s, there := titles[id]; return there && inTheirs(s.library) }
		w.Header().Set("Content-Type", "application/json")
		id, isItem := strings.CutPrefix(r.URL.Path, "/api/v1/items/")
		switch {
		case r.URL.Path == "/api/v1/visible":
			out := []string{}
			for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
				if may(id) {
					out = append(out, id)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
		case isItem && zw.catalogDown.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case isItem && may(id):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "type": "movie", "title": "Title " + id,
				"year": 2001, "rating": 7.5, "duration_ms": titles[id].durationMs, "coveredBy": titles[id].coveredBy})
		default:
			http.NotFound(w, r)
		}
	})
	cards := []any{}
	for _, id := range pool {
		cards = append(cards, map[string]any{"id": id, "title": "Pooled " + id, "seek_sec": 100.5})
	}
	zw.stream = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case r.URL.Path == "/api/play/zap-feed":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": cards, "pool_size": 8, "warmed": len(cards)})
		case r.URL.Path == "/api/play/packaged-ids" && !zw.packagedDown.Load():
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": ids})
		default:
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	})
	h, err := NewRouter(config.Config{OIDCIssuer: zw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: zw.kat.URL, StreamBaseURL: zw.stream.URL, ArtworkBaseURL: "http://katalog-manager.invalid",
		StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	zw.h = h
	return zw
}

type zapCards struct {
	Items []struct {
		ID         string  `json:"id"`
		Type       string  `json:"type"`
		Title      string  `json:"title"`
		Year       int     `json:"year"`
		Rating     float64 `json:"rating"`
		DurationMs int64   `json:"duration_ms"`
		PosterURL  string  `json:"poster_url"`
		SeekSec    float64 `json:"seek_sec"`
	} `json:"items"`
	Warmed int `json:"warmed"`
}

func (zw *zapWorld) feed(t *testing.T, query string, header http.Header) (zapCards, []string, int, string) {
	t.Helper()
	w := do(zw.h, "GET", "/api/v1/play/zap-feed"+query, header)
	var feed zapCards
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &feed); err != nil {
			t.Fatalf("zap feed%s: %v in %s", query, err, w.Body)
		}
	}
	var ids []string
	for _, c := range feed.Items {
		ids = append(ids, c.ID)
	}
	return feed, ids, w.Code, w.Body.String()
}

// manyTitles is 3,000 movies of the library films and kids of the library
// kids, and a pool of eight of films.
func manyTitles(kids int) (map[string]zapTitle, []string) {
	titles := map[string]zapTitle{}
	for i := range 3000 {
		titles[fmt.Sprintf("f%04d", i)] = zapTitle{library: "films", durationMs: 3600000}
	}
	for i := range kids {
		titles[fmt.Sprintf("k%02d", i)] = zapTitle{library: "kids", durationMs: 3600000}
	}
	return titles, []string{"f0000", "f0001", "f0002", "f0003", "f0004", "f0005", "f0006", "f0007"}
}

func distinct(ids []string) int {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	return len(slices.Compact(sorted))
}

func allStartWith(ids []string, prefix string) bool {
	return !slices.ContainsFunc(ids, func(id string) bool { return !strings.HasPrefix(id, prefix) })
}

// A person limited to a library with 20 packaged titles among thousands gets
// a full feed: what of the pool is theirs, and titles of their own for the
// rest.
func TestALimitedPersonsZapFeedIsFull(t *testing.T) {
	titles, pool := manyTitles(20)
	zw := newZapWorld(t, titles, pool)
	kid := limitedTo(t, zw.is, "kid-1", []string{"kids"})
	feed, ids, code, body := zw.feed(t, "?limit=8", kid)
	if code != http.StatusOK || len(ids) != 8 || distinct(ids) != 8 || !allStartWith(ids, "k") {
		t.Fatalf("%d %q, want 8 titles of kids: %s", code, ids, body)
	}
	c := feed.Items[0]
	if c.Title != "Title "+c.ID || c.Type != "movie" || c.Year != 2001 || c.Rating != 7.5 || c.DurationMs != 3600000 ||
		c.PosterURL != "/api/v1/items/"+c.ID+"/poster" || c.SeekSec != 0 {
		t.Errorf("a card of the person's own: %+v", c)
	}
	// Not the same titles every time.
	seen := map[string]bool{}
	for range 6 {
		_, ids, _, _ := zw.feed(t, "?limit=8", kid)
		for _, id := range ids {
			seen[id] = true
		}
	}
	if len(seen) <= 8 {
		t.Errorf("six feeds named %d titles between them", len(seen))
	}
	// chino-stream's reading of limit: 1 where there is none, or none it takes.
	for _, query := range []string{"", "?limit=0", "?limit=9"} {
		if _, ids, _, _ := zw.feed(t, query, kid); len(ids) != 1 {
			t.Errorf("zap feed%s: %q, want one card", query, ids)
		}
	}
}

// The pool's cards that are the person's come first, warmed as they are, and
// are not said again.
func TestAZapFeedKeepsThePoolsCards(t *testing.T) {
	titles, pool := manyTitles(20)
	zw := newZapWorld(t, titles, append(pool[:6], "k03", "k07"))
	feed, ids, _, body := zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-1", []string{"kids"}))
	if len(ids) != 8 || distinct(ids) != 8 || !allStartWith(ids, "k") || ids[0] != "k03" || ids[1] != "k07" ||
		feed.Items[0].SeekSec != 100.5 || feed.Items[0].Title != "Pooled k03" || feed.Warmed != 8 {
		t.Errorf("%s", body)
	}
}

// Fewer titles than the feed holds are all of them; a title that plays
// another's file, and one too short to be dropped into, are none; a person
// whose libraries hold no packaged title gets an empty feed.
func TestAZapFeedEndsWithThePersonsTitles(t *testing.T) {
	titles, pool := manyTitles(3)
	titles["k-covered"] = zapTitle{library: "kids", coveredBy: "k00", durationMs: 3600000}
	titles["k-short"] = zapTitle{library: "kids", durationMs: 150000}
	zw := newZapWorld(t, titles, pool)
	_, ids, code, body := zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-1", []string{"kids"}))
	slices.Sort(ids)
	if code != http.StatusOK || !slices.Equal(ids, []string{"k00", "k01", "k02"}) {
		t.Errorf("%d %q: %s", code, ids, body)
	}
	_, _, code, body = zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-2", []string{"empty"}))
	if code != http.StatusOK || !strings.Contains(body, `"items":[]`) {
		t.Errorf("a library with nothing packaged: %d %s", code, body)
	}
}

// titlesAsked is how many titles zw's catalog was asked for since it was last
// asked here.
func (zw *zapWorld) titlesAsked() (n int) {
	for _, req := range zw.kat.take() {
		if strings.HasPrefix(req, "GET /api/v1/items/") {
			n++
		}
	}
	return n
}

// A library of mostly short clips has its long titles among them: while the
// feed has no card, more are looked at, up to a bound; once it has one, no
// more than for any feed.
func TestAZapFeedLooksOnWhileItHasNoCard(t *testing.T) {
	titles, pool := manyTitles(3)
	for i := range 97 {
		titles[fmt.Sprintf("k-clip-%02d", i)] = zapTitle{library: "kids", durationMs: 90000}
	}
	for i := range 500 {
		titles[fmt.Sprintf("clip-%03d", i)] = zapTitle{library: "clips", durationMs: 30000}
	}
	zw := newZapWorld(t, titles, pool)
	kid := limitedTo(t, zw.is, "kid-1", []string{"kids"})
	for i := range 40 {
		if _, ids, code, body := zw.feed(t, "?limit=8", kid); code != http.StatusOK || len(ids) == 0 {
			t.Fatalf("feed %d of 3 long titles among 100: %d %s", i, code, body)
		}
	}
	zw.kat.take()

	// Nothing but clips: looked through up to the bound, and empty.
	_, ids, code, _ := zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-2", []string{"clips"}))
	if n := zw.titlesAsked(); code != http.StatusOK || len(ids) != 0 || n != zapLookedMost {
		t.Errorf("a library of clips: %d %q, %d titles asked for, want %d", code, ids, n, zapLookedMost)
	}
	// A card of the pool's is a card: no further than for any feed.
	pooled := newZapWorld(t, titles, append(pool, "clip-000"))
	_, ids, code, _ = pooled.feed(t, "?limit=8", limitedTo(t, pooled.is, "kid-3", []string{"clips"}))
	if n := pooled.titlesAsked(); code != http.StatusOK || !slices.Equal(ids, []string{"clip-000"}) || n != zapLooked {
		t.Errorf("clips and one pooled card: %d %q, %d titles asked for, want %d", code, ids, n, zapLooked)
	}
}

// Against Postgres (CHINO_API_TEST_DATABASE_URL): the titles added leave out
// those the person has marked watched, and those take no place among the
// titles looked at.
func TestAZapFeedLeavesOutWatchedTitles(t *testing.T) {
	st := testStore(t)
	titles, pool := manyTitles(108)
	watched := make([]string, 100)
	for i := range watched {
		watched[i] = fmt.Sprintf("k%02d", i)
	}
	if err := st.MarkWatched(context.Background(), "kid-1", watched...); err != nil {
		t.Fatal(err)
	}
	zw := newZapWorldOn(t, st, titles, pool)
	_, ids, code, body := zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-1", []string{"kids"}))
	slices.Sort(ids)
	want := []string{"k100", "k101", "k102", "k103", "k104", "k105", "k106", "k107"}
	if code != http.StatusOK || !slices.Equal(ids, want) {
		t.Errorf("%d %q, want the 8 not watched: %s", code, ids, body)
	}
	// What another has watched is nothing to a person who has not.
	other := limitedTo(t, zw.is, "kid-2", []string{"kids"})
	seen := map[string]bool{}
	for range 5 {
		_, ids, _, _ := zw.feed(t, "?limit=8", other)
		for _, id := range ids {
			seen[id] = true
		}
	}
	if !slices.ContainsFunc(watched, func(id string) bool { return seen[id] }) {
		t.Errorf("a person who watched nothing was served none of another's watched titles: %v", seen)
	}
}

// Nothing changes for a person without a limit: chino-stream's answer as it
// sends it, one question to it and none to the catalog. A stream pass, with
// which the catalog gives no title, gets what of the pool is the person's.
func TestAZapFeedOfNoLimitAndOfAPass(t *testing.T) {
	titles, pool := manyTitles(20)
	zw := newZapWorld(t, titles, append(pool[:7], "k03"))
	want, err := http.Get(zw.stream.URL + "/api/play/zap-feed")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(want.Body)
	_ = want.Body.Close()
	zw.stream.take()
	_, _, code, body := zw.feed(t, "?limit=8", bearerWith(t, zw.is, "adult-1", nil))
	if stream, kat := zw.stream.take(), zw.kat.take(); code != http.StatusOK || body != string(raw) || len(stream) != 1 || len(kat) != 0 {
		t.Errorf("no limit: %d, the same: %v, chino-stream got %q, katalog-api %q", code, body == string(raw), stream, kat)
	}
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	pass, _, err := signer.MintPass("kid-1", auth.Rights{Libraries: []string{"kids"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, ids, code, _ := zw.feed(t, "?limit=8&stream="+url.QueryEscape(pass), nil)
	if stream := zw.stream.take(); code != http.StatusOK || !slices.Equal(ids, []string{"k03"}) || len(stream) != 1 {
		t.Errorf("a stream pass: %d %q, chino-stream got %q", code, ids, stream)
	}
}

// What cannot be answered is not shown: with nothing of the pool the
// person's, a feed that cannot be filled is an error, not an empty one; with
// something of it, that is the feed.
func TestAZapFeedThatCannotBeFilled(t *testing.T) {
	titles, pool := manyTitles(20)
	for _, tc := range []struct {
		name   string
		pool   []string
		down   func(*zapWorld)
		code   int
		answer string
	}{
		{"the catalog fails, nothing pooled theirs", pool, func(zw *zapWorld) { zw.catalogDown.Store(true) },
			http.StatusBadGateway, errCatalog},
		{"chino-stream fails, nothing pooled theirs", pool, func(zw *zapWorld) { zw.packagedDown.Store(true) },
			http.StatusBadGateway, errPlayback},
		{"the catalog fails, one pooled theirs", []string{"k03", "f0001"}, func(zw *zapWorld) { zw.catalogDown.Store(true) },
			http.StatusOK, `"k03"`},
		{"chino-stream fails, one pooled theirs", []string{"k03", "f0001"}, func(zw *zapWorld) { zw.packagedDown.Store(true) },
			http.StatusOK, `"k03"`},
	} {
		zw := newZapWorld(t, titles, tc.pool)
		tc.down(zw)
		_, _, code, body := zw.feed(t, "?limit=8", limitedTo(t, zw.is, "kid-1", []string{"kids"}))
		if code != tc.code || !strings.Contains(body, tc.answer) || strings.Contains(body, "f0001") {
			t.Errorf("%s: %d %s, want %d %s", tc.name, code, body, tc.code, tc.answer)
		}
	}
}
