package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// Moving a stream (14.C13), over real connections and two instances on one
// database. What takes time is moved in the database.

const progressRoute = "/api/v1/items/" + castFilm + "/progress"

// handsOver is a device's can with handover among it.
var handsOver = map[string]any{"can": []string{"play", "pause", "seek", "start", "handover"}}

// moveWorld is a deviceWorld with two instances and one person.
type moveWorld struct {
	*deviceWorld
	one, two *instance
	mia      http.Header
}

func newMoveWorld(t *testing.T) *moveWorld {
	t.Helper()
	dw := newDeviceWorld(t)
	return &moveWorld{deviceWorld: dw, one: dw.instance(t), two: dw.instance(t), mia: bearerWith(t, dw.is, "kid-1", nil)}
}

// limited is kid-1 with a limit of most streams.
func (mw *moveWorld) limited(t *testing.T, most int) http.Header {
	t.Helper()
	return http.Header{"Authorization": {"Bearer " + mw.is.tokenWith(t, "kid-1", "chino", map[string]any{auth.MaxStreamsClaim: most})}}
}

// openedFrom is what an opening is answered.
type openedFrom struct {
	code     int
	text     string
	id, pass string
	// from is the answer's: nil where it is null. named is that it is there.
	from  *string
	named bool
}

// opensFrom opens a player's session of item on device at in, to take over
// from, "" for an opening without from, with the fields of over besides.
func (in *instance) opensFrom(t *testing.T, header http.Header, item, device, from string, over map[string]any) openedFrom {
	t.Helper()
	fields := map[string]any{}
	if from != "" {
		fields["from"] = from
	}
	for k, v := range over {
		fields[k] = v
	}
	kind := "play"
	if k, ok := fields["kind"].(string); ok {
		kind = k
	}
	out := openedFrom{}
	out.code, out.text = in.ask(t, http.MethodPost, playSessionsRoute, header, playJSON(kind, item, device, fields))
	var body map[string]any
	if json.Unmarshal([]byte(out.text), &body) == nil {
		out.id, _ = body["id"].(string)
		out.pass, _ = body["stream"].(string)
		var raw any
		raw, out.named = body["from"]
		if s, ok := raw.(string); ok {
			out.from = &s
		}
	}
	return out
}

// waiting opens a session that waits to take old over, and fails t where it
// does not wait.
func (in *instance) waiting(t *testing.T, header http.Header, item, device, old string) openedFrom {
	t.Helper()
	got := in.opensFrom(t, header, item, device, old, nil)
	if got.code != http.StatusCreated || got.from == nil || *got.from != old {
		t.Fatalf("the opening that takes %s over: %d %q", old, got.code, got.text)
	}
	return got
}

// takes sends the take of old by own, and answers once it is answered.
func (in *instance) takes(t *testing.T, header http.Header, old, own string) <-chan askAnswer {
	t.Helper()
	return in.takesBody(t, header, old, `{"session":"`+own+`"}`)
}

func (in *instance) takesBody(t *testing.T, header http.Header, old, body string) <-chan askAnswer {
	t.Helper()
	out := make(chan askAnswer, 1)
	from := time.Now()
	go func() {
		defer close(out)
		a := askAnswer{}
		a.code, a.text = in.ask(t, http.MethodPost, playSessionsRoute+"/"+old+"/take", header, body)
		_ = json.Unmarshal([]byte(a.text), &a.body)
		a.took = time.Since(from)
		out <- a
	}()
	return out
}

// taken is the 200 of a take, as "position state": "null playing".
func taken(t *testing.T, what string, a askAnswer) string {
	t.Helper()
	position, there := a.body["positionSec"]
	if a.code != http.StatusOK || !there || len(a.body) != 2 {
		t.Errorf("%s: %d %q, want 200 with positionSec and state", what, a.code, a.text)
		return ""
	}
	at := "null"
	if n, ok := position.(float64); ok {
		at = strconv.Itoa(int(n))
	}
	return fmt.Sprintf("%s %v", at, a.body["state"])
}

// takeRefused fails t unless a is code with the error errCode.
func takeRefused(t *testing.T, what string, a askAnswer, code int, errCode string) {
	t.Helper()
	if a.code != code || a.body["error"] != errCode {
		t.Errorf("%s: %d %q, want %d %s", what, a.code, a.text, code, errCode)
	}
}

// movedAway fails t unless code and text are 410 session_ended by self, moved.
func movedAway(t *testing.T, what string, code int, text string) {
	t.Helper()
	var body map[string]any
	_ = json.Unmarshal([]byte(text), &body)
	if code != http.StatusGone || body["error"] != "session_ended" || body["by"] != "self" || body["moved"] != true {
		t.Errorf("%s: %d %q, want 410 session_ended by self, moved", what, code, text)
	}
}

// beat is what a beat of session is answered.
func (in *instance) beat(t *testing.T, header http.Header, session, body string) (int, string) {
	t.Helper()
	return in.ask(t, http.MethodPost, playSessionsRoute+"/"+session+"/beat", header, body)
}

// playsAt opens a session of the title on device and says where it is.
func (mw *moveWorld) playsAt(t *testing.T, header http.Header, device string, at int, state string) openedFrom {
	t.Helper()
	got := mw.two.opensFrom(t, header, castFilm, device, "", nil)
	if got.code != http.StatusCreated {
		t.Fatalf("the opening: %d %q", got.code, got.text)
	}
	mw.two.beats(t, header, got.id, fmt.Sprintf(`{"state":%q,"positionSec":%d,"durationSec":5400}`, state, at))
	return got
}

// handover waits for the ask that has a hand over.
func (a *app) handover(t *testing.T) map[string]any {
	t.Helper()
	return a.until(t, "the handover", func(e appEvent) bool { return e.name == "ask" }).data
}

