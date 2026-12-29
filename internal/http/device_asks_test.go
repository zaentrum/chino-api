package http

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// What one of a person's devices asks of another (14.C12), over real
// connections, against a real database.

// everyAsk is a device's can with the whole list.
var everyAsk = map[string]any{"can": deviceCan}

// askAnswer is an ask's answer.
type askAnswer struct {
	code int
	body map[string]any
	text string
	took time.Duration
}

// asks sends the ask body to the device ref, and answers once it is answered.
func (in *instance) asks(t *testing.T, header http.Header, ref, body string) <-chan askAnswer {
	t.Helper()
	out := make(chan askAnswer, 1)
	from := time.Now()
	go func() {
		defer close(out) // a request that fails has the answer 0
		a := askAnswer{}
		a.code, a.text = in.ask(t, http.MethodPost, "/api/v1/me/devices/"+ref+"/ask", header, body)
		_ = json.Unmarshal([]byte(a.text), &a.body)
		a.took = time.Since(from)
		out <- a
	}()
	return out
}

// answers sends body as the device's answer to the ask id.
func (in *instance) answers(t *testing.T, header http.Header, id any, body string) {
	t.Helper()
	if code, text := in.ask(t, http.MethodPost, fmt.Sprintf("/api/v1/me/devices/asks/%v", id), header, body); code != http.StatusNoContent || text != "" {
		t.Errorf("the answer %s: %d %q, want 204", body, code, text)
	}
}

