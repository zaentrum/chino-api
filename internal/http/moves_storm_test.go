package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/auth"
)

// stormFor is how long the storm blows where CHINO_API_STORM does not say.
const stormFor = 5 * time.Second

// stormEpoch is how long one account lives in it, to be deleted while its
// requests run.
const stormEpoch = 4 * time.Second

// stormRules is what holds at every moment, asked in one statement: how many
// streams there are but waiting ones, how many sessions are waited for by two,
// how many finished moves have both sessions alive, and how many moves ended
// both. It says on its own what a session that is alive and one that waits are.
const stormRules = `
WITH s AS (SELECT * FROM play_sessions WHERE user_id = $1),
a AS (SELECT * FROM s n WHERE ended_at IS NULL AND expires_at > now() AND last_beat_at > now() - interval '90 seconds'
  AND NOT (waits_for IS NOT NULL AND took_at IS NULL AND waits_until <= now() AND EXISTS (SELECT 1 FROM s o WHERE o.id = n.waits_for
    AND COALESCE(o.ended_at, LEAST(o.expires_at, o.last_beat_at + interval '90 seconds')) >= n.waits_until)))
SELECT
 (SELECT count(*) FROM a n WHERE kind <> 'download' AND NOT (waits_for IS NOT NULL AND took_at IS NULL AND EXISTS (SELECT 1 FROM a o WHERE o.id = n.waits_for))),
 (SELECT count(*) FROM (SELECT waits_for FROM a WHERE waits_for IS NOT NULL AND took_at IS NULL GROUP BY waits_for HAVING count(*) > 1) twice),
 (SELECT count(*) FROM a n JOIN a o ON o.id = n.waits_for WHERE n.took_at IS NOT NULL),
 (SELECT count(*) FROM s n JOIN s o ON o.id = n.waits_for WHERE o.moved_to = n.id AND n.ended_at = o.ended_at)`

type stormPair struct{ old, own string }

// storm is one account of five devices with a limit of 2.
type storm struct {
	mw     *moveWorld
	sub    string
	header http.Header
	admin  http.Header
	db     *pgx.Conn
	dbMu   sync.Mutex

	mu       sync.Mutex
	sessions []string
	pairs    []stormPair
	answered map[string]int
}

// send is a request of the storm's at one of the two instances.
func (s *storm) send(method, path string, header http.Header, body string) (int, string) {
	in := s.mw.one
	if rand.IntN(2) == 0 {
		in = s.mw.two
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, in.URL+path, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header = header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (s *storm) some() string { return s.newest(6) }

// newest is one of the n sessions opened last: those are the ones that live.
func (s *storm) newest(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return strings.Repeat("9", 32)
	}
	return s.sessions[len(s.sessions)-1-rand.IntN(min(len(s.sessions), n))]
}

func (s *storm) pair() stormPair {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pairs) == 0 {
		return stormPair{strings.Repeat("9", 32), strings.Repeat("8", 32)}
	}
	return s.pairs[len(s.pairs)-1-rand.IntN(min(len(s.pairs), 3))]
}

func (s *storm) count(what string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answered[fmt.Sprintf("%s %d", what, code)]++
}

// step is one thing that happens.
func (s *storm) step(t *testing.T) {
	device := deviceN(1 + rand.IntN(5))
	var what, text string
	var code int
	take := func(p stormPair) {
		code, text = s.send(http.MethodPost, playSessionsRoute+"/"+p.old+"/take", s.header, `{"session":"`+p.own+`"}`)
	}
	switch n := rand.IntN(100); {
	case n < 30: // an opening, half of them with from
		from, over := "", map[string]any{}
		if n < 18 {
			from = s.newest(2)
			over["from"] = from
		}
		what = "open"
		code, text = s.send(http.MethodPost, playSessionsRoute, s.header, playJSON("play", castFilm, device, over))
		var got struct {
			ID   string
			From *string
		}
		if code == http.StatusCreated && json.Unmarshal([]byte(text), &got) == nil {
			s.mu.Lock()
			s.sessions = append(s.sessions, got.ID)
			if got.From != nil {
				s.pairs = append(s.pairs, stormPair{*got.From, got.ID})
				what = "open from"
			}
			s.mu.Unlock()
		}
	case n < 48:
		what = "take"
		take(s.pair())
	case n < 53:
		what = "two takes"
		p := s.pair()
		var both sync.WaitGroup
		both.Add(1)
		go func() {
			defer both.Done()
			c, x := s.send(http.MethodPost, playSessionsRoute+"/"+p.old+"/take", s.header, `{"session":"`+p.own+`"}`)
			s.count("two takes", c)
			if c >= 500 && c != http.StatusServiceUnavailable || c == 0 {
				t.Errorf("a take: %d %q", c, x)
			}
		}()
		take(p)
		both.Wait()
	case n < 68:
		what = "beat"
		code, text = s.send(http.MethodPost, playSessionsRoute+"/"+s.some()+"/beat", s.header, `{"state":"playing","positionSec":10,"durationSec":600}`)
	case n < 76:
		what = "close"
		code, text = s.send(http.MethodDelete, playSessionsRoute+"/"+s.some(), s.header, "")
	case n < 80:
		what = "admin's stop"
		code, text = s.send(http.MethodDelete, adminStreamsRoute+"/"+s.some(), s.admin, "")
	case n < 92:
		what = "place"
		age := ""
		if n < 84 {
			age = `,"played_ms_ago":50`
		}
		code, text = s.send(http.MethodPost, progressRoute, s.header, `{"position_sec":20,"duration_sec":5400,"session":"`+s.some()+`"`+age+`}`)
	default: // time passes for one that waits, or for a beat
		column := "waits_until = waits_until - interval '15 seconds'"
		if n < 95 {
			column = "last_beat_at = now() - interval '91 seconds'"
		}
		what, code = "time", http.StatusOK
		id := s.some()
		s.dbMu.Lock()
		_, err := s.db.Exec(context.Background(), `UPDATE play_sessions SET `+column+` WHERE id = $1`, id)
		s.dbMu.Unlock()
		if err != nil && !strings.Contains(err.Error(), "deadlock") {
			t.Errorf("time: %v", err)
		}
	}
	s.count(what, code)
	// 503 is a request the deletion held up, or one the server says to send
	// again.
	if code == 0 || code >= 500 && code != http.StatusServiceUnavailable {
		t.Errorf("%s: %d %q", what, code, text)
	}
	s.rules(t, what)
}