// state is how a session is kept: "alive", or how it ended and, where it was
// moved, to where.
func (mw *moveWorld) state(t *testing.T, id string) string {
	t.Helper()
	c, err := pgx.Connect(context.Background(), mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	var by, moved *string
	var ran bool
	if err := c.QueryRow(context.Background(),
		`SELECT ended_by, moved_to, ended_at IS NULL AND last_beat_at <= now() - interval '90 seconds' FROM play_sessions WHERE id = $1`, id).
		Scan(&by, &moved, &ran); err != nil {
		t.Fatal(err)
	}
	out := "alive"
	switch {
	case by != nil:
		out = *by
	case ran:
		out = "ran out"
	}
	if moved != nil {
		out += " moved to " + *moved
	}
	return out
}

// later moves what is kept of a session's wait back by d, as if that much time
// had gone by for it.
func (mw *moveWorld) later(t *testing.T, id string, d time.Duration) {
	t.Helper()
	mw.exec(t, `UPDATE play_sessions SET waits_until = waits_until - $2 * interval '1 second' WHERE id = $1`, id, d.Seconds())
}

// A phone takes over what a TV plays: it opens with from, the TV is asked to
// hand over at the other instance, the TV's session ends marked moved, the
// person's other devices are told, and the TV is answered 410 by self, moved,
// wherever it speaks. A repeat is answered the same, and asks nothing.
func Test14C13ATakeMovesTheStream(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "Living Room TV", handsOver)
	phone, _ := mw.one.connects(t, mw.mia, playPhone, "Phone", nil)
	other, _ := mw.one.connects(t, mw.mia, deviceN(1), "Tablet", nil)
	old := mw.playsAt(t, mw.mia, playTV, 1000, "playing")

	got := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	answer := mw.one.takes(t, mw.mia, old.id, got.id)
	ask := tv.handover(t)
	if ask["do"] != "handover" || ask["itemId"] != castFilm || ask["extraId"] != nil || ask["from"] != "Phone" || ask["id"] == nil || ask["until"] == nil {
		t.Errorf("the TV is asked %v", ask)
	}
	if _, cast := ask["cast"]; cast {
		t.Errorf("no cast: %v", ask)
	}
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":1043}`)
	a := <-answer
	if got := taken(t, "the take", a); got != "1043 playing" {
		t.Errorf("the take: %s, want 1043 playing", got)
	}
	if a.took > 2*time.Second {
		t.Errorf("a device that answers at once: %v", a.took)
	}
	if s := mw.state(t, old.id); s != "self moved to "+got.id {
		t.Errorf("the TV's session: %s", s)
	}
	if s := mw.state(t, got.id); s != "alive" {
		t.Errorf("the phone's session: %s", s)
	}
	other.until(t, "the TV plays nothing", func(e appEvent) bool {
		return e.name == "device" && e.data["ref"] == tv.ref && e.data["playing"] == nil
	})

	code, text := mw.one.beat(t, mw.mia, old.id, `{"state":"playing","positionSec":1050}`)
	movedAway(t, "the TV's beat", code, text)
	code, text = mw.one.ask(t, http.MethodGet, "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+old.pass, nil, "")
	movedAway(t, "the TV's play request", code, text)

	// The new device has gone on and saved its place: a repeat still says what
	// was written.
	if code := mw.two.post(t, progressRoute, mw.mia, `{"position_sec":1060,"duration_sec":5400,"session":"`+got.id+`"}`); code != http.StatusNoContent {
		t.Fatalf("the phone's place: %d", code)
	}
	if got := taken(t, "the repeat", <-mw.two.takes(t, mw.mia, old.id, got.id)); got != "1043 playing" {
		t.Errorf("the repeat: %s, want 1043 playing", got)
	}
	tv.quiet(t, "a repeat")
	_ = phone
}

// From is null, and the session one like any other, where there is nothing to
// take over: no such session, one that ended, another title, an extra of it,
// zap, one of the same device, one that waits itself and another account's,
// which is answered as one there is none of. A download and zap may not name
// one.
func Test14C13FromIsNullWhereThereIsNothingToTakeOver(t *testing.T) {
	mw := newMoveWorld(t)
	parent := bearerWith(t, mw.is, "parent-1", nil)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	others := mw.playsAt(t, parent, playTV, 100, "playing")
	ended := mw.playsAt(t, mw.mia, deviceN(1), 100, "playing")
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+ended.id, mw.mia, "")
	zap := mw.one.opensFrom(t, mw.mia, castFilm, deviceN(2), "", map[string]any{"kind": "zap"})
	waits := mw.one.waiting(t, mw.mia, castFilm, deviceN(3), old.id)

	for what, c := range map[string]struct {
		item, from, device string
		over               map[string]any
	}{
		"no such session":   {from: strings.Repeat("9", 32)},
		"no session's id":   {from: "x'; --"},
		"another account's": {from: others.id},
		"one that ended":    {from: ended.id},
		"a visit to zap":    {from: zap.id},
		"one that waits":    {from: waits.id},
		"another title":     {from: old.id, item: castOther},
		"an extra of it":    {from: old.id, over: map[string]any{"extraId": castExtra}},
		"the same device":   {from: old.id, device: playTV},
	} {
		if c.item == "" {
			c.item = castFilm
		}
		if c.device == "" {
			c.device = playPhone
		}
		if what == "the same device" {
			continue // it ends the old one: last
		}
		got := mw.one.opensFrom(t, mw.mia, c.item, c.device, c.from, c.over)
		if got.code != http.StatusCreated || got.from != nil || !got.named {
			t.Errorf("%s: %d %q, want from null", what, got.code, got.text)
		}
		takeRefused(t, what+", taken", <-mw.one.takes(t, mw.mia, c.from, got.id), http.StatusConflict, "not_waiting")
	}
	got := mw.one.opensFrom(t, mw.mia, castFilm, playTV, old.id, nil)
	if got.code != http.StatusCreated || got.from != nil {
		t.Errorf("the same device: %d %q, want from null", got.code, got.text)
	}
	for _, kind := range []string{"zap", "download"} {
		if refused := mw.one.opensFrom(t, mw.mia, castFilm, playPhone, got.id, map[string]any{"kind": kind}); refused.code != http.StatusBadRequest {
			t.Errorf("%s with from: %d %q, want 400", kind, refused.code, refused.text)
		}
	}
}

// A session whose old one ended before it could be taken over is one like any
// other from then on: it can be taken over itself.
func Test14C13AWaitThatIsOverIsNoChain(t *testing.T) {
	mw := newMoveWorld(t)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	phone := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+old.id, mw.mia, "")
	mw.one.waiting(t, mw.mia, castFilm, deviceN(1), phone.id)
}

// The two are one stream for the limit: one that waits counts in nobody's
// opening and is in no refusal's list, an opening with from leaves only that
// one out, and of two that wait for one the later ends the earlier. Where the
// old device opens anew while another waits for it, the one that waits counts:
// refused, and both stay as they were.
func Test14C13TheTwoAreOneStream(t *testing.T) {
	mw := newMoveWorld(t)
	one := mw.limited(t, 1)
	old := mw.playsAt(t, one, playTV, 100, "playing")
	first := mw.one.waiting(t, one, castFilm, playPhone, old.id)

	listed := func(what string, got openedFrom, want ...string) {
		t.Helper()
		var body struct {
			Error    string
			Sessions []struct{ ID string }
		}
		_ = json.Unmarshal([]byte(got.text), &body)
		var ids []string
		for _, s := range body.Sessions {
			ids = append(ids, s.ID)
		}
		slices.Sort(ids)
		slices.Sort(want)
		if got.code != http.StatusConflict || body.Error != "too_many_streams" || !slices.Equal(ids, want) {
			t.Errorf("%s: %d %q, want 409 too_many_streams with %v", what, got.code, got.text, want)
		}
	}
	listed("a third device", mw.one.opensFrom(t, one, castFilm, deviceN(1), "", nil), old.id)
	listed("the old device anew", mw.two.opensFrom(t, one, castFilm, playTV, "", nil), first.id)
	if s, n := mw.state(t, old.id), mw.state(t, first.id); s != "alive" || n != "alive" {
		t.Errorf("after the refusal: the old %s, the waiting %s", s, n)
	}

	mw.one.waiting(t, one, castFilm, deviceN(2), old.id)
	if s := mw.state(t, first.id); s != "self" {
		t.Errorf("the earlier of two that wait: %s, want ended by self", s)
	}
	takeRefused(t, "the earlier's take", <-mw.one.takes(t, one, old.id, first.id), http.StatusGone, "session_ended")

	// A limit of 2 with two streams: from leaves only its own out.
	two := mw.limited(t, 2)
	mw.playsAt(t, two, deviceN(3), 5, "paused")
	mw.one.waiting(t, two, castFilm, deviceN(4), old.id)
	full := mw.one.opensFrom(t, one, castFilm, deviceN(5), old.id, nil)
	if full.code != http.StatusConflict {
		t.Errorf("from at a limit of 1 with another stream: %d %q, want 409", full.code, full.text)
	}
}