// Every ask of the list reaches the device, at another instance, with its
// values and the name of the device that asks, and its answer comes back.
func Test14C12AnAskReachesTheDeviceAndItsAnswerComesBack(t *testing.T) {
	dw := newDeviceWorld(t)
	one, two := dw.instance(t), dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := one.connects(t, mia, playPhone, "Phone", nil)
	tv, _ := two.connects(t, mia, playTV, "Living Room TV", everyAsk)
	other, _ := two.connects(t, mia, deviceN(1), "Tablet", nil)
	tv.next(t, "the tablet's coming")
	for ask, want := range map[string]string{
		`{"do":"play"}`: `{"do":"play"}`, `{"do":"stop"}`: `{"do":"stop"}`,
		`{"do":"seek","positionSec":1200}`:           `{"do":"seek","positionSec":1200}`,
		`{"do":"skip","part":"intro"}`:               `{"do":"skip","part":"intro"}`,
		`{"do":"audio","track":"a1"}`:                `{"do":"audio","track":"a1"}`,
		`{"do":"subtitles","track":null}`:            `{"do":"subtitles","track":null}`,
		`{"do":"volume","level":0}`:                  `{"do":"volume","level":0}`,
		`{"do":"volume","muted":true}`:               `{"do":"volume","muted":true}`,
		`{"do":"start","itemId":"` + castFilm + `"}`: `{"do":"start","itemId":"` + castFilm + `"}`,
		`{"do":"start","itemId":"` + castFilm + `","extraId":null,"positionSec":7,"audio":"a0","subtitle":null,"paused":true}`: `{"audio":"a0","do":"start","extraId":null,"itemId":"` + castFilm + `","paused":true,"positionSec":7,"subtitle":null}`,
	} {
		answer := one.asks(t, mia, tv.ref, strings.Replace(ask, "{", `{"by":"`+phone.ref+`",`, 1))
		e := tv.next(t, ask)
		id := e.data["id"]
		if e.name != "ask" || e.data["from"] != "Phone" || id == nil {
			t.Fatalf("%s reaches the TV as %v", ask, e)
		}
		delete(e.data, "id")
		delete(e.data, "from")
		delete(e.data, "until") // AnAskHoldsFromItsArrival
		if b, _ := json.Marshal(e.data); string(b) != want {
			t.Errorf("%s reaches the TV as %s", ask, b)
		}
		two.answers(t, mia, id, `{"done":true,"state":"playing","positionSec":1200}`)
		if a := <-answer; a.code != http.StatusOK || a.body["state"] != "playing" || a.body["positionSec"] != 1200.0 || len(a.body) != 2 {
			t.Errorf("%s is answered %d %s", ask, a.code, a.text)
		}
		time.Sleep(110 * time.Millisecond) // under the limit of asks
	}
	other.quiet(t, "what is asked of the TV")

	// Without by, or with one that is no device of the account's that is there
	// and shown, the ask is carried and nobody is named; the device refuses
	// with its reason.
	stranger, _ := one.connects(t, bearerWith(t, dw.is, "parent-1", nil), playPhone, "Another's", nil)
	hidden, _ := one.connects(t, mia, deviceN(2), "Hidden", map[string]any{"shown": false})
	other.close()
	eventually(t, "the tablet's end is written", func() bool {
		return dw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NOT NULL`) == 1
	})
	for what, by := range map[string]string{"no by": ``, "a guessed one": `,"by":"d_AAAAAAAAAAAAAAAAAAAAAA"`, "null": `,"by":null`,
		"another account's": `,"by":"` + stranger.ref + `"`, "a left-out device's": `,"by":"` + hidden.ref + `"`, "one that closed": `,"by":"` + other.ref + `"`} {
		answer := two.asks(t, mia, tv.ref, `{"do":"play"`+by+`}`)
		e := tv.next(t, what)
		if from, there := e.data["from"]; e.name != "ask" || !there || from != nil {
			t.Errorf("an ask with %s: %v, want from null", what, e)
		}
		one.answers(t, mia, e.data["id"], `{"done":false,"reason":"needs_click"}`)
		if a := <-answer; a.code != http.StatusConflict || a.body["error"] != "device_refused" || a.body["reason"] != "needs_click" {
			t.Errorf("a refusal: %d %s", a.code, a.text)
		}
	}
}

// Another account's device, one that is left out, one that has gone or closed
// and one there never was are answered the same.
func Test14C12ADeviceThatIsNotTheirsAnswersAsNone(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia, parent := bearerWith(t, dw.is, "kid-1", nil), bearerWith(t, dw.is, "parent-1", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	stranger, _ := in.connects(t, parent, playTV, "Another's", nil)
	hidden, _ := in.connects(t, mia, deviceN(1), "Hidden", map[string]any{"shown": false})
	closed, _ := in.connects(t, mia, deviceN(2), "Closed", nil)
	closed.close()
	gone, _ := in.connects(t, mia, deviceN(3), "Gone", nil)
	gone.close()
	eventually(t, "both ends are written", func() bool {
		return dw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NOT NULL`) == 2
	})
	dw.exec(t, `DELETE FROM devices WHERE device_id = $1`, deviceN(3))
	in.opens(t, mia, "play", castFilm, deviceN(3)) // it plays, and is not connected
	var first string
	for what, ref := range map[string]string{"another account's": stranger.ref, "a left-out one": hidden.ref, "one that closed": closed.ref,
		"one that has gone": gone.ref, "a guessed ref": "d_AAAAAAAAAAAAAAAAAAAAAA", "no ref": "x"} {
		a := <-in.asks(t, mia, ref, `{"do":"stop"}`)
		if first == "" {
			first = a.text
		}
		if a.code != http.StatusNotFound || a.body["error"] != "device_gone" || a.text != first {
			t.Errorf("%s: %d %s", what, a.code, a.text)
		}
	}
	stranger.quiet(t, "another account's ask")
	for told := true; told; {
		select {
		case e := <-hidden.events:
			if e.name == "ask" {
				t.Errorf("a left-out device is asked: %v", e)
			}
		case <-time.After(300 * time.Millisecond):
			told = false
		}
	}
	// Its row says that it is there, and its connection is no more.
	dw.exec(t, `UPDATE devices SET conn = 'none' WHERE device_id = $1`, playPhone)
	if a := <-in.asks(t, mia, phone.ref, `{"do":"play"}`); a.code != http.StatusNotFound || a.text != first || a.took > 2*time.Second {
		t.Errorf("a device whose connection is no more: %d %s after %s", a.code, a.text, a.took)
	}
}