// rules fails t where one of the storm's rules does not hold.
func (s *storm) rules(t *testing.T, after string) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	var streams, twice, bothAlive, bothEnded int
	if err := s.db.QueryRow(context.Background(), stormRules, s.sub).Scan(&streams, &twice, &bothAlive, &bothEnded); err != nil {
		t.Errorf("the rules: %v", err)
		return
	}
	if streams > 2 || twice > 0 || bothAlive > 0 || bothEnded > 0 {
		t.Errorf("after %s: %d streams of 2, %d waited for by two, %d moves with both alive, %d with both ended by the move",
			after, streams, twice, bothAlive, bothEnded)
	}
}

// devices connects the storm's five, each handing over, saying it can't or
// saying nothing.
func (s *storm) devices(t *testing.T, running *sync.WaitGroup) (close func()) {
	var apps []*app
	for i := range 5 {
		in := []*instance{s.mw.one, s.mw.two}[i%2]
		a, _ := in.connects(t, s.header, deviceN(1+i), fmt.Sprintf("TV %d", i), handsOver)
		apps = append(apps, a)
		running.Add(1)
		go func() {
			defer running.Done()
			for e := range a.events {
				if e.name != "ask" || e.data["do"] != "handover" {
					continue
				}
				switch n := rand.IntN(10); {
				case n < 6:
					s.send(http.MethodPost, fmt.Sprintf("/api/v1/me/devices/asks/%v", e.data["id"]), s.header, `{"done":true,"state":"playing","positionSec":30}`)
				case n < 8:
					s.send(http.MethodPost, fmt.Sprintf("/api/v1/me/devices/asks/%v", e.data["id"]), s.header, `{"done":false,"reason":"not_now"}`)
				}
			}
		}()
	}
	return func() {
		for _, a := range apps {
			a.close()
		}
	}
}

// One account with a limit of 2, five devices, 20 things a second: openings
// with and without from, takes, repeated takes and two at once, beats,
// closings, an admin's stops, saved places and time that passes; then the
// account is deleted while its requests run, and the next begins. Never more
// streams than the limit but waiting ones, never two waiting for one, never
// both sessions of a finished move alive, never both ended by the move, and no
// deadlock. CHINO_API_STORM says how long, "60s".
func Test14C13AStorm(t *testing.T) {
	long := stormFor
	if d, err := time.ParseDuration(os.Getenv("CHINO_API_STORM")); err == nil {
		long = d
	}
	mw := newMoveWorld(t)
	db, err := pgx.Connect(context.Background(), mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	deadlocks := func() (n int) {
		if err := db.QueryRow(context.Background(), `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := deadlocks()
	answered := map[string]int{}
	steps, start := 0, time.Now()
	for epoch := 0; time.Since(start) < long && !t.Failed(); epoch++ {
		sub := fmt.Sprintf("storm-%d", epoch)
		s := &storm{mw: mw, sub: sub, db: db, answered: map[string]int{}, admin: adminNamed(t, mw.is),
			header: http.Header{"Authorization": {"Bearer " + mw.is.tokenWith(t, sub, "chino", map[string]any{auth.MaxStreamsClaim: 2})}}}
		var reading, running sync.WaitGroup
		closeAll := s.devices(t, &reading)
		tick := time.NewTicker(time.Second / 20)
		for end := time.Now().Add(min(stormEpoch, long-time.Since(start))); time.Now().Before(end); steps++ {
			<-tick.C
			running.Add(1)
			go func() {
				defer running.Done()
				s.step(t)
			}()
		}
		tick.Stop()
		// The deletion, beside what still runs and a little more.
		for range 10 {
			running.Add(1)
			go func() {
				defer running.Done()
				s.step(t)
			}()
		}
		time.Sleep(time.Duration(rand.IntN(100)) * time.Millisecond)
		d, err := mw.st.DeleteUserData(context.Background(), sub)
		if err == nil {
			err = d.Commit(context.Background())
		}
		if err != nil {
			t.Errorf("the account's deletion: %v", err)
		}
		running.Wait()
		closeAll()
		reading.Wait()
		for k, v := range s.answered {
			answered[k] += v
		}
	}
	// The server's count of them is written a moment behind.
	time.Sleep(1100 * time.Millisecond)
	if after := deadlocks(); after != before {
		t.Errorf("%d deadlocks", after-before)
	}
	var kinds []string
	for k := range answered {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	var told []string
	for _, k := range kinds {
		told = append(told, fmt.Sprintf("%s: %d", k, answered[k]))
	}
	t.Logf("%d steps in %v; %s", steps, time.Since(start).Round(time.Second), strings.Join(told, ", "))
}