// The clock set back during a wait: a beat, after which nothing sees that it
// was, brings the wait down to 20 seconds from now. A beat leaves a wait that
// is no longer alone, and gives none to a session that has none.
func Test14C13TheClockSetBackDuringAWait(t *testing.T) {
	mw := newMoveWorld(t)
	one := mw.limited(t, 1)
	old := mw.playsAt(t, one, playTV, 100, "playing")
	n := mw.one.waiting(t, one, castFilm, playPhone, old.id)
	waits := func(id string) int {
		t.Helper()
		return mw.count(t, `SELECT COALESCE(extract(epoch FROM waits_until - now())::int, -1000) FROM play_sessions WHERE id = $1`, id)
	}
	kept := func() int {
		t.Helper()
		return mw.count(t, `SELECT (extract(epoch FROM waits_until) * 1000000)::bigint % 1000000000 FROM play_sessions WHERE id = $1`, n.id)
	}
	before := kept()
	mw.one.beats(t, one, n.id, `{"state":"paused"}`)
	mw.one.beats(t, one, old.id, `{"state":"playing"}`)
	if after := kept(); after != before {
		t.Errorf("an ordinary beat changed the wait: %d, then %d", before, after)
	}
	if mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND waits_until IS NULL`, old.id) != 1 {
		t.Error("a beat gave a session that waits for none a wait")
	}

	// Set back by a minute, and both beat before anything else looks.
	mw.exec(t, `UPDATE play_sessions SET started_at = started_at + interval '60 seconds', last_beat_at = last_beat_at + interval '60 seconds',
		expires_at = expires_at + interval '60 seconds', waits_until = waits_until + interval '60 seconds', position_at = position_at + interval '60 seconds'`)
	mw.one.beats(t, one, old.id, `{"state":"playing","positionSec":101}`)
	mw.one.beats(t, one, n.id, `{"state":"paused"}`)
	if left := waits(n.id); left < 17 || left > 20 {
		t.Errorf("after its beat it waits %d s more, want 20", left)
	}
}

// Where nothing beats, the next look brings the wait down.
func Test14C13TheClockSetBackAndAWaitThatDoesNotBeat(t *testing.T) {
	mw := newMoveWorld(t)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.exec(t, `UPDATE play_sessions SET started_at = started_at + interval '60 seconds', last_beat_at = last_beat_at + interval '60 seconds',
		expires_at = expires_at + interval '60 seconds', waits_until = waits_until + interval '60 seconds'`)
	if _, err := mw.st.SweepPlaySessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left := mw.count(t, `SELECT extract(epoch FROM waits_until - now())::int FROM play_sessions WHERE id = $1`, n.id); left < 17 || left > 20 {
		t.Errorf("after a look it waits %d s more, want 20", left)
	}
}

// A look at a waiting session just past its 20 seconds, while the first step
// of its take, which began in time, still holds its row: the look waits for
// that write and answers what it says. The take's write is played by a
// transaction, its first step's own.
func Test14C13ALookWhileTheTakeBegins(t *testing.T) {
	mw := newMoveWorld(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")

	// held is a waiting session with 100 ms left, its row held by write, and
	// looked at after that time by the beats and play requests given.
	held := func(write string, beats, asks int) (openedFrom, []<-chan askAnswer) {
		t.Helper()
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		mw.later(t, n.id, 19900*time.Millisecond)
		taking, err := c.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := taking.Exec(ctx, write, n.id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		var out []<-chan askAnswer
		look := func(in *instance, method, path, body string, header http.Header) {
			got := make(chan askAnswer, 1)
			go func() {
				defer close(got)
				a := askAnswer{}
				a.code, a.text = in.ask(t, method, path, header, body)
				got <- a
			}()
			out = append(out, got)
		}
		for range beats {
			look(mw.two, http.MethodPost, playSessionsRoute+"/"+n.id+"/beat", `{"state":"paused"}`, mw.mia)
		}
		for range asks {
			look(mw.one, http.MethodGet, "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+n.pass, "", nil)
		}
		select {
		case a := <-out[0]:
			t.Errorf("%s: a look did not wait for the row: %d %q", write, a.code, a.text)
		case <-time.After(300 * time.Millisecond):
		}
		if err := taking.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return n, out
	}

	// The take gives it more time: alive, to every one of them.
	_, out := held(`UPDATE play_sessions SET waits_until = waits_until + interval '10 seconds' WHERE id = $1`, 6, 3)
	for i, got := range out {
		want := http.StatusNoContent
		if i >= 6 {
			want = http.StatusOK
		}
		if a := <-got; a.code != want {
			t.Errorf("a look while the take began: %d %q, want %d", a.code, a.text, want)
		}
	}
	// What the holder writes is what they are answered.
	_, out = held(`UPDATE play_sessions SET ended_at = now(), ended_by = 'admin', ended_by_name = 'Alex' WHERE id = $1`, 1, 1)
	for _, got := range out {
		if a := <-got; a.code != http.StatusGone || !strings.Contains(a.text, `"by":"admin"`) || !strings.Contains(a.text, `"name":"Alex"`) {
			t.Errorf("an end written while they waited: %d %q, want 410 by admin", a.code, a.text)
		}
	}
	// A holder that changes nothing: its time ran out.
	_, out = held(`SELECT 1 FROM play_sessions WHERE id = $1 FOR UPDATE`, 1, 1)
	for _, got := range out {
		if a := <-got; a.code != http.StatusGone || !strings.Contains(a.text, `"by":"timeout"`) {
			t.Errorf("a row held and left as it was: %d %q, want 410 by timeout", a.code, a.text)
		}
	}
}

// A session that waits has run out at the end of its 20 seconds, unless the
// one it waits for had ended before. The same for every look, at another
// instance and at one started anew.
func Test14C13NotTakenOverInTime(t *testing.T) {
	mw := newMoveWorld(t)
	third, _ := mw.one.connects(t, mw.mia, deviceN(9), "Third", nil)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")

	late := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.later(t, late.id, 19900*time.Millisecond)
	mw.two.beats(t, mw.mia, late.id, `{"state":"paused"}`)
	mw.later(t, late.id, 200*time.Millisecond)
	// At 20.1 seconds: every look says so, before anything writes it.
	if code, text := mw.two.beat(t, mw.mia, late.id, `{"state":"paused"}`); code != http.StatusGone || !strings.Contains(text, `"by":"timeout"`) || strings.Contains(text, "moved") {
		t.Errorf("its beat at 20.1 s: %d %q", code, text)
	}
	if n := mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND ended_by = 'timeout' AND ended_at = waits_until`, late.id); n != 1 {
		t.Error("its end is not written at the end of its wait")
	}
	if s := mw.state(t, old.id); s != "alive" {
		t.Errorf("the old one: %s, want alive", s)
	}
	takeRefused(t, "its take", <-mw.one.takes(t, mw.mia, old.id, late.id), http.StatusGone, "session_ended")

	// The old one closed at second 5: the new one counts from then on, and
	// takes what the old one last said, not counted on.
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.exec(t, `UPDATE play_sessions SET waits_until = waits_until - interval '5 seconds', position_at = now() - interval '30 seconds' WHERE id IN ($1, $2)`, n.id, old.id)
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+old.id, mw.mia, "")
	// A minute later.
	mw.exec(t, `UPDATE play_sessions SET ended_at = ended_at - interval '1 minute', waits_until = waits_until - interval '1 minute' WHERE id IN ($1, $2)`, n.id, old.id)
	mw.two.beats(t, mw.mia, n.id, `{"state":"paused"}`)
	restarted := mw.instance(t)
	if code, text := restarted.beat(t, mw.mia, n.id, `{"state":"paused"}`); code != http.StatusNoContent {
		t.Errorf("after a restart: %d %q", code, text)
	}
	if got := restarted.opensFrom(t, mw.limited(t, 1), castFilm, deviceN(1), "", nil); got.code != http.StatusConflict {
		t.Errorf("it counts like any other: %d %q", got.code, got.text)
	}
	if got := taken(t, "the take of an old one that ended", <-restarted.takes(t, mw.mia, old.id, n.id)); got != "100 playing" {
		t.Errorf("the take: %s, want 100 playing", got)
	}
	if s := mw.state(t, old.id); s != "self moved to "+n.id {
		t.Errorf("the old one: %s", s)
	}

	// The others' lists lose a waiting one when its time is over, not only
	// when somebody looks.
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
	old = mw.playsAt(t, mw.mia, playTV, 100, "playing")
	phone, _ := mw.two.connects(t, mw.mia, playPhone, "Phone", nil)
	n = mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.later(t, n.id, 19*time.Second)
	mw.tell(t, "kid-1")
	third.until(t, "the phone plays", func(e appEvent) bool {
		p := playing(e)
		return e.name == "device" && e.data["ref"] == phone.ref && p != nil && p["session"] == n.id
	})
	third.until(t, "the phone plays no more", func(e appEvent) bool {
		return e.name == "device" && e.data["ref"] == phone.ref && e.data["playing"] == nil
	})
}