// What is not on the list, or takes no such value, is not carried; what the
// device does not say it can is refused for it.
func Test14C12TheListIsClosed(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", everyAsk)
	start := `{"do":"start","itemId":"` + castFilm + `"`
	for _, body := range []string{`{}`, `null`, `[]`, `{"do":"dance"}`, `{"do":null}`, `{"do":7}`, `{"do":"play","positionSec":1}`, `{"do":"seek"}`,
		`{"do":"seek","positionSec":-1}`, `{"do":"seek","positionSec":"1"}`, `{"do":"seek","positionSec":1.5}`, `{"do":"seek","positionSec":null}`,
		`{"do":"skip"}`, `{"do":"skip","part":"middle"}`, `{"do":"skip","part":null}`, `{"do":"audio","track":null}`, `{"do":"audio","track":"a b"}`,
		`{"do":"subtitles"}`, `{"do":"volume"}`, `{"do":"volume","level":101}`, `{"do":"volume","level":1,"muted":true}`, `{"do":"volume","muted":null}`,
		`{"do":"start"}`, `{"do":"start","itemId":"x"}`, start + `,"extraId":"x"}`, start + `,"from":"` + strings.Repeat("a", 32) + `"}`, start + `,"cast":true}`,
		`{"do":"play","by":7}`, `{"do":"play","id":"x"}`} {
		a := <-in.asks(t, mia, tv.ref, body)
		if a.code != http.StatusBadRequest || (strings.HasPrefix(body, "{") && a.body["error"] != "ask_unknown") {
			t.Errorf("the ask %s: %d %s", body, a.code, a.text)
		}
	}
	tv.quiet(t, "none of these")

	few, _ := in.connects(t, mia, deviceN(1), "Tablet", map[string]any{"can": []string{"play"}})
	for body, reason := range map[string]string{`{"do":"pause"}`: "not_now", start + `}`: "cannot_play"} {
		if a := <-in.asks(t, mia, few.ref, body); a.code != http.StatusConflict || a.body["error"] != "device_refused" || a.body["reason"] != reason {
			t.Errorf("%s of a device that can't: %d %s", body, a.code, a.text)
		}
	}
	few.quiet(t, "what it can't")

	id := strings.Repeat("a", 32)
	for body, want := range map[string]int{`{}`: 400, `{"done":false}`: 400, `{"done":false,"reason":"Not Now"}`: 400, `{"done":true,"state":"stopped"}`: 400,
		`{"done":true,"positionSec":-1}`: 400, `{"done":true}`: 204, `{"done":false,"reason":"too_many_streams"}`: 204} {
		if code := in.post(t, "/api/v1/me/devices/asks/"+id, mia, body); code != want {
			t.Errorf("the answer %s: %d, want %d", body, code, want)
		}
	}
	for _, path := range []string{"/api/v1/me/devices/" + tv.ref + "/ask", "/api/v1/me/devices/asks/" + id} {
		if code := in.post(t, path, http.Header{}, `{"do":"play"}`); code != http.StatusUnauthorized {
			t.Errorf("%s without a bearer: %d", path, code)
		}
		if code := in.post(t, path+"?token="+strings.TrimPrefix(mia.Get("Authorization"), "Bearer "), http.Header{}, `{"do":"play"}`); code != http.StatusUnauthorized {
			t.Errorf("%s with the bearer in its address: %d", path, code)
		}
	}
}

