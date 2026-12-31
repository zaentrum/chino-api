package http

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/wrongcounts"
)

// catalogWorld is a catalog the model runs on: a katalog-api and a
// katalog-manager of one database.
type catalogWorld interface {
	addresses() (katalogAPI, katalogManager string)
	add(t *testing.T, id, typ, parent string)
	answer(t *testing.T, id, answered string)
	match(t *testing.T, id string)
	remove(t *testing.T, id string)
	viewers(t *testing.T, id string) int
}

func (c *wrongCatalog) addresses() (string, string)           { return c.kat.URL, c.km.URL }
func (c *wrongCatalog) add(_ *testing.T, id, typ, par string) { c.put(id, typ, par) }

// newRealCatalog is a catalog of the two real services, where a file beside the
// tests gives one; nil here, where the fake plays them.
var newRealCatalog func(t *testing.T, is *issuer) catalogWorld

// What stands between chino-api and katalog-manager in the model.
const (
	roadOpen   = int32(iota)
	roadShut   // nothing arrives
	roadOneWay // the number arrives, the answer does not
)

// 6.C32, K.C52: whatever happens in whatever order - words said and taken back by
// many at once through two instances, answers, new matches, titles and accounts
// that go, a katalog-manager that is away or whose answer is lost - the catalog's
// number is how many accounts say it of the match and answer the title has, once
// it was told; and each person sees what became of their word.
//
// CHINO_API_WRONG_SEED has it run again as a failure says it ran.
func Test6C32TheCatalogsNumberIsHowManySayIt(t *testing.T) {
	ctx := context.Background()
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var catalog catalogWorld
	if newRealCatalog != nil {
		catalog = newRealCatalog(t, is)
	} else {
		catalog = newWrongCatalog(t)
	}
	kat, km := catalog.addresses()
	var road atomic.Int32
	between := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch road.Load() {
		case roadShut:
			panic(http.ErrAbortHandler)
		case roadOneWay:
			forward(httptest.NewRecorder(), r, km, body)
			panic(http.ErrAbortHandler)
		}
		forward(w, r, km, body)
	}))
	defer between.Close()

	ww := &wrongWorld{st: st, dsn: dsn, is: is}
	var servers []http.Handler
	var senders []*wrongcounts.Sender
	for range 2 {
		cfg := ww.configTo(kat, between.URL)
		h, err := NewRouter(cfg, st, eventsse.NewBroker())
		if err != nil {
			t.Fatal(err)
		}
		offersWrong(t, h, true)
		s, err := wrongcounts.New(st, signingKey, between.URL)
		if err != nil {
			t.Fatal(err)
		}
		servers, senders = append(servers, h), append(senders, s)
	}

	seed := uint64(time.Now().UnixNano())
	if v, err := strconv.ParseUint(os.Getenv("CHINO_API_WRONG_SEED"), 10, 64); err == nil {
		seed = v
	}
	rnd := rand.New(rand.NewPCG(seed, 0))
	defer func() {
		if t.Failed() {
			t.Logf("CHINO_API_WRONG_SEED=%d", seed)
		}
	}()

	// The model: what each person's word of a title has become.
	words := map[string]map[string]string{} // title, person: reported, checked or corrected
	parents := map[string]string{}
	made := 0
	add := func(typ, parent string) string {
		made++
		id := fmt.Sprintf("0d000000-0000-4000-8000-%012d", made)
		catalog.add(t, id, typ, parent)
		words[id], parents[id] = map[string]string{}, parent
		return id
	}
	for range 3 {
		add("movie", "")
	}
	addSeries := func() {
		show := add("series", "")
		add("episode", show)
		add("episode", show)
	}
	addSeries()
	var people []string
	joined := 0
	join := func() { joined++; people = append(people, fmt.Sprintf("person-%d", joined)) }
	for range 6 {
		join()
	}
	header := map[string]http.Header{}
	bearer := func(who string) http.Header {
		if header[who] == nil {
			header[who] = bearerWith(t, is, who, nil)
		}
		return header[who]
	}
	titles := func() []string { return slices.Sorted(maps.Keys(words)) }
	became := func(id, state string) {
		for who, was := range words[id] {
			// A word of an earlier match stays corrected, whatever is answered of this
			// one; an earlier answer's is of the last answer.
			if state == "corrected" || was != "corrected" {
				words[id][who] = state
			}
		}
	}

	// due has the numbers not told tried again at once.
	due := func() { ww.cw().exec(t, `UPDATE wrong_titles SET next_at = now() WHERE seq > sent`) }
	settle := func(round int) {
		t.Helper()
		road.Store(roadOpen)
		for range 20 {
			due()
			senders[rnd.IntN(2)].Tell(ctx)
			if ww.cw().count(t, `SELECT count(*) FROM wrong_titles WHERE seq > sent`) == 0 {
				break
			}
		}
		for _, id := range titles() {
			want := 0
			for _, state := range words[id] {
				if state == "reported" {
					want++
				}
			}
			if got := catalog.viewers(t, id); got != want {
				t.Fatalf("round %d: %d say it of %s by the catalog, want %d: %v", round, got, id, want, words[id])
			}
			who := people[rnd.IntN(len(people))]
			state := words[id][who]
			if state == "" {
				state = "null"
			}
			if got := wrongOf(t, servers[rnd.IntN(2)], bearer(who), id); got != state {
				t.Fatalf("round %d: of %s %s sees %s, want %s", round, id, who, got, state)
			}
		}
	}

	const rounds = 300
	happened := map[string]int{}
	for round := range rounds {
		ids := titles()
		id := ids[rnd.IntN(len(ids))]
		what := ""
		switch n := rnd.IntN(100); {
		case n < 55:
			what = "words of many at once"
			var wg sync.WaitGroup
			for _, who := range people {
				if rnd.IntN(3) == 0 {
					continue
				}
				method, h, header := "PUT", servers[rnd.IntN(2)], bearer(who)
				if rnd.IntN(3) == 0 {
					method = "DELETE"
					delete(words[id], who)
				} else {
					words[id][who] = "reported"
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					if got := says(h, header, method, id); !strings.HasPrefix(got, "200 ") {
						t.Errorf("round %d: %s: %s", round, method, got)
					}
				}()
			}
			// And an instance tells meanwhile.
			wg.Add(1)
			go func() { defer wg.Done(); senders[round%2].Tell(ctx) }()
			wg.Wait()
		case n < 67:
			what = "an answer"
			catalog.answer(t, id, "checked")
			became(id, "checked")
		case n < 77 && parents[id] == "":
			what = "another match"
			catalog.match(t, id)
			became(id, "corrected")
			for ep, parent := range parents {
				if parent == id {
					became(ep, "corrected")
				}
			}
		case n < 80 && parents[id] == "":
			what = "a title goes"
			series := slices.Contains(slices.Collect(maps.Values(parents)), id)
			catalog.remove(t, id)
			for ep, parent := range parents {
				if ep == id || parent == id {
					delete(words, ep)
				}
			}
			maps.DeleteFunc(parents, func(ep, parent string) bool { return ep == id || parent == id })
			if series {
				addSeries()
			} else {
				add("movie", "")
			}
		case n < 84:
			what = "an account goes"
			at := rnd.IntN(len(people))
			who := people[at]
			d, err := st.DeleteUserData(ctx, who)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			people = slices.Delete(people, at, at+1)
			for _, of := range words {
				delete(of, who)
			}
			join()
		case n < 90:
			what = "the road is shut"
			road.Store(roadShut)
		case n < 94:
			what = "answers are lost"
			road.Store(roadOneWay)
		default:
			what = "the hourly round"
			road.Store(roadOpen)
			now, err := st.WrongClock(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.WrongAgain(ctx, now, 3); err != nil {
				t.Fatal(err)
			}
		}
		happened[what]++
		if t.Failed() {
			t.FailNow()
		}
		// The limit is another test's.
		ww.cw().exec(t, `DELETE FROM wrong_presses`)
		if rnd.IntN(3) == 0 {
			due()
		}
		var wg sync.WaitGroup
		for _, s := range senders {
			if rnd.IntN(2) == 0 {
				wg.Add(1)
				go func() { defer wg.Done(); s.Tell(ctx) }()
			}
		}
		wg.Wait()
		if round%20 == 19 {
			settle(round)
		}
	}
	// The hourly round finds the titles that went, and what nobody told.
	ww.cw().exec(t, `UPDATE wrong_titles SET sent = seq - 1`)
	settle(rounds)
	if n := ww.cw().count(t, `SELECT count(DISTINCT item_id) FROM wrong_words WHERE item_id <> ALL($1::text[])`, titles()); n != 0 {
		t.Errorf("words of %d titles that went are kept", n)
	}
	if len(happened) != 8 {
		t.Errorf("not all of it happened: %v", happened)
	}
	t.Logf("%d rounds: %v", rounds, happened)
}