// A device that says nothing is taken after 2 seconds at its last position,
// counted on; one that says it can't, at once.
func Test14C13ASilentDevice(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	move := func(what, state, said string, answer string) (string, time.Duration) {
		t.Helper()
		old := mw.playsAt(t, mw.mia, playTV, 1000, state)
		if said != "" {
			mw.two.beats(t, mw.mia, old.id, said)
		}
		mw.exec(t, `UPDATE play_sessions SET position_at = position_at - interval '100 seconds' WHERE id = $1`, old.id)
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		out := mw.one.takes(t, mw.mia, old.id, n.id)
		ask := tv.handover(t)
		if answer != "" {
			mw.two.answers(t, mw.mia, ask["id"], answer)
		}
		a := <-out
		got := taken(t, what, a)
		if s := mw.state(t, old.id); s != "self moved to "+n.id {
			t.Errorf("%s: the old one %s", what, s)
		}
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
		return got, a.took
	}

	got, took := move("a silent device", "playing", "", "")
	if got != "1102 playing" && got != "1103 playing" {
		t.Errorf("a silent device that plays: %s, want 1102 playing", got)
	}
	if took < store.PlayHandover || took > store.PlayHandover+900*time.Millisecond {
		t.Errorf("a silent device: %v, want about 2 s", took)
	}
	got, took = move("one that can't", "loading", `{"rate":2}`, `{"done":false,"reason":"not_now"}`)
	if got != "1200 playing" && got != "1201 playing" {
		t.Errorf("loading at rate 2: %s, want 1200 playing", got)
	}
	if took > time.Second {
		t.Errorf("done false is taken without the wait: %v", took)
	}
	if got, _ = move("paused", "paused", "", `{"done":false,"reason":"not_now"}`); got != "1000 paused" {
		t.Errorf("paused: %s, want 1000 paused", got)
	}
	if got, _ = move("at the title's end", "playing", `{"durationSec":1050}`, `{"done":false,"reason":"not_now"}`); got != "1050 playing" {
		t.Errorf("at most the title's length: %s", got)
	}
	// A handover says where exactly, and whether it plays.
	if got, _ = move("handed over paused", "playing", "", `{"done":true,"state":"paused","positionSec":7}`); got != "7 paused" {
		t.Errorf("handed over paused: %s", got)
	}
	// Done without a position: taken as one that says nothing.
	if got, _ = move("done without a position", "paused", "", `{"done":true}`); got != "1000 paused" {
		t.Errorf("done without a position: %s", got)
	}

	// A place saved since the take began says more than what was counted.
	old := mw.playsAt(t, mw.mia, playTV, 1000, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	tv.handover(t)
	if code := mw.two.post(t, progressRoute, mw.mia, `{"position_sec":1009,"duration_sec":5400,"session":"`+old.id+`"}`); code != http.StatusNoContent {
		t.Fatalf("the place saved while handing over: %d", code)
	}
	// What the device beats while it hands over changes where, not whether it
	// played.
	mw.two.beats(t, mw.mia, old.id, `{"state":"paused","positionSec":1008}`)
	if got := taken(t, "a saved place", <-out); got != "1009 playing" {
		t.Errorf("a place saved since the take: %s, want 1009 playing", got)
	}

	// Never a position said: null.
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
	mw.exec(t, `DELETE FROM playback_progress`)
	silent := mw.two.opensFrom(t, mw.mia, castFilm, playTV, "", nil)
	n = mw.one.waiting(t, mw.mia, castFilm, playPhone, silent.id)
	out = mw.one.takes(t, mw.mia, silent.id, n.id)
	mw.two.answers(t, mw.mia, tv.handover(t)["id"], `{"done":false,"reason":"not_now"}`)
	if got := taken(t, "no position", <-out); got != "null playing" {
		t.Errorf("never said a position: %s", got)
	}
}

// An older app, without handover in can, is taken at once and counted on, and
// its next beat and play request say moved. A device that is not connected is
// taken where it last said or saved, not counted on. An extra has no saved
// place.
func Test14C13ADeviceThatIsNotAsked(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", nil)
	move := func(what, device string, saves string, over map[string]any) (string, askAnswer) {
		t.Helper()
		got := mw.two.opensFrom(t, mw.mia, castFilm, device, "", over)
		mw.two.beats(t, mw.mia, got.id, `{"state":"playing","positionSec":1000,"durationSec":5400}`)
		mw.exec(t, `UPDATE play_sessions SET position_at = position_at - interval '100 seconds' WHERE id = $1`, got.id)
		if saves != "" {
			if code := mw.two.post(t, progressRoute, mw.mia, saves); code != http.StatusNoContent {
				t.Fatalf("%s: the saved place: %d", what, code)
			}
		}
		n := mw.one.opensFrom(t, mw.mia, castFilm, playPhone, got.id, over)
		if n.from == nil {
			t.Fatalf("%s: %q, want from", what, n.text)
		}
		a := <-mw.one.takes(t, mw.mia, got.id, n.id)
		where := taken(t, what, a)
		code, text := mw.two.beat(t, mw.mia, got.id, `{"state":"playing","positionSec":1001}`)
		movedAway(t, what+": its beat", code, text)
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
		mw.exec(t, `DELETE FROM playback_progress`)
		return where, a
	}

	got, a := move("an older app", playTV, "", nil)
	if got != "1100 playing" && got != "1101 playing" {
		t.Errorf("an older app: %s, want 1100 playing", got)
	}
	if a.took > time.Second {
		t.Errorf("an older app is not waited for: %v", a.took)
	}
	tv.quiet(t, "an older app is asked nothing")

	got, a = move("one that is not connected", deviceN(1), "", nil)
	if got != "1000 playing" {
		t.Errorf("not connected: %s, want 1000, not counted on", got)
	}
	if a.took > time.Second {
		t.Errorf("one that is not connected is not waited for: %v", a.took)
	}
	// Saved since the beat, and less far: a seek back holds.
	if got, _ = move("a saved place", deviceN(1), `{"position_sec":900,"duration_sec":5400}`, nil); got != "900 playing" {
		t.Errorf("saved since the beat: %s, want 900", got)
	}
	// Saved before the beat says nothing.
	mw.two.post(t, progressRoute, mw.mia, `{"position_sec":2000,"duration_sec":5400}`)
	mw.exec(t, `UPDATE playback_progress SET updated_at = updated_at - interval '1 hour'`)
	if got, _ = move("an older place", deviceN(1), "", nil); got != "1000 playing" {
		t.Errorf("saved before the beat: %s, want 1000", got)
	}
	if got, _ = move("an extra", deviceN(1), `{"position_sec":900,"duration_sec":5400}`, map[string]any{"extraId": castExtra}); got != "1000 playing" {
		t.Errorf("an extra has no saved place: %s, want 1000", got)
	}
}

// What a take is refused with. Another account's session, in the path and in
// the body, is answered as one there is none of.
func Test14C13WhatATakeIsRefusedFor(t *testing.T) {
	mw := newMoveWorld(t)
	parent := bearerWith(t, mw.is, "parent-1", nil)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	others := mw.playsAt(t, parent, playTV, 100, "playing")
	theirs := mw.one.waiting(t, parent, castFilm, playPhone, others.id)
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	nobody := strings.Repeat("9", 32)

	for what, path := range map[string]string{"another account's": others.id, "none": nobody, "no id": "%00x", "its own": n.id} {
		takeRefused(t, "the path: "+what, <-mw.one.takes(t, mw.mia, path, n.id), http.StatusConflict, "not_waiting")
	}
	none := <-mw.one.takes(t, mw.mia, old.id, nobody)
	takeRefused(t, "a body of none", none, http.StatusGone, "session_ended")
	for what, id := range map[string]string{"another account's": theirs.id, "no id": "x"} {
		if a := <-mw.one.takes(t, mw.mia, others.id, id); a.code != none.code || a.text != none.text {
			t.Errorf("the body: %s: %d %q, want %d %q as of none", what, a.code, a.text, none.code, none.text)
		}
	}
	for _, body := range []string{`{}`, `{"session":""}`, `{"session":5}`, ``} {
		if a := <-mw.one.takesBody(t, mw.mia, old.id, body); a.code != http.StatusBadRequest {
			t.Errorf("the body %q: %d %q, want 400", body, a.code, a.text)
		}
	}
	if s, w := mw.state(t, others.id), mw.state(t, theirs.id); s != "alive" || w != "alive" {
		t.Errorf("another account's sessions: %s, %s", s, w)
	}
	tv.quiet(t, "a refused take asks nothing")

	// The old device has gone on: it plays on, the new one has ended, and the
	// device is not asked. The title is the item and the extra.
	for what, beat := range map[string]string{
		"another item":   `{"state":"playing","itemId":"` + castOther + `","positionSec":1}`,
		"an extra of it": `{"state":"playing","itemId":"` + castFilm + `","extraId":"` + castExtra + `","positionSec":1}`,
	} {
		old = mw.playsAt(t, mw.mia, playTV, 100, "playing")
		n = mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		mw.two.beats(t, mw.mia, old.id, beat)
		takeRefused(t, what, <-mw.one.takes(t, mw.mia, old.id, n.id), http.StatusConflict, "other_title")
		if s, w := mw.state(t, old.id), mw.state(t, n.id); s != "alive" || w != "self" {
			t.Errorf("%s: the old %s, the new %s; want alive and ended by self", what, s, w)
		}
		tv.quiet(t, what+" asks nothing")
		takeRefused(t, what+", again", <-mw.one.takes(t, mw.mia, old.id, n.id), http.StatusGone, "session_ended")
	}
}

// An admin's stop of the old one ends the one that waits for it, the same way;
// of the waiting one, that one alone; of an old one that had ended, nothing.
// The person's own stop leaves the waiting one.
func Test14C13AStopOfOneOfTheTwo(t *testing.T) {
	mw := newMoveWorld(t)
	admin := adminNamed(t, mw.is)
	stop := func(id string) int {
		code, _ := mw.one.ask(t, http.MethodDelete, adminStreamsRoute+"/"+id, admin, "")
		return code
	}
	pair := func() (string, string) {
		t.Helper()
		old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
		return old.id, mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id).id
	}

	old, n := pair()
	if code := stop(old); code != http.StatusNoContent {
		t.Fatalf("the stop: %d", code)
	}
	for _, id := range []string{old, n} {
		if code, text := mw.two.beat(t, mw.mia, id, `{"state":"playing"}`); code != http.StatusGone || !strings.Contains(text, `"by":"admin"`) || !strings.Contains(text, `"name":"Alex"`) {
			t.Errorf("after the admin's stop of the old one: %d %q", code, text)
		}
	}
	old, n = pair()
	stop(n)
	if s, w := mw.state(t, old), mw.state(t, n); s != "alive" || w != "admin" {
		t.Errorf("a stop of the waiting one: the old %s, the new %s", s, w)
	}
	old, n = pair()
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+old, mw.mia, "")
	if code := stop(old); code != http.StatusGone {
		t.Errorf("a stop of one that had ended: %d", code)
	}
	if w := mw.state(t, n); w != "alive" {
		t.Errorf("an admin's stop of an old one that had ended: the waiting one %s", w)
	}
	old, n = pair()
	mw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds', waits_until = now() + interval '10 seconds' WHERE id = $1`, old)
	stop(old)
	if w := mw.state(t, n); w == "admin" {
		t.Errorf("an admin's stop of one that ran out: the waiting one %s", w)
	}
}