// An ask waits 3 seconds for its answer; one that comes later, or from
// another account, is none.
func Test14C12AnAskWaitsThreeSeconds(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia, parent := bearerWith(t, dw.is, "kid-1", nil), bearerWith(t, dw.is, "parent-1", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", nil)
	answer := in.asks(t, mia, tv.ref, `{"do":"play"}`)
	e := tv.next(t, "the ask")
	in.answers(t, parent, e.data["id"], `{"done":true,"state":"playing"}`)
	a := <-answer
	if a.code != http.StatusGatewayTimeout || a.body["error"] != "device_no_answer" || a.took < 2900*time.Millisecond || a.took > 4*time.Second {
		t.Errorf("nobody of the account's answers: %d %s after %s", a.code, a.text, a.took)
	}
	in.answers(t, mia, e.data["id"], `{"done":true,"state":"playing"}`)

	// A start has longer.
	answer = in.asks(t, mia, tv.ref, `{"do":"start","itemId":"`+castFilm+`"}`)
	e = tv.next(t, "the start")
	time.Sleep(3500 * time.Millisecond)
	in.answers(t, mia, e.data["id"], `{"done":true,"state":"paused","positionSec":0}`)
	if a := <-answer; a.code != http.StatusOK || a.body["state"] != "paused" {
		t.Errorf("a start answered after 3.5 s: %d %s", a.code, a.text)
	}
	// An instance that ends holds no ask up.
	answer = in.asks(t, mia, tv.ref, `{"do":"start","itemId":"`+castFilm+`"}`)
	tv.next(t, "the start")
	in.stop()
	if a := <-answer; a.code != http.StatusGatewayTimeout || a.took > 2*time.Second {
		t.Errorf("the server ends: %d %s after %s", a.code, a.text, a.took)
	}
}

// Asks arrive in the order they were sent, and one 3 seconds old does not.
func Test14C12AsksArriveInOrderAndNeverLate(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", nil)
	// In one transaction, so that they come while others of them are at work.
	send := func(first, last int, age string) {
		t.Helper()
		dw.exec(t, `SELECT pg_notify(left('chino_devices.' || current_schema(), 63), json_build_object('k', 'q', 'a', 'kid-1', 'i', instance, 'to', conn,
			'q', 'ask' || n, 'at', (extract(epoch FROM clock_timestamp() - $1::text::interval) * 1000)::bigint, 'v', json_build_object('do', 'seek', 'positionSec', n))::text) FROM devices, generate_series($2::int, $3::int) n ORDER BY n`, age, first, last)
	}
	send(0, 19, "1 second")
	dw.tell(t, "kid-1")
	send(20, 39, "1 second")
	for n := range 40 {
		if e := tv.next(t, "an ask"); e.data["positionSec"] != float64(n) {
			t.Fatalf("ask %d arrives as %v", n, e)
		}
	}
	send(41, 41, "3100 milliseconds")
	tv.quiet(t, "an ask 3.1 s old")
}

// A device asks ten times a second at most, each device for itself.
func Test14C12ADeviceAsksTenTimesASecond(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	tablet, _ := in.connects(t, mia, deviceN(1), "Tablet", map[string]any{"can": []string{}})
	ask := func(by string) askAnswer { return <-in.asks(t, mia, tablet.ref, `{"do":"play","by":"`+by+`"}`) }
	refused := 0
	from := time.Now()
	for range 15 {
		if a := ask(phone.ref); a.code == http.StatusTooManyRequests && a.body["error"] == "too_many_asks" {
			refused++
		}
	}
	if time.Since(from) < time.Second && refused != 5 {
		t.Errorf("%d of 15 asks at once are refused, want 5", refused)
	}
	if a := ask(tablet.ref); a.code != http.StatusConflict {
		t.Errorf("another device's ask meanwhile: %d %s", a.code, a.text)
	}
	time.Sleep(time.Second)
	if a := ask(phone.ref); a.code != http.StatusConflict {
		t.Errorf("an ask a second later: %d %s", a.code, a.text)
	}

	// Those without by, and with one that is no device of the account's, are
	// counted together.
	stranger, _ := in.connects(t, bearerWith(t, dw.is, "parent-1", nil), playPhone, "Another's", nil)
	refused, from = 0, time.Now()
	for n := range 15 {
		by := []string{``, fmt.Sprintf(`,"by":"d_%022d"`, n), `,"by":"` + stranger.ref + `"`}[n%3]
		if a := <-in.asks(t, mia, tablet.ref, `{"do":"play"`+by+`}`); a.code == http.StatusTooManyRequests {
			refused++
		}
	}
	if time.Since(from) < time.Second && refused != 5 {
		t.Errorf("%d of 15 asks at once of nobody known are refused, want 5", refused)
	}
}

// The ten are those of the second before, whenever it began.
func Test14C12TheLimitIsOfASecond(t *testing.T) {
	a, now := askRate{at: map[string][]time.Time{}}, time.Now()
	for n := range 10 {
		if !a.allow("k", now.Add(time.Duration(n)*50*time.Millisecond)) {
			t.Fatalf("the ask %d is refused", n+1)
		}
	}
	for _, c := range []struct {
		key  string
		at   time.Duration
		want bool
	}{{"k", 450 * time.Millisecond, false}, {"k", 999 * time.Millisecond, false}, {"other", 999 * time.Millisecond, true},
		{"k", 1000 * time.Millisecond, true}, {"k", 1001 * time.Millisecond, false}, {"k", 1050 * time.Millisecond, true}} {
		if got := a.allow(c.key, now.Add(c.at)); got != c.want {
			t.Errorf("an ask of %s %s after the first: %v, want %v", c.key, c.at, got, c.want)
		}
	}
}

// What is asked of a cast goes to the phone that casts, which is told so.
func Test14C12ACastIsAskedOfItsPhone(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	session := in.opens(t, mia, "play", castFilm, playPhone+"/cast")
	cast := phone.next(t, "the cast").data["ref"].(string)
	answer := in.asks(t, mia, cast, `{"do":"pause"}`)
	e := phone.next(t, "the ask")
	if e.name != "ask" || e.data["cast"] != true || e.data["do"] != "pause" {
		t.Errorf("the cast's ask reaches the phone as %v", e)
	}
	in.answers(t, mia, e.data["id"], `{"done":true,"state":"paused"}`)
	if a := <-answer; a.code != http.StatusOK || a.body["positionSec"] != nil {
		t.Errorf("the cast's ask: %d %s", a.code, a.text)
	}
	// It is over: there is no such device any more, though the phone is there.
	if code, text := in.ask(t, http.MethodDelete, playSessionsRoute+"/"+session, mia, ""); code != http.StatusNoContent {
		t.Fatalf("the end of the cast: %d %s", code, text)
	}
	if a := <-in.asks(t, mia, cast, `{"do":"pause"}`); a.code != http.StatusNotFound || a.body["error"] != "device_gone" {
		t.Errorf("an ask of a cast that is over: %d %s", a.code, a.text)
	}
	if e := phone.next(t, "the end of the cast"); e.name != "gone" || e.data["ref"] != cast {
		t.Errorf("after the cast the phone is told %v", e)
	}
	phone.quiet(t, "a cast that is over")
}

// An ask holds for 3 seconds from the arrival of its request: a database that
// holds it up takes of that time, and of the time its asker waits. The app is
// told until when, by the server's clock.
func Test14C12AnAskHoldsFromItsArrival(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", everyAsk)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	held := func(body string, long time.Duration) (sent time.Time, answer <-chan askAnswer) {
		t.Helper()
		tx, err := c.Begin(ctx)
		if err == nil {
			_, err = tx.Exec(ctx, `LOCK TABLE play_sessions IN ACCESS EXCLUSIVE MODE`)
		}
		if err != nil {
			t.Fatal(err)
		}
		sent, answer = time.Now(), in.asks(t, mia, tv.ref, body)
		time.Sleep(long)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return sent, answer
	}
	sent, answer := held(`{"do":"play"}`, 1500*time.Millisecond)
	until, _ := tv.next(t, "the ask").data["until"].(float64)
	if after := time.UnixMilli(int64(until)).Sub(sent.Round(0)); after < 2900*time.Millisecond || after > 3500*time.Millisecond {
		t.Errorf("an ask held up for 1.5 s holds until %s after it was sent, want 3 s", after)
	}
	if a := <-answer; a.code != http.StatusGatewayTimeout || a.took < 2900*time.Millisecond || a.took > 3900*time.Millisecond {
		t.Errorf("its answer: %d %s after %s, want 504 after 3 s", a.code, a.text, a.took)
	}
	// A start would wait longer for its answer, and does not for what is not
	// sent any more.
	for _, body := range []string{`{"do":"play"}`, `{"do":"start","itemId":"` + castFilm + `"}`} {
		_, answer = held(body, 3200*time.Millisecond)
		if a := <-answer; a.code != http.StatusGatewayTimeout || a.took > 5*time.Second {
			t.Errorf("%s held up for 3.2 s: %d %s after %s, want 504 at once", body, a.code, a.text, a.took)
		}
		tv.quiet(t, body+" held up for 3.2 s")
	}
}

