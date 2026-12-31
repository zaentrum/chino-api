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

	"github.com/jackc/pgx/v5"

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
	move(t *testing.T, episode, series string)
	remove(t *testing.T, id string)
	viewers(t *testing.T, id string) int
	aDayOn(t *testing.T)
	copied(t *testing.T) func()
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

// modelTitle is a title of the model's own catalog: its series, how many matches
// it had, and which of all answers was its last, 0 for none.
type modelTitle struct {
	typ, parent     string
	matches, answer int
}

// modelWord is what a person's word is of: whose match, which one, and after which
// answer it was said.
type modelWord struct {
	of              string
	matches, answer int
}

// modelWords are the words by title and person.
type modelWords map[string]map[string]modelWord

func (w modelWords) copied() modelWords {
	out := modelWords{}
	for id, of := range w {
		out[id] = maps.Clone(of)
	}
	return out
}

// 6.C32, K.C52: whatever happens in whatever order - words said and taken back by
// many at once through two instances, answers, new matches, episodes that come to
// another series, titles and accounts that go, a katalog-manager that is away or
// whose answer is lost, either database put back to an earlier state - the
// catalog's number is how many accounts say it of the match and answer the title
// has, once it was told, after a database was put back within a day; and each
// person sees what became of their word.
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
	// One connection for all of it: a run asks a thousand times.
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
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

	// The model: the titles the catalog has, and the words, those of titles it has
	// no more among them.
	live := map[string]modelTitle{}
	words := modelWords{}
	made, answers := 0, 0
	add := func(typ, parent string) string {
		made++
		id := fmt.Sprintf("0d000000-0000-4000-8000-%012d", made)
		catalog.add(t, id, typ, parent)
		words[id], live[id] = map[string]modelWord{}, modelTitle{typ: typ, parent: parent}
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
	addSeries()
	// now is what a word said of the title now is of.
	now := func(id string) modelWord {
		is := live[id]
		if is.parent != "" {
			return modelWord{is.parent, live[is.parent].matches, is.answer}
		}
		return modelWord{id, is.matches, is.answer}
	}
	became := func(id, who string) string {
		word, said := words[id][who]
		switch is := now(id); {
		case !said:
			return "null"
		case word.of != is.of || word.matches != is.matches:
			return "corrected"
		case word.answer == is.answer || is.answer == 0:
			return "reported"
		}
		return "checked"
	}
	// one is a title of one of the types.
	one := func(types ...string) string {
		var ids []string
		for id, is := range live {
			if slices.Contains(types, is.typ) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids[rnd.IntN(len(ids))]
	}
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

	// Either database can be put back to its last copy, and the model with it. The
	// words of a title the catalog had no more may have gone or not: chino-api's
	// rows say it once the title is there again.
	putBack := false
	// An earlier match can be a title's again: an episode comes back to its series,
	// or a new match has the revision that one had before the catalog was put back,
	// which nobody can tell from it. The words of then hold again, and the catalog
	// hears of it with the hourly round.
	holdAgain := false
	matched := func(id string) {
		for at, is := range live {
			for _, word := range words[at] {
				holdAgain = holdAgain || (at == id || is.parent == id) && word == now(at)
			}
		}
	}
	there := func(id string) {
		for who := range words[id] {
			if count(`SELECT count(*) FROM wrong_words WHERE item_id = $1 AND user_id = $2`, id, who) == 0 {
				delete(words[id], who)
			}
		}
	}
	tables := []string{"wrong_words", "wrong_titles", "deleted_accounts"}
	copyOwn := func() func() {
		for _, table := range tables {
			exec(`DROP TABLE IF EXISTS copy_of_` + table)
			exec(`CREATE TABLE copy_of_` + table + ` AS TABLE ` + table)
		}
		wasWords, wasLive, wasPeople := words.copied(), maps.Clone(live), slices.Clone(people)
		return func() {
			for _, table := range tables { // TRUNCATE runs no trigger of a deletion
				exec(`TRUNCATE ` + table)
				exec(`INSERT INTO ` + table + ` SELECT * FROM copy_of_` + table)
			}
			since := words
			words, people = wasWords.copied(), slices.Clone(wasPeople)
			for id := range since {
				if words[id] == nil {
					words[id] = map[string]modelWord{}
				}
			}
			for id := range live {
				if _, was := wasLive[id]; !was {
					there(id)
				}
			}
		}
	}
	copyCatalog := func() func() {
		back, was := catalog.copied(t), maps.Clone(live)
		return func() {
			back()
			since := live
			live = maps.Clone(was)
			for id := range live {
				if _, is := since[id]; !is {
					there(id)
				}
			}
		}
	}
	ownBack, catalogBack := copyOwn(), copyCatalog()

	// due has the numbers not told tried again at once.
	due := func() { exec(`UPDATE wrong_titles SET next_at = now() WHERE seq > sent`) }
	settle := func(round int) {
		t.Helper()
		road.Store(roadOpen)
		if putBack {
			catalog.aDayOn(t)
		}
		if putBack || holdAgain {
			exec(`UPDATE wrong_titles SET sent = seq - 1`) // the hourly round
			putBack, holdAgain = false, false
		}
		for range 20 {
			due()
			senders[rnd.IntN(2)].Tell(ctx)
			if count(`SELECT count(*) FROM wrong_titles WHERE seq > sent`) == 0 {
				break
			}
		}
		for _, id := range slices.Sorted(maps.Keys(live)) {
			want := 0
			for _, word := range words[id] {
				if word == now(id) {
					want++
				}
			}
			if got := catalog.viewers(t, id); got != want {
				t.Fatalf("round %d: %d say it of %s by the catalog, want %d: %v, now %v", round, got, id, want, words[id], now(id))
			}
			who := people[rnd.IntN(len(people))]
			if got, state := wrongOf(t, servers[rnd.IntN(2)], bearer(who), id), became(id, who); got != state {
				t.Fatalf("round %d: of %s %s sees %s, want %s", round, id, who, got, state)
			}
		}
	}

	const rounds = 300
	happened := map[string]int{}
	for round := range rounds {
		what := ""
		switch n := rnd.IntN(100); {
		case n < 45:
			what = "words of many at once"
			id := one("movie", "series", "episode")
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
					words[id][who] = now(id)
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
		case n < 55:
			what = "an answer"
			id := one("movie", "series", "episode")
			catalog.answer(t, id, "checked")
			answers++
			is := live[id]
			is.answer = answers
			live[id] = is
		case n < 63:
			what = "another match"
			id := one("movie", "series")
			catalog.match(t, id)
			is := live[id]
			is.matches++
			live[id] = is
			matched(id)
		case n < 67:
			what = "a title goes"
			id := one("movie", "series")
			typ := live[id].typ
			catalog.remove(t, id)
			maps.DeleteFunc(live, func(at string, is modelTitle) bool { return at == id || is.parent == id })
			if typ == "series" {
				addSeries()
			} else {
				add("movie", "")
			}
		case n < 71:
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
		case n < 75:
			what = "an episode comes to another series"
			id, series := one("episode"), one("series")
			catalog.move(t, id, series)
			is := live[id]
			moved := is.parent != series
			is.parent = series
			live[id] = is
			if moved {
				matched(id)
			}
		case n < 79:
			what = "a copy of a database"
			if rnd.IntN(2) == 0 {
				ownBack = copyOwn()
			} else {
				catalogBack = copyCatalog()
			}
		case n < 83:
			what = "chino-api's database is put back"
			ownBack()
			putBack = true
		case n < 87:
			what = "the catalog's database is put back"
			catalogBack()
			putBack = true
		case n < 92:
			what = "the road is shut"
			road.Store(roadShut)
		case n < 96:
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
		exec(`DELETE FROM wrong_presses`)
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
	exec(`UPDATE wrong_titles SET sent = seq - 1`)
	settle(rounds)
	if n := count(`SELECT count(DISTINCT item_id) FROM wrong_words WHERE item_id <> ALL($1::text[])`, slices.Collect(maps.Keys(live))); n != 0 {
		t.Errorf("words of %d titles that went are kept", n)
	}
	if len(happened) != 12 {
		t.Errorf("not all of it happened: %v", happened)
	}
	t.Logf("%d rounds: %v", rounds, happened)
}