// The new session ends while the old device is asked: one that handed over has
// closed its player, so its session ends, moved; one that did not stays. 410
// either way.
func Test14C13TheNewOneEndsWhileTheOldIsAsked(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	for _, handed := range []bool{true, false} {
		old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		out := mw.one.takes(t, mw.mia, old.id, n.id)
		ask := tv.handover(t)
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
		if handed {
			mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":104}`)
		} else {
			mw.two.answers(t, mw.mia, ask["id"], `{"done":false,"reason":"not_now"}`)
		}
		takeRefused(t, "a take whose session ended meanwhile", <-out, http.StatusGone, "session_ended")
		want := "alive"
		if handed {
			want = "self moved to " + n.id
		}
		if s := mw.state(t, old.id); s != want {
			t.Errorf("handed over %v: the old one %s, want %s", handed, s, want)
		}
		if handed && mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND position_sec = 104`, old.id) != 1 {
			t.Error("the place handed over is not kept on the old one")
		}
	}
	// Another one waits now, for the same old one: the earlier's take ends
	// the old device it had hand over.
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	first := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, first.id)
	ask := tv.handover(t)
	second := mw.two.waiting(t, mw.mia, castFilm, deviceN(1), old.id)
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"paused","positionSec":104}`)
	takeRefused(t, "the earlier's take", <-out, http.StatusGone, "session_ended")
	if got := taken(t, "the later's take", <-mw.two.takes(t, mw.mia, old.id, second.id)); got != "104 paused" {
		t.Errorf("the later takes what was handed over: %s, want 104 paused", got)
	}
}

// A caller that is cut in the middle of a take: the take goes on, and a repeat
// is answered with what it wrote.
func Test14C13ACallerCutInTheMiddle(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	ctx, cut := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mw.one.URL+playSessionsRoute+"/"+old.id+"/take", strings.NewReader(`{"session":"`+n.id+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = mw.mia.Clone()
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	ask := tv.handover(t)
	cut()
	if err := <-done; err == nil {
		t.Fatal("the caller was not cut")
	}
	// The server has seen the caller go by now or will: the answer comes after.
	time.Sleep(200 * time.Millisecond)
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":104}`)
	eventually(t, "the take is written", func() bool {
		return mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND took_at IS NOT NULL`, n.id) == 1
	})
	if got := taken(t, "the repeat", <-mw.two.takes(t, mw.mia, old.id, n.id)); got != "104 playing" {
		t.Errorf("the repeat: %s, want 104 playing", got)
	}
}

// An instance that ends between asking the old device and writing: what the
// next take answers. Within 2.5 s of that take's arrival it asks nothing and
// waits for what that one writes; after, it asks again. It takes a place saved
// since the first take, else counts on, and the state is the one noted before
// the first asked.
func Test14C13AnInstanceThatEndsInTheMiddle(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	// gone is a take whose instance ended after its first step: asked, and
	// nothing written.
	gone := func() (old, n string) {
		t.Helper()
		o := mw.playsAt(t, mw.mia, playTV, 100, "playing")
		n = mw.one.waiting(t, mw.mia, castFilm, playPhone, o.id).id
		take, err := mw.st.BeginPlayTake(context.Background(), "kid-1", n, o.id, time.Now())
		if err != nil || take.Ask == nil {
			t.Fatalf("the first step: %+v, %v", take, err)
		}
		// The device paused, said so, and closed its player.
		mw.two.beats(t, mw.mia, o.id, `{"state":"paused","positionSec":105}`)
		return o.id, n
	}

	old, n := gone()
	a := <-mw.two.takes(t, mw.mia, old, n)
	if got := taken(t, "at once", a); got != "105 playing" {
		t.Errorf("a take at once after: %s, want 105 playing", got)
	}
	if a.took < 1500*time.Millisecond || a.took > 3500*time.Millisecond {
		t.Errorf("it waits to 2.5 s after the first's arrival: %v", a.took)
	}
	tv.quiet(t, "a take while another is under way asks nothing")

	// Later: it asks again. The device has closed its player and says it
	// can't; the place it saved for the first take counts.
	old, n = gone()
	mw.two.post(t, progressRoute, mw.mia, `{"position_sec":107,"duration_sec":5400,"session":"`+old+`"}`)
	mw.exec(t, `UPDATE play_sessions SET take_at = take_at - interval '3 seconds', take_first_at = take_first_at - interval '3 seconds' WHERE id = $1`, n)
	out := mw.two.takes(t, mw.mia, old, n)
	mw.two.answers(t, mw.mia, tv.handover(t)["id"], `{"done":false,"reason":"not_now"}`)
	if got := taken(t, "3 s later", <-out); got != "107 playing" {
		t.Errorf("a take 3 s after: %s, want 107 playing", got)
	}
}

// Of two takes of one session at once, one asks; both answer the same.
func Test14C13TwoTakesAtOnce(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	first := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	second := mw.two.takes(t, mw.mia, old.id, n.id)
	tv.quiet(t, "the second asks nothing")
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"paused","positionSec":104}`)
	a, b := <-first, <-second
	if got := taken(t, "the first", a); got != "104 paused" || a.text != b.text || b.code != a.code {
		t.Errorf("two at once: %d %q and %d %q", a.code, a.text, b.code, b.text)
	}
	if b.took > 1500*time.Millisecond {
		t.Errorf("the second is answered once the first has written: %v", b.took)
	}
}

// A place saved by the player of a moved session is refused, however late it
// was played, and marks nothing watched; every other one is saved as before.
func Test14C13ALatePlaceIsRefused(t *testing.T) {
	mw := newMoveWorld(t)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	save := func(position int, more string) (int, string) {
		t.Helper()
		return mw.one.ask(t, http.MethodPost, progressRoute, mw.mia, fmt.Sprintf(`{"position_sec":%d,"duration_sec":5400%s}`, position, more))
	}
	saved := func() int {
		return mw.count(t, `SELECT COALESCE(max(position_sec), 0) FROM playback_progress WHERE user_id = 'kid-1'`)
	}
	if code, text := save(101, `,"session":"`+old.id+`"`); code != http.StatusNoContent || saved() != 101 {
		t.Fatalf("before the take: %d %q, %d", code, text, saved())
	}
	taken(t, "the take", <-mw.one.takes(t, mw.mia, old.id, n.id))
	for what, more := range map[string]string{"a place": ``, "one sent with its age": `,"played_ms_ago":5000`, "a dismiss": `,"dismiss":true`} {
		code, text := save(5390, `,"session":"`+old.id+`"`+more)
		movedAway(t, what, code, text)
		if saved() != 101 || mw.count(t, `SELECT count(*) FROM watched_history`) != 0 {
			t.Errorf("%s was written: %d", what, saved())
		}
	}
	closed := mw.playsAt(t, mw.mia, deviceN(1), 5, "playing")
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+closed.id, mw.mia, "")
	ranOut := mw.playsAt(t, mw.mia, deviceN(2), 5, "playing")
	mw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, ranOut.id)
	other := mw.playsAt(t, bearerWith(t, mw.is, "parent-1", nil), playTV, 5, "playing")
	mw.exec(t, `UPDATE play_sessions SET moved_to = $2 WHERE id = $1`, other.id, strings.Repeat("9", 32))
	for i, more := range []string{``, `,"session":"` + n.id + `"`, `,"session":"` + closed.id + `"`, `,"session":"` + ranOut.id + `"`,
		`,"session":"` + strings.Repeat("9", 32) + `"`, `,"session":"nonsense"`, `,"session":"` + other.id + `"`,
		`,"session":"` + n.id + `","played_ms_ago":0`} {
		if code, text := save(200+i, more); code != http.StatusNoContent || saved() != 200+i {
			t.Errorf("a place with %q: %d %q, saved %d", more, code, text, saved())
		}
	}
}