// hello and each comment have the server's time as they are written, by which
// an app knows whether an ask it reads still holds.
func Test14C12AnAppIsToldTheServersTime(t *testing.T) {
	dw := newDeviceWorld(t)
	hub := devices.New(dw.st, dw.dsn)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		hub.Run(ctx)
	}()
	defer func() { cancel(); <-ended }()
	var c *devices.Conn
	eventually(t, "the hub takes a connection", func() (is bool) {
		var err error
		c, err = hub.Join(ctx, "kid-1", store.Device{ID: playTV, Name: "TV", Kind: "tv", Shown: true})
		return err == nil
	})
	defer hub.Leave(c)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	go tellDevices(ctx, c, signer, "kid-1", playTV, &deviceNames{known: map[string]knownTitle{}})
	eventually(t, "hello waits to be written", func() bool { return len(c.Events()) == 1 })
	time.Sleep(200 * time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDevices(r.Context(), w, c, 20*time.Millisecond)
	}))
	defer srv.Close()
	last := time.Now().UnixMilli()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	later := func(what string, ms int64) {
		t.Helper()
		if now := time.Now().UnixMilli(); ms < last || ms > now {
			t.Errorf("%s says %d, want what the server's clock said as it was written, from %d to %d", what, ms, last, now)
		}
		last = ms
	}
	comments, first, lines := 0, int64(0), bufio.NewScanner(resp.Body)
	for comments < 3 && lines.Scan() {
		if data, is := strings.CutPrefix(lines.Text(), "data: "); is {
			var hello struct{ Now int64 }
			if err := json.Unmarshal([]byte(data), &hello); err != nil {
				t.Fatal(err)
			}
			later("hello", hello.Now)
		} else if at, is := strings.CutPrefix(lines.Text(), ": hb"); is {
			ms, err := strconv.ParseInt(strings.TrimPrefix(at, " "), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if later("a comment", ms); comments > 0 && ms < first+10 {
				t.Errorf("the comments say the same time, %d", ms)
			}
			first, comments = ms, comments+1
		}
	}
	if comments != 3 {
		t.Errorf("%d comments with a time, want 3", comments)
	}
}