// A place being written as the take comes stands: the take waits for it. One
// that comes while the take writes waits for that, and is refused.
func Test14C13APlaceAsTheTakeComes(t *testing.T) {
	mw := newMoveWorld(t)
	ctx := context.Background()
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	c, err := pgx.Connect(ctx, mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	// A save under way holds the session's row, as its statement does.
	saving, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := saving.Exec(ctx, `SELECT moved_to FROM play_sessions WHERE id = $1 FOR SHARE`, old.id); err != nil {
		t.Fatal(err)
	}
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	select {
	case a := <-out:
		t.Fatalf("the take did not wait for the place being written: %d %q", a.code, a.text)
	case <-time.After(300 * time.Millisecond):
	}
	if err := saving.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	taken(t, "the take", <-out)

	// A take under way holds it: the save waits, and then sees it moved.
	old = mw.playsAt(t, mw.mia, playTV, 100, "playing")
	moving, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moving.Exec(ctx, `UPDATE play_sessions SET ended_at = now(), ended_by = 'self', moved_to = $2 WHERE id = $1`, old.id, n.id); err != nil {
		t.Fatal(err)
	}
	codes := make(chan int, 2)
	for _, more := range []string{``, `,"played_ms_ago":10`} {
		go func() {
			codes <- mw.one.post(t, progressRoute, mw.mia, `{"position_sec":300,"duration_sec":5400,"session":"`+old.id+`"`+more+`}`)
		}()
	}
	select {
	case got := <-codes:
		t.Fatalf("a save did not wait for the take: %d", got)
	case <-time.After(300 * time.Millisecond):
	}
	if err := moving.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := <-codes; got != http.StatusGone {
			t.Errorf("a place that came as the take wrote: %d, want 410", got)
		}
	}
	if got := mw.count(t, `SELECT count(*) FROM playback_progress WHERE position_sec = 300`); got != 0 {
		t.Error("the late place was written")
	}
}

// The old one closes while its last place is still being written: the take
// waits for that write, and goes on from the place it wrote.
func Test14C13APlaceUnderWayOfAnOldOneThatClosed(t *testing.T) {
	mw := newMoveWorld(t)
	ctx := context.Background()
	old := mw.playsAt(t, mw.mia, playTV, 2000, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+old.id, mw.mia, "")
	c, err := pgx.Connect(ctx, mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	saving, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// As a save writes: its title's row, and the session's row held.
	for sql, arg := range map[string]string{
		`INSERT INTO playback_progress (user_id, item_id, position_sec, duration_sec, updated_at) VALUES ('kid-1', $1, 2025, 5400, now())`: castFilm,
		`SELECT moved_to FROM play_sessions WHERE id = $1 FOR SHARE`: old.id,
	} {
		if _, err := saving.Exec(ctx, sql, arg); err != nil {
			t.Fatal(err)
		}
	}
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	select {
	case a := <-out:
		t.Fatalf("the take did not wait for the place being written: %d %q", a.code, a.text)
	case <-time.After(300 * time.Millisecond):
	}
	if err := saving.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := taken(t, "the take", <-out); got != "2025 playing" {
		t.Errorf("the take: %s, want 2025 playing", got)
	}
}

// A phone takes over the cast it runs itself: that is another device. The
// phone is asked to hand over, with cast.
func Test14C13APhoneTakesOverItsOwnCast(t *testing.T) {
	mw := newMoveWorld(t)
	phone, _ := mw.two.connects(t, mw.mia, playPhone, "Phone", handsOver)
	cast := mw.playsAt(t, mw.mia, playPhone+"/cast", 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, cast.id)
	out := mw.one.takes(t, mw.mia, cast.id, n.id)
	ask := phone.handover(t)
	if ask["cast"] != true || ask["do"] != "handover" || ask["from"] != "Phone" {
		t.Errorf("the phone is asked %v, want the handover of its cast", ask)
	}
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":101}`)
	if got := taken(t, "the take", <-out); got != "101 playing" {
		t.Errorf("the take: %s", got)
	}
}

// Handover is chino-api's own: the other devices are not told that a device
// can, an ask for it is unknown, and nothing an ask carries takes the place of
// its id, from and until. A start may name the session to take over.
func Test14C13HandoverIsTheServersOwn(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	phone, others := mw.one.connects(t, mw.mia, playPhone, "Phone", nil)
	if can := fmt.Sprint(others[0].(map[string]any)["can"]); strings.Contains(can, "handover") || !strings.Contains(can, "start") {
		t.Errorf("the phone is told that the TV can %s", can)
	}
	session := strings.Repeat("9", 32)
	for _, body := range []string{`{"do":"handover","itemId":"` + castFilm + `"}`, `{"do":"start","itemId":"` + castFilm + `","session":"x"}`,
		`{"do":"play","id":"x"}`, `{"do":"play","until":1}`, `{"do":"play","from":"x"}`, `{"do":"play","session":"` + session + `"}`} {
		a := <-mw.one.asks(t, mw.mia, tv.ref, body)
		takeRefused(t, body, a, http.StatusBadRequest, "ask_unknown")
	}
	out := mw.one.asks(t, mw.mia, tv.ref, `{"by":"`+phone.ref+`","do":"start","itemId":"`+castFilm+`","session":"`+session+`"}`)
	ask := tv.handover(t)
	if ask["session"] != session || ask["from"] != "Phone" {
		t.Errorf("a start that moves reaches the TV as %v", ask)
	}
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true}`)
	<-out
}

// /api/config says that streams can be moved, and /metrics counts the takes by
// how they came out.
func Test14C13TheServerSaysItMovesAndCountsTheTakes(t *testing.T) {
	mw := newMoveWorld(t)
	if _, config := mw.one.ask(t, http.MethodGet, "/api/config", http.Header{}, ""); !strings.Contains(config, `"device_moves":true`) {
		t.Errorf("/api/config: %s, want features.device_moves", config)
	}
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	counted := func() (out map[string]int) {
		t.Helper()
		out = map[string]int{}
		_, text := mw.one.ask(t, http.MethodGet, "/metrics", http.Header{}, "")
		for _, line := range strings.Split(text, "\n") {
			rest, ok := strings.CutPrefix(line, `chino_api_play_takes_total{outcome="`)
			if !ok {
				continue
			}
			outcome, n, _ := strings.Cut(rest, `"} `)
			out[outcome], _ = strconv.Atoi(n)
		}
		return out
	}
	before := counted()
	// Handed over, then counted on, ended before, another title, refused.
	for _, answer := range []string{`{"done":true,"state":"playing","positionSec":1}`, `{"done":false,"reason":"not_now"}`} {
		old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		out := mw.one.takes(t, mw.mia, old.id, n.id)
		mw.two.answers(t, mw.mia, tv.handover(t)["id"], answer)
		taken(t, "a take", <-out)
		// A repeat is no take more.
		taken(t, "its repeat", <-mw.one.takes(t, mw.mia, old.id, n.id))
	}
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+old.id, mw.mia, "")
	taken(t, "a take of one that ended", <-mw.one.takes(t, mw.mia, old.id, n.id))
	old = mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n = mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.two.beats(t, mw.mia, old.id, `{"itemId":"`+castAdult+`"}`)
	takeRefused(t, "another title", <-mw.one.takes(t, mw.mia, old.id, n.id), http.StatusConflict, "other_title")
	takeRefused(t, "a session that ended with that", <-mw.one.takes(t, mw.mia, old.id, n.id), http.StatusGone, "session_ended")
	after := counted()
	for _, outcome := range []string{store.PlayTakeHandedOver, store.PlayTakeCountedOn, store.PlayTakeEndedBefore, store.PlayTakeOtherTitle, store.PlayTakeRefused} {
		if got := after[outcome] - before[outcome]; got != 1 {
			t.Errorf("takes %s: %d more, want 1", outcome, got)
		}
	}
}

// An old one that reached the end of its 6 hours before the wait was over
// ended then, though nothing has written it: the one that waited for it counts
// like any other.
func Test14C13AnOldOneAtTheEndOfItsTime(t *testing.T) {
	mw := newMoveWorld(t)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	mw.exec(t, `UPDATE play_sessions SET expires_at = now() - interval '5 seconds' WHERE id = $1`, old.id)
	mw.later(t, n.id, 21*time.Second)
	if code, text := mw.two.beat(t, mw.mia, n.id, `{"state":"paused"}`); code != http.StatusNoContent {
		t.Errorf("the one that waited: %d %q, want 204", code, text)
	}
	if got := taken(t, "its take", <-mw.one.takes(t, mw.mia, old.id, n.id)); got != "100 playing" {
		t.Errorf("its take: %s, want 100 playing", got)
	}
}