// A server that does not tell devices of each other carries no ask either.
func Test14C12AServerThatCannotTellCarriesNoAsk(t *testing.T) {
	dw := newDeviceWorld(t)
	h, err := NewRouter(config.Config{OIDCIssuer: dw.is.URL, OIDCAudience: "chino", OIDCEnabled: true, KatalogBaseURL: dw.catalog,
		StreamSigningKey: signingKey}, dw.st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	mia := bearerWith(t, dw.is, "kid-1", nil)
	for path, body := range map[string]string{"/api/v1/me/devices/d_AAAAAAAAAAAAAAAAAAAAAA/ask": `{"do":"play"}`,
		"/api/v1/me/devices/asks/" + strings.Repeat("a", 32): `{"done":true}`} {
		if w := send(h, http.MethodPost, path, mia, body); w.Code != http.StatusNotFound || answer(t, w)["error"] != "devices_off" {
			t.Errorf("%s: %d %q", path, w.Code, w.Body)
		}
	}
}

// The request log names no device and no ask; the handlers have the address
// as it came.
func Test14C12TheRequestLogNamesNoDevice(t *testing.T) {
	var logs bytes.Buffer
	var seen string
	r := chi.NewRouter()
	r.Use(requestLogger(&logs))
	see := func(_ http.ResponseWriter, r *http.Request) {
		seen = chi.URLParam(r, "ref") + chi.URLParam(r, "askId")
	}
	r.Post("/api/v1/me/devices/{ref}/ask", see)
	r.Post("/api/v1/me/devices/asks/{askId}", see)
	r.Post(connectRoute, see)
	ref, id := "d_7QmX0q3v1x2b8m4k6n9pZg", strings.Repeat("ab", 16)
	for uri, want := range map[string]struct{ logged, seen string }{
		"/api/v1/me/devices/" + ref + "/ask":     {"/api/v1/me/devices/REDACTED/ask", ref},
		"/api/v1/me/devices/" + ref + "/ask?x=1": {"/api/v1/me/devices/REDACTED/ask?x=1", ref},
		"/api/v1/me/devices/asks/" + id:          {"/api/v1/me/devices/asks/REDACTED", id},
		"/api/v1/me/devices/asks/" + id + "?x=1": {"/api/v1/me/devices/asks/REDACTED?x=1", id},
		connectRoute:                             {connectRoute, ""},
	} {
		logs.Reset()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, uri, nil))
		if !strings.Contains(logs.String(), want.logged+` HTTP/1.1"`) || seen != want.seen {
			t.Errorf("%s: logged %q, and the handler saw %q", uri, logs.String(), seen)
		}
	}
}