// A take waits for a write of its own session that is under way, and reads
// what that left.
func Test14C13ATakeWaitsForAWriteOfItsSession(t *testing.T) {
	mw := newMoveWorld(t)
	ctx := context.Background()
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	c, err := pgx.Connect(ctx, mw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	ending, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ending.Exec(ctx, `UPDATE play_sessions SET ended_at = now(), ended_by = 'self' WHERE id = $1`, n.id); err != nil {
		t.Fatal(err)
	}
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	select {
	case a := <-out:
		t.Fatalf("the take did not wait for the end being written: %d %q", a.code, a.text)
	case <-time.After(300 * time.Millisecond):
	}
	if err := ending.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	takeRefused(t, "the take of one that ended under it", <-out, http.StatusGone, "session_ended")
	if s := mw.state(t, old.id); s != "alive" {
		t.Errorf("the old one: %s, want alive", s)
	}
}

// An old device that hands over after an admin stopped it: the admin's end
// stays, and it is not moved.
func Test14C13AnAdminsStopOfOneThatIsAsked(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	if code, text := mw.one.ask(t, http.MethodDelete, adminStreamsRoute+"/"+old.id, adminNamed(t, mw.is), ""); code != http.StatusNoContent {
		t.Fatalf("the stop: %d %q", code, text)
	}
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":104}`)
	takeRefused(t, "the take", <-out, http.StatusGone, "session_ended")
	if s := mw.state(t, old.id); s != "admin" {
		t.Errorf("the old one: %s, want admin's, not moved", s)
	}
	if code, text := mw.two.beat(t, mw.mia, old.id, `{"state":"playing"}`); code != http.StatusGone || !strings.Contains(text, `"by":"admin"`) || strings.Contains(text, "moved") {
		t.Errorf("the old one's beat: %d %q, want 410 by admin", code, text)
	}
}

// The new session ends while the old device is asked, and that one has gone
// on: it has handed over all the same, so its session ends, moved, and keeps
// the place of the title it has.
func Test14C13AnOldOneThatGoesOnAsTheNewOneEnds(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	mw.two.beats(t, mw.mia, old.id, `{"state":"playing","itemId":"`+castOther+`","positionSec":7}`)
	mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"paused","positionSec":104}`)
	takeRefused(t, "the take", <-out, http.StatusGone, "session_ended")
	if s := mw.state(t, old.id); s != "self moved to "+n.id {
		t.Errorf("the old one: %s, want moved", s)
	}
	if mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND item_id = $2 AND position_sec = 7 AND state = 'playing'`, old.id, castOther) != 1 {
		t.Error("the old one's row does not keep what it has of the title it has")
	}
}

// A device that is left out (shown false) takes over: the old one is asked,
// and told nobody's name.
func Test14C13AnAskerThatIsNotShownIsNotNamed(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	mw.one.connects(t, mw.mia, playPhone, "Phone", map[string]any{"shown": false})
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	if from, there := ask["from"]; !there || from != nil {
		t.Errorf("the TV is asked %v, want from null", ask)
	}
	mw.two.answers(t, mw.mia, ask["id"], `{"done":true,"state":"playing","positionSec":101}`)
	taken(t, "the take", <-out)
}

// A start behind a dump, which holds the table of the sessions for longer:
// the migration gives up after 5 seconds, so that no beat waits longer behind
// it, and the next start applies it.
func Test14C13AStartBehindADump(t *testing.T) {
	dw := newDeviceWorld(t)
	ctx := context.Background()
	// The database as the version before left it.
	dw.exec(t, `ALTER TABLE play_sessions DROP COLUMN waits_for, DROP COLUMN waits_until, DROP COLUMN take_first_at,
		DROP COLUMN take_at, DROP COLUMN took_at, DROP COLUMN took_position, DROP COLUMN took_state, DROP COLUMN moved_to`)
	dw.exec(t, `DELETE FROM schema_migrations WHERE version = '022_play_moves.sql'`)
	c, err := pgx.Connect(ctx, dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	dump, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dump.Exec(ctx, `LOCK TABLE play_sessions IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	first, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	at := time.Now()
	err = dw.st.Migrate(first)
	took := time.Since(at)
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "55P03" || took < 5*time.Second || took > 10*time.Second {
		t.Fatalf("a start behind a dump: %v after %v, want it to give up after 5 s", err, took)
	}
	if err := dump.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := dw.st.Migrate(ctx); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if n := dw.count(t, `SELECT count(moved_to) + count(waits_for) FROM play_sessions`); n != 0 {
		t.Errorf("the columns: %d", n)
	}
}

// An earlier chino-api on the same database, as while an update runs: what it
// writes leaves what a move keeps as it was, and it knows no waiting.
func Test14C13AnEarlierInstanceBeside(t *testing.T) {
	mw := newMoveWorld(t)
	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	// Its opening, as it writes one.
	earlier := strings.Repeat("e", 32)
	mw.exec(t, `INSERT INTO play_sessions (id, user_id, user_name, kind, item_id, extra_id,
		   device_id, device_name, device_kind, client, max_height, expires_at, started_at, device_shown)
		 VALUES ($1, 'kid-1', '', 'play', $2, NULL, $3, 'Old', 'tv', 'app', NULL, now() + interval '6 hours', now(), NULL)`,
		earlier, castFilm, deviceN(1))
	if n := mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND waits_for IS NULL AND waits_until IS NULL AND take_at IS NULL
		AND take_first_at IS NULL AND took_at IS NULL AND took_position IS NULL AND took_state IS NULL AND moved_to IS NULL`, earlier); n != 1 {
		t.Error("its opening writes what a move keeps")
	}
	mw.one.beats(t, mw.mia, earlier, `{"state":"playing","positionSec":1}`)
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, earlier)
	// Its beat of a session that was not taken over in time: it knows of no
	// waiting and keeps it, and this one still says that it ran out.
	mw.later(t, n.id, 21*time.Second)
	mw.exec(t, `UPDATE play_sessions SET last_beat_at = now(), state = 'playing' WHERE id = $1 AND ended_at IS NULL AND expires_at > now()
		AND (kind = 'download' OR last_beat_at > now() - interval '90 seconds')`, n.id)
	if code, _ := mw.one.beat(t, mw.mia, n.id, `{"state":"playing"}`); code != http.StatusGone {
		t.Errorf("a session that was not taken over, beaten at an earlier instance: %d, want 410 here", code)
	}
	// Its end of a moved session, as it would write one, changes nothing of
	// the move.
	moved := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	taken(t, "the take", <-mw.one.takes(t, mw.mia, old.id, moved.id))
	mw.exec(t, `UPDATE play_sessions SET ended_at = now(), ended_by = 'self' WHERE id = $1 AND user_id = 'kid-1' AND ended_at IS NULL`, old.id)
	code, text := mw.one.beat(t, mw.mia, old.id, `{"state":"playing"}`)
	movedAway(t, "after an earlier instance's end", code, text)
}