// What goes through the database names nobody, no device and no title, and is
// kept nowhere; /api/config says that the routes are there.
func Test14C12WhatTheInstancesSendEachOtherNamesNobody(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	_, config := in.ask(t, http.MethodGet, "/api/config", http.Header{}, "")
	if !strings.Contains(config, `"devices":true`) {
		t.Errorf("/api/config: %s, want features.devices", config)
	}
	mia := bearerWith(t, dw.is, "kid-1", nil)
	l, err := store.ListenDevices(context.Background(), dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	answer := in.asks(t, mia, tv.ref, `{"do":"seek","positionSec":3,"by":"`+phone.ref+`"}`)
	e := tv.until(t, "the ask", func(e appEvent) bool { return e.name == "ask" })
	in.answers(t, mia, e.data["id"], `{"done":true,"state":"playing"}`)
	<-answer
	dw.exec(t, `SELECT pg_notify(left('chino_devices.' || current_schema(), 63), '{"k":"p","i":"last"}')`)
	kinds := map[string]bool{}
	for {
		m, err := l.Next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if m.I == "last" {
			break
		}
		kinds[m.K] = true
		b, _ := json.Marshal(m)
		for _, secret := range []string{"Living", "Phone", "Sintel", playTV, playPhone, tv.ref, "Bearer", "eyJ"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("a message has %q: %s", secret, b)
			}
		}
	}
	if !kinds[store.DeviceAsked] || !kinds[store.DeviceAnswered] {
		t.Errorf("the messages heard: %v", kinds)
	}
	c, err := pgx.Connect(context.Background(), dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	var kept int
	if err := c.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name LIKE '%ask%'`).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("%d tables keep asks (%v)", kept, err)
	}
}