// An old device that has gone on to another title and has then ended, closed
// or run out, is taken as one that ended before: what it says by then is of
// the other title, so the new one goes on from the place saved for its own
// title since the old session began, and playing where nothing was noted. The
// old session is left as it ended: its late place of the other title is
// written.
func Test14C13AnOldOneOnAnotherTitleThatEnded(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	saves := func(item string, at int, session string) int {
		t.Helper()
		return mw.two.post(t, "/api/v1/items/"+item+"/progress", mw.mia,
			fmt.Sprintf(`{"position_sec":%d,"duration_sec":5400,"session":%q}`, at, session))
	}
	goesOn := func(old string) {
		t.Helper()
		mw.two.beats(t, mw.mia, old, `{"state":"paused","itemId":"`+castOther+`","positionSec":1}`)
	}
	closes := func(id string) {
		t.Helper()
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+id, mw.mia, "")
	}
	// over takes old by n, which must be taken as one that ended.
	over := func(what, old, n, want, kept string, a askAnswer) {
		t.Helper()
		if got := taken(t, what, a); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
		if s := mw.state(t, old); s != kept {
			t.Errorf("%s: the old one %s, want %s", what, s, kept)
		}
		if s := mw.state(t, n); s != "alive" {
			t.Errorf("%s: the new one %s, want alive", what, s)
		}
		if got := taken(t, what+", again", <-mw.one.takes(t, mw.mia, old, n)); got != want {
			t.Errorf("%s, again: %s, want %s", what, got, want)
		}
		closes(n)
		mw.exec(t, `DELETE FROM playback_progress`)
	}

	for how, kept := range map[string]string{"closed": "self", "run out": "timeout"} {
		for saved, want := range map[string]string{"": "null playing", "before the old one began": "null playing", "since": "3000 playing"} {
			what := how + ", saved " + saved
			if saved == "before the old one began" {
				saves(castFilm, 2000, "")
				mw.exec(t, `UPDATE playback_progress SET updated_at = updated_at - interval '1 hour'`)
			}
			old := mw.playsAt(t, mw.mia, playTV, 100, "paused")
			if saved == "since" {
				saves(castFilm, 3000, old.id)
			}
			n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
			goesOn(old.id)
			if how == "closed" {
				closes(old.id)
			} else {
				mw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '91 seconds' WHERE id = $1`, old.id)
			}
			over(what, old.id, n.id, want, kept, <-mw.one.takes(t, mw.mia, old.id, n.id))
			if code := saves(castOther, 7, old.id); code != http.StatusNoContent {
				t.Errorf("%s: its late place of the other title: %d, want 204", what, code)
			}
			tv.quiet(t, what+" asks nothing")
		}
	}

	// An extra has no saved place.
	extra := map[string]any{"extraId": castExtra}
	old := mw.two.opensFrom(t, mw.mia, castFilm, playTV, "", extra)
	n := mw.one.opensFrom(t, mw.mia, castFilm, playPhone, old.id, extra)
	saves(castFilm, 3000, old.id)
	goesOn(old.id)
	closes(old.id)
	over("an extra", old.id, n.id, "null playing", "self", <-mw.one.takes(t, mw.mia, old.id, n.id))

	// It goes on and closes while it is asked, and hands nothing over: the
	// state is the one noted before it was asked.
	old = mw.playsAt(t, mw.mia, playTV, 100, "paused")
	n = mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	goesOn(old.id)
	closes(old.id)
	mw.two.answers(t, mw.mia, ask["id"], `{"done":false,"reason":"not_now"}`)
	over("ended while it was asked", old.id, n.id, "null paused", "self", <-out)
}

// A device that is there, did not hand over and never said a place is taken
// at the place it saved since its session began, not counted on. One saved
// before counts for nothing, an extra has none, and where it said a place, that
// one stays before an older saved one.
func Test14C13ADeviceThatSavedAPlaceAndNeverSaidOne(t *testing.T) {
	mw := newMoveWorld(t)
	for _, can := range []map[string]any{nil, handsOver} {
		device := deviceN(1)
		if can != nil {
			device = playTV
		}
		tv, _ := mw.two.connects(t, mw.mia, device, "TV", can)
		move := func(what, save, when string, over map[string]any) string {
			t.Helper()
			old := mw.two.opensFrom(t, mw.mia, castFilm, device, "", over)
			mw.two.beats(t, mw.mia, old.id, `{"state":"playing"}`)
			if save != "" {
				mw.two.post(t, progressRoute, mw.mia, `{"position_sec":`+save+`,"duration_sec":5400,"session":"`+old.id+`"}`)
			}
			if when == "before the session" {
				mw.exec(t, `UPDATE playback_progress SET updated_at = updated_at - interval '1 hour'`)
			}
			n := mw.one.opensFrom(t, mw.mia, castFilm, playPhone, old.id, over)
			out := mw.one.takes(t, mw.mia, old.id, n.id)
			if can != nil {
				mw.two.answers(t, mw.mia, tv.handover(t)["id"], `{"done":false,"reason":"not_now"}`)
			}
			got := taken(t, what, <-out)
			mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
			mw.exec(t, `DELETE FROM playback_progress`)
			return got
		}
		if got := move("saved since", "3000", "", nil); got != "3000 playing" {
			t.Errorf("saved, never said, can %v: %s, want 3000 playing", can != nil, got)
		}
		if got := move("saved before", "3000", "before the session", nil); got != "null playing" {
			t.Errorf("saved before the session, can %v: %s, want null playing", can != nil, got)
		}
		if got := move("an extra", "3000", "", map[string]any{"extraId": castExtra}); got != "null playing" {
			t.Errorf("an extra, can %v: %s, want null playing", can != nil, got)
		}
	}

	// It said 100, 20 seconds ago, and saved 3000 since, before the take: what
	// it said, counted on.
	mw.two.connects(t, mw.mia, deviceN(2), "Older", nil)
	old := mw.playsAt(t, mw.mia, deviceN(2), 100, "playing")
	mw.exec(t, `UPDATE play_sessions SET position_at = position_at - interval '20 seconds' WHERE id = $1`, old.id)
	mw.two.post(t, progressRoute, mw.mia, `{"position_sec":3000,"duration_sec":5400,"session":"`+old.id+`"}`)
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	if got := taken(t, "a beat's place and a saved one", <-mw.one.takes(t, mw.mia, old.id, n.id)); got != "120 playing" && got != "121 playing" {
		t.Errorf("a beat's place and a saved one: %s, want 120 playing", got)
	}
}

// A device that hands over with a state and no place is taken at what is
// known of the place, and plays or stays paused as it said.
func Test14C13AStateWithoutAPlaceCounts(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	for was, said := range map[string]string{"playing": "paused", "paused": "playing"} {
		old := mw.playsAt(t, mw.mia, playTV, 100, was)
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		out := mw.one.takes(t, mw.mia, old.id, n.id)
		mw.two.answers(t, mw.mia, tv.handover(t)["id"], `{"done":true,"state":"`+said+`"}`)
		got := taken(t, was, <-out)
		if position, state, _ := strings.Cut(got, " "); (position != "100" && position != "101") || state != said {
			t.Errorf("was %s, handed over %s without a place: %s", was, said, got)
		}
		if mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND state = $2`, old.id, said) != 1 {
			t.Errorf("was %s: the old one does not keep %s", was, said)
		}
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
	}
}

// An old device that goes on to the next title while it is asked, and hands
// over, has handed the stream over: the take answers with what it said, or
// where it said no place with the one saved for the take's title, and never
// with anything of the next title. Its session ends, moved, and keeps the
// place of the title it has. One that did not hand over plays on:
// other_title.
func Test14C13AnOldOneThatGoesOnAndHandsOver(t *testing.T) {
	mw := newMoveWorld(t)
	tv, _ := mw.two.connects(t, mw.mia, playTV, "TV", handsOver)
	for what, c := range map[string]struct {
		saved, during, answer, want string
	}{
		"a place and a state":   {answer: `{"done":true,"state":"playing","positionSec":104}`, want: "104 playing"},
		"no state":              {answer: `{"done":true,"positionSec":104}`, want: "104 paused"},
		"no place":              {answer: `{"done":true}`, want: "null paused"},
		"saved before the take": {saved: "3000", answer: `{"done":true}`, want: "3000 paused"},
		"saved as it was asked": {saved: "3000", during: "3100", answer: `{"done":true}`, want: "3100 paused"},
	} {
		old := mw.playsAt(t, mw.mia, playTV, 100, "paused")
		save := func(at string) {
			t.Helper()
			if at != "" {
				mw.two.post(t, progressRoute, mw.mia, `{"position_sec":`+at+`,"duration_sec":5400,"session":"`+old.id+`"}`)
			}
		}
		save(c.saved)
		n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
		out := mw.one.takes(t, mw.mia, old.id, n.id)
		ask := tv.handover(t)
		save(c.during)
		mw.two.beats(t, mw.mia, old.id, `{"state":"playing","itemId":"`+castOther+`","positionSec":7}`)
		mw.two.answers(t, mw.mia, ask["id"], c.answer)
		if got := taken(t, what, <-out); got != c.want {
			t.Errorf("%s: %s, want %s", what, got, c.want)
		}
		if s := mw.state(t, old.id); s != "self moved to "+n.id {
			t.Errorf("%s: the old one %s, want moved", what, s)
		}
		if mw.count(t, `SELECT count(*) FROM play_sessions WHERE id = $1 AND item_id = $2 AND position_sec = 7 AND state = 'playing'`, old.id, castOther) != 1 {
			t.Errorf("%s: the old one's row does not keep what it has of the title it has", what)
		}
		mw.one.ask(t, http.MethodDelete, playSessionsRoute+"/"+n.id, mw.mia, "")
		mw.exec(t, `DELETE FROM playback_progress`)
	}

	old := mw.playsAt(t, mw.mia, playTV, 100, "playing")
	n := mw.one.waiting(t, mw.mia, castFilm, playPhone, old.id)
	out := mw.one.takes(t, mw.mia, old.id, n.id)
	ask := tv.handover(t)
	mw.two.beats(t, mw.mia, old.id, `{"state":"playing","itemId":"`+castOther+`","positionSec":7}`)
	mw.two.answers(t, mw.mia, ask["id"], `{"done":false,"reason":"not_now"}`)
	takeRefused(t, "one that did not hand over", <-out, http.StatusConflict, "other_title")
	if s, w := mw.state(t, old.id), mw.state(t, n.id); s != "alive" || w != "self" {
		t.Errorf("one that did not hand over: the old %s, the new %s", s, w)
	}
}
