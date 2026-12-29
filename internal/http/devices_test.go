package http

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// A person's own devices (14.C11), over real connections, against a real
// database. An instance is a whole server with connections of its own to it.

const connectRoute = "/api/v1/me/devices/connect"

// deviceWorld is a castWorld whose catalog has names, and its instances.
type deviceWorld struct {
	*castWorld
	catalog string
}

func newDeviceWorld(t *testing.T) *deviceWorld {
	t.Helper()
	return &deviceWorld{castWorld: newCastWorld(t), catalog: namedCatalog(t).URL}
}

// instance is one chino-api; stop is its SIGTERM.
type instance struct {
	*httptest.Server
	events *eventsse.Broker
	stop   context.CancelFunc
	// conns are the server's own ends of its connections, which mu guards.
	mu    sync.Mutex
	conns []*net.TCPConn
}

// starts is an instance that listens at listenURL, "" for the database's own
// address, whether it can tell devices of each other or not.
func (dw *deviceWorld) starts(t *testing.T, listenURL string) *instance {
	t.Helper()
	st, err := store.New(context.Background(), dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	if listenURL == "" {
		listenURL = dw.dsn
	}
	ctx, cancel := context.WithCancel(context.Background())
	in := &instance{events: eventsse.NewBroker(), stop: cancel}
	h, err := StartRouter(ctx, config.Config{OIDCIssuer: dw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: dw.catalog, StreamBaseURL: dw.up.URL, ArtworkBaseURL: dw.up.URL,
		StreamSigningKey: signingKey, PgURL: dw.dsn, PgListenURL: listenURL}, st, in.events)
	if err != nil {
		t.Fatal(err)
	}
	in.Server = httptest.NewUnstartedServer(h)
	// As cmd/server has it, but shorter: it is for the request, and ends no
	// stream.
	in.Config.ReadTimeout, in.Config.IdleTimeout = time.Second, time.Minute
	served := NewServer("", nil).ConnContext
	in.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		in.mu.Lock()
		defer in.mu.Unlock()
		in.conns = append(in.conns, c.(*net.TCPConn))
		return served(ctx, c)
	}
	in.Start()
	t.Cleanup(func() {
		cancel()
		in.CloseClientConnections()
		in.Close()
		st.Close()
	})
	return in
}

// instance is an instance that has begun to tell devices of each other.
func (dw *deviceWorld) instance(t *testing.T) *instance {
	t.Helper()
	in := dw.starts(t, "")
	probe := bearerWith(t, dw.is, "nobody", nil)
	eventually(t, "the instance tells devices of each other", func() bool {
		return in.post(t, connectRoute, probe, `{"device":{}}`) == http.StatusBadRequest
	})
	return in
}

// eventually waits until is, asked again and again, for 15 seconds at most.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 15 s: %s", what)
		}
	}
}

func (in *instance) post(t *testing.T, path string, header http.Header, body string) int {
	t.Helper()
	code, _ := in.ask(t, http.MethodPost, path, header, body)
	return code
}

func (in *instance) ask(t *testing.T, method, path string, header http.Header, body string) (int, string) {
	t.Helper()
	// Longer than any answer takes; a connection it should not get ends so.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, in.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// app is an app's open connection.
type app struct {
	ref    string
	events chan appEvent
	// close ends it as an app that is put away does.
	close context.CancelFunc
}

type appEvent struct {
	name string
	data map[string]any
}

// deviceBody is the connection's body of the device id named name, with the
// fields of over in place of its own.
func deviceBody(id, name string, over map[string]any) string {
	fields := map[string]any{"device": map[string]any{"id": id, "name": name, "kind": "tv"}, "client": "app 1.0",
		"shown": true, "can": []string{"play", "pause", "seek", "start", "dance"}}
	for k, v := range over {
		fields[k] = v
	}
	b, _ := json.Marshal(fields)
	return string(b)
}

// connects opens the connection of the device id, named name, and answers the
// devices its hello has.
func (in *instance) connects(t *testing.T, header http.Header, id, name string, over map[string]any) (*app, []any) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.URL+connectRoute, strings.NewReader(deviceBody(id, name, over)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header.Clone()
	sent := time.Now().UnixMilli()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answered := time.Now().UnixMilli()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("the connection of %s: %d %q", name, resp.StatusCode, b)
	}
	a := &app{events: make(chan appEvent, 1024), close: cancel}
	go func() {
		defer close(a.events)
		defer resp.Body.Close()
		lines, name := bufio.NewScanner(resp.Body), ""
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			if n, is := strings.CutPrefix(lines.Text(), "event: "); is {
				name = n
			} else if data, is := strings.CutPrefix(lines.Text(), "data: "); is {
				e := appEvent{name: name}
				_ = json.Unmarshal([]byte(data), &e.data)
				a.events <- e
			}
		}
	}()
	hello := a.next(t, name+"'s first event")
	if hello.name != "hello" {
		t.Fatalf("the first event of %s: %v, want hello", name, hello)
	}
	if arrived, _ := hello.data["arrived"].(float64); int64(arrived) < sent || int64(arrived) > answered {
		t.Errorf("the request of %s arrived at %v, want between its sending, %d, and its answer, %d", name, hello.data["arrived"], sent, answered)
	}
	a.ref, _ = hello.data["ref"].(string)
	others, is := hello.data["devices"].([]any)
	if !strings.HasPrefix(a.ref, "d_") || !is {
		t.Fatalf("hello: %v", hello.data)
	}
	return a, others
}

// next is a's next event.
func (a *app) next(t *testing.T, what string) appEvent {
	t.Helper()
	select {
	case e, open := <-a.events:
		if !open {
			t.Fatalf("%s: the connection has ended", what)
		}
		return e
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: no event within 15 s", what)
	}
	return appEvent{}
}

// until reads a's events up to the one that is.
func (a *app) until(t *testing.T, what string, is func(appEvent) bool) appEvent {
	t.Helper()
	for {
		if e := a.next(t, what); is(e) {
			return e
		}
	}
}

// ends waits for the end of a's connection.
func (a *app) ends(t *testing.T, what string) {
	t.Helper()
	late := time.After(15 * time.Second)
	for {
		select {
		case _, open := <-a.events:
			if !open {
				return
			}
		case <-late:
			t.Fatalf("%s: the connection is still open after 15 s", what)
		}
	}
}

// quiet fails t where a is told anything but what was under way: it is told
// of nothing by the time the database has been read again for a beat of
// another device's that marks the end.
func (a *app) quiet(t *testing.T, what string) {
	t.Helper()
	select {
	case e, open := <-a.events:
		t.Errorf("%s: told %v, open %v, want nothing", what, e, open)
	case <-time.After(400 * time.Millisecond):
	}
}

// saysNothing reports whether p, what a device plays, says that it plays and
// nothing of the title.
func saysNothing(p map[string]any) bool {
	for _, of := range []string{"itemId", "extraId", "title", "code", "positionSec", "ageMs", "durationSec", "audio", "subtitle", "part"} {
		if v, there := p[of]; !there || v != nil {
			return false
		}
	}
	return p["session"] != nil && p["startedAt"] != nil && p["state"] != nil && p["volume"] != nil
}

// everything is a beat that says all there is to say of item.
func everything(item, extra string, at int) string {
	return fmt.Sprintf(`{"state":"playing","itemId":%q,"extraId":%s,"positionSec":%d,"durationSec":600,"audio":"a0","subtitle":"s1","part":"intro","volume":30}`, item, extra, at)
}

// playing is what the device event e says is played.
func playing(e appEvent) map[string]any {
	p, _ := e.data["playing"].(map[string]any)
	return p
}

// tell has every instance read the account sub again, as a change of it does.
func (dw *deviceWorld) tell(t *testing.T, sub string) {
	t.Helper()
	dw.exec(t, `SELECT pg_notify(left('chino_devices.' || current_schema(), 63), json_build_object('k', 'c', 'a', $1::text)::text)`, sub)
}

// opens opens a session of the title item on the device id at in.
func (in *instance) opens(t *testing.T, header http.Header, kind, item, id string) string {
	t.Helper()
	code, body := in.ask(t, http.MethodPost, playSessionsRoute, header, playJSON(kind, item, id, nil))
	if code != http.StatusCreated {
		t.Fatalf("the opening: %d %q", code, body)
	}
	var got struct{ ID string }
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	return got.ID
}

func (in *instance) beats(t *testing.T, header http.Header, session, body string) {
	t.Helper()
	if code := in.post(t, playSessionsRoute+"/"+session+"/beat", header, body); code != http.StatusNoContent {
		t.Fatalf("the beat %s: %d", body, code)
	}
}

// What one device plays is told to the person's others, whole, whichever
// instance each is at; and to nobody else's.
func Test14C11WhatADevicePlaysIsToldToTheOthers(t *testing.T) {
	dw := newDeviceWorld(t)
	one, two := dw.instance(t), dw.instance(t)
	mia, parent := bearerWith(t, dw.is, "kid-1", nil), bearerWith(t, dw.is, "parent-1", nil)

	phone, others := one.connects(t, mia, playPhone, "Phone", map[string]any{"device": map[string]any{"id": playPhone, "name": "Phone", "kind": "phone"}})
	if len(others) != 0 {
		t.Errorf("the first device is told of %v", others)
	}
	stranger, _ := two.connects(t, parent, playPhone, "Another's", nil)
	if stranger.ref == phone.ref {
		t.Error("one device has the same ref with two accounts")
	}
	tv, others := two.connects(t, mia, strings.ToUpper(playTV), "Living Room TV", nil)
	if len(others) != 1 || others[0].(map[string]any)["ref"] != phone.ref || others[0].(map[string]any)["kind"] != "phone" {
		t.Errorf("the second device is told of %v", others)
	}
	came := phone.next(t, "the TV's coming")
	b, _ := json.Marshal(came.data)
	if want := `{"can":["play","pause","seek","start"],"connected":true,"kind":"tv","name":"Living Room TV","playing":null,"ref":"` + tv.ref + `"}`; came.name != "device" || string(b) != want {
		t.Errorf("the TV came: %s %s\nwant device %s", came.name, b, want)
	}

	session := two.opens(t, mia, "play", castOther, playTV)
	if p := playing(phone.next(t, "the opening")); p["session"] != session || p["title"] != "Pioneer One" || p["code"] != "S01E01" ||
		p["itemId"] != castOther || p["state"] != nil || p["positionSec"] != nil || p["ageMs"] != nil {
		t.Errorf("the opening is told as %v", p)
	}
	two.beats(t, mia, session, `{"state":"playing","positionSec":1043,"durationSec":2483,"rate":1.5,"audio":"a0","subtitle":null,"volume":80,"muted":false,"part":"intro"}`)
	p := playing(phone.next(t, "the beat"))
	age, _ := p["ageMs"].(float64)
	if age < 0 || age > 5000 {
		t.Errorf("the position's age: %v", p["ageMs"])
	}
	delete(p, "ageMs")
	if at, _ := p["startedAt"].(string); !strings.HasSuffix(at, "Z") {
		t.Errorf("startedAt: %v", p["startedAt"])
	}
	delete(p, "startedAt")
	b, _ = json.Marshal(p)
	if want := `{"audio":"a0","code":"S01E01","durationSec":2483,"extraId":null,"itemId":"` + castOther + `","muted":false,"part":"intro",` +
		`"positionSec":1043,"rate":1.5,"session":"` + session + `","state":"playing","subtitle":null,"title":"Pioneer One","volume":80}`; string(b) != want {
		t.Errorf("the beat is told as\n%s\nwant\n%s", b, want)
	}
	// A device that connects now has the position's age with it.
	dw.exec(t, `UPDATE play_sessions SET position_at = position_at - interval '20 seconds' WHERE id = $1`, session)
	_, others = one.connects(t, mia, deviceN(1), "Tablet", nil)
	if len(others) != 2 {
		t.Fatalf("a third device is told of %v", others)
	}
	late, _ := others[0].(map[string]any)["playing"].(map[string]any)
	if age, _ := late["ageMs"].(float64); age < 20000 || age > 25000 {
		t.Errorf("a position said 20 s ago has the age %v", late["ageMs"])
	}
	phone.until(t, "the tablet's coming", func(e appEvent) bool { return e.data["name"] == "Tablet" })

	// What a beat leaves out stays; another title takes the old one's with it.
	two.beats(t, mia, session, `{"state":"paused","part":null,"subtitle":"s1"}`)
	if p := playing(phone.until(t, "the pause", func(e appEvent) bool { return playing(e)["state"] == "paused" })); p["part"] != nil || p["subtitle"] != "s1" ||
		p["durationSec"] != 2483.0 || p["positionSec"] != 1043.0 || p["volume"] != 80.0 {
		t.Errorf("the pause is told as %v", p)
	}
	two.beats(t, mia, session, `{"state":"loading","itemId":"`+castFilm+`","extraId":"`+castExtra+`"}`)
	if p := playing(phone.next(t, "another title")); p["title"] != "Sintel · trailer" || p["code"] != nil || p["extraId"] != castExtra || p["state"] != "loading" ||
		p["positionSec"] != nil || p["durationSec"] != nil || p["audio"] != nil || p["subtitle"] != nil || p["volume"] != 80.0 || p["rate"] != 1.5 {
		t.Errorf("another title is told as %v", p)
	}
	if code, _ := two.ask(t, http.MethodDelete, playSessionsRoute+"/"+session, mia, ""); code != http.StatusNoContent {
		t.Fatalf("the end: %d", code)
	}
	if e := phone.next(t, "the end"); e.data["ref"] != tv.ref || e.data["playing"] != nil {
		t.Errorf("the end is told as %v", e)
	}
	// Zap and a download are not told.
	two.opens(t, mia, "zap", castFilm, playTV)
	two.opens(t, mia, "download", castFilm, playTV)
	phone.quiet(t, "zap and a download")
	stranger.quiet(t, "another account's device")

	// The catalog's events come on it too.
	one.events.Publish(eventsse.Note{ItemID: "new-film", Phase: "packaged"})
	if e := phone.next(t, "a note"); e.name != "catalog" || e.data["type"] != "catalog.updated" || e.data["itemId"] != "new-film" {
		t.Errorf("a note is told as %v", e)
	}
}

// A device leaves 10 seconds after its connection closed, and not where it is
// back by then; one that plays stays, not connected, until its session ends.
func Test14C11ADeviceLeavesTenSecondsAfterItsConnection(t *testing.T) {
	dw := newDeviceWorld(t)
	one, two := dw.instance(t), dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := one.connects(t, mia, playPhone, "Phone", nil)
	tv, _ := two.connects(t, mia, playTV, "Living Room TV", nil)
	phone.next(t, "the TV's coming")
	closed := func() {
		t.Helper()
		eventually(t, "the connection's end is written", func() bool {
			return dw.count(t, `SELECT count(*) FROM devices WHERE device_id = $1 AND closed_at IS NOT NULL`, playTV) == 1
		})
	}
	pass := func() {
		t.Helper()
		closed()
		dw.exec(t, `UPDATE devices SET closed_at = closed_at - interval '10 seconds' WHERE device_id = $1`, playTV)
		dw.tell(t, "kid-1")
	}

	tv.close()
	closed()
	phone.quiet(t, "the TV's connection closed a moment ago")
	tv, _ = one.connects(t, mia, playTV, "Living Room TV", nil)
	phone.quiet(t, "the TV is back within 10 s, at another instance")
	left := time.Now()
	tv.close()
	if e := phone.next(t, "the TV's leaving"); e.name != "gone" || e.data["ref"] != tv.ref || time.Since(left) < 9*time.Second || time.Since(left) > 12*time.Second {
		t.Errorf("after %s: %v, want the TV gone after 10 s", time.Since(left), e)
	}

	tv, _ = two.connects(t, mia, playTV, "Living Room TV", nil)
	phone.next(t, "the TV's coming back")
	session := two.opens(t, mia, "play", castFilm, playTV)
	phone.next(t, "the opening")
	tv.close()
	pass()
	if e := phone.next(t, "the TV plays on without its connection"); e.name != "device" || e.data["connected"] != false || playing(e)["session"] != session || len(e.data["can"].([]any)) != 0 {
		t.Errorf("the TV plays on: %v", e)
	}
	// Its row goes with the refresh, and it is told of still.
	if _, _, err := dw.st.RefreshDevices(context.Background(), "another", nil); err != nil {
		t.Fatal(err)
	}
	if n := dw.count(t, `SELECT count(*) FROM devices WHERE device_id = $1`, playTV); n != 0 {
		t.Error("the row of a device that left stays")
	}
	// Its session's time runs out, and nobody says so.
	dw.exec(t, `UPDATE play_sessions SET last_beat_at = now() - interval '89 seconds' WHERE id = $1`, session)
	dw.tell(t, "kid-1")
	if e := phone.next(t, "the session ran out"); e.name != "gone" || e.data["ref"] != tv.ref {
		t.Errorf("the session ran out: %v, want the TV gone", e)
	}
}

// A device that is left out is told of the others, and nobody is told of it
// or of what it plays, its connection open or not; an admin's list has it.
func Test14C11ADeviceLeftOutIsToldToNobody(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	session := in.opens(t, mia, "play", castFilm, playTV)
	phone.quiet(t, "a device that never connected plays, as an older app's")
	tv, others := in.connects(t, mia, playTV, "Living Room TV", map[string]any{"shown": false})
	if len(others) != 1 {
		t.Errorf("a device left out is told of %v", others)
	}
	in.beats(t, mia, session, `{"state":"loading"}`)
	phone.quiet(t, "a device left out plays")
	listed := playingNow(t, do(in.Config.Handler, http.MethodGet, adminStreamsRoute, adminNamed(t, dw.is)))
	if _, said := listed[0]["state"]; len(listed) != 1 || said {
		t.Errorf("an admin's list: %v, want the stream, and no state while it loads", listed)
	}
	tv.close()
	eventually(t, "the connection's end is written", func() bool {
		return dw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NOT NULL`) == 1
	})
	dw.exec(t, `DELETE FROM devices WHERE device_id = $1`, playTV)
	dw.tell(t, "kid-1")
	phone.quiet(t, "a device left out has gone, and plays on")
	// A session opened while it is there is as it is, also after it.
	tv, _ = in.connects(t, mia, playTV, "Living Room TV", map[string]any{"shown": true})
	phone.next(t, "it is shown again")
	tv.close()
	tv, _ = in.connects(t, mia, playTV, "Living Room TV", map[string]any{"shown": false})
	if e := phone.next(t, "it is left out again"); e.name != "gone" {
		t.Errorf("a device that is left out from now on: %v, want it gone", e)
	}
	in.opens(t, mia, "play", castFilm, playTV)
	tv.close()
	dw.exec(t, `DELETE FROM devices WHERE device_id = $1`, playTV)
	dw.tell(t, "kid-1")
	phone.quiet(t, "it opened a session while it was left out")
}

// A device has one connection: the later one takes the place of the first,
// at the same instance or another. An account has 32 devices.
func Test14C11ADeviceIsThereOnce(t *testing.T) {
	dw := newDeviceWorld(t)
	one, two := dw.instance(t), dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := one.connects(t, mia, playPhone, "Phone", nil)
	first, _ := one.connects(t, mia, playTV, "Living Room TV", nil)
	phone.next(t, "the TV's coming")
	second, _ := one.connects(t, mia, playTV, "Living Room TV", nil)
	first.ends(t, "the first connection, at the same instance")
	third, _ := two.connects(t, mia, playTV, "Bedroom TV", nil)
	second.ends(t, "the second connection, at another instance")
	if e := phone.next(t, "the TV's new name"); e.data["name"] != "Bedroom TV" || e.data["ref"] != third.ref {
		t.Errorf("the TV by its third connection: %v", e)
	}
	third.quiet(t, "the later connection")
	if n := dw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NULL`); n != 2 {
		t.Errorf("%d devices are there, want 2", n)
	}

	dw.exec(t, `INSERT INTO devices (user_id, device_id, name, kind, client, shown, can, instance, conn)
		SELECT 'kid-1', lpad(n::text, 32, '0'), 'n', 'tv', '', true, '{}', 'i', 'c' || n FROM generate_series(1, 30) n`)
	code, body := one.ask(t, http.MethodPost, connectRoute, mia, deviceBody(deviceN(99), "One more", nil))
	if code != http.StatusTooManyRequests || !strings.Contains(body, `"error":"too_many_devices"`) {
		t.Errorf("a 33rd device: %d %q", code, body)
	}
	again, others := one.connects(t, mia, playTV, "Living Room TV", nil)
	if len(others) != 31 {
		t.Errorf("one of the 32 connects again and is told of %d, want 31", len(others))
	}
	again.close()
}

// Of a title the person may not see their devices are told nothing, but that
// something plays; and a note of the catalog's for one is not sent either.
func Test14C11ATitleThePersonMayNotSeeIsNotNamed(t *testing.T) {
	dw := newDeviceWorld(t)
	dw.catalog = dw.kat.URL
	in := dw.instance(t)
	free, capped := bearerWith(t, dw.is, "kid-1", nil), bearerWith(t, dw.is, "kid-1", 12)
	in.connects(t, free, playTV, "Living Room TV", nil)
	session := in.opens(t, free, "play", castAdult, playTV)
	in.beats(t, free, session, everything(castAdult, `"`+castExtra+`"`, 60))
	phone, others := in.connects(t, capped, playPhone, "Phone", nil)
	if p, _ := others[0].(map[string]any)["playing"].(map[string]any); !saysNothing(p) {
		t.Errorf("a title above the cap is told as %v", p)
	}
	in.beats(t, free, session, `{"positionSec":61}`)
	phone.quiet(t, "another position of a title above the cap")
	tablet, others := in.connects(t, free, deviceN(1), "Tablet", nil)
	for _, d := range others {
		if p, _ := d.(map[string]any)["playing"].(map[string]any); p != nil && (p["title"] != "Title "+castAdult+" · Trailer" || p["itemId"] != castAdult ||
			p["extraId"] != castExtra || p["positionSec"] != 61.0 || p["subtitle"] != "s1") {
			t.Errorf("without a cap it is told as %v", p)
		}
	}
	// An extra the title does not have is none of the catalog's.
	in.beats(t, free, session, everything(castFilm, `"`+castNone+`"`, 62))
	if p := playing(tablet.next(t, "an extra there is not")); !saysNothing(p) {
		t.Errorf("an extra there is not is told as %v", p)
	}
	phone.until(t, "the tablet's coming", func(e appEvent) bool { return e.data["name"] == "Tablet" })
	in.beats(t, free, session, everything(castAdult, "null", 63))
	phone.quiet(t, "one title that is not theirs after another")

	in.events.Publish(eventsse.Note{ItemID: castAdult, Phase: "packaged"})
	in.events.Publish(eventsse.Note{ItemID: castOther, Phase: "packaged"})
	if e := phone.next(t, "a note"); e.name != "catalog" || e.data["itemId"] != castOther {
		t.Errorf("a note for a title above the cap: %v", e)
	}
}

// While the catalog does not answer for a title, nothing is told of it on any
// device that plays it, and the others have theirs; it is told once the
// catalog answers.
func Test14C11ATitleTheCatalogCannotSayIsToldOnceItCan(t *testing.T) {
	dw := newDeviceWorld(t)
	named, err := url.Parse(dw.catalog)
	if err != nil {
		t.Fatal(err)
	}
	var away atomic.Bool
	pass := httputil.NewSingleHostReverseProxy(named)
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if away.Load() && strings.HasSuffix(r.URL.Path, castFilm) {
			http.Error(w, "the database is away", http.StatusInternalServerError)
			return
		}
		pass.ServeHTTP(w, r)
	}))
	t.Cleanup(catalog.Close)
	dw.catalog = catalog.URL
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	for n, item := range []string{castFilm, castFilm, castE1} {
		in.connects(t, mia, deviceN(n), fmt.Sprint("TV ", n), nil)
		in.beats(t, mia, in.opens(t, mia, "play", castFilm, deviceN(n)), everything(item, "null", 60))
	}
	away.Store(true)
	phone, others := in.connects(t, mia, playPhone, "Phone", nil)
	if len(others) != 3 {
		t.Fatalf("told of %v", others)
	}
	for n, d := range others {
		p := d.(map[string]any)["playing"].(map[string]any)
		if n < 2 && !saysNothing(p) || n == 2 && (p["title"] != "Untitled" || p["positionSec"] != 60.0) {
			t.Errorf("TV %d plays %v", n, p)
		}
	}
	away.Store(false)
	for range 2 {
		if p := playing(phone.next(t, "the catalog answers again")); p["title"] != "Sintel" || p["itemId"] != castFilm || p["positionSec"] != 60.0 || p["subtitle"] != "s1" {
			t.Errorf("once the catalog answers it is told as %v", p)
		}
	}
}

// What the catalog said of a title is taken for a minute.
func Test14C11ATitleIsAskedOfAgainAfterAMinute(t *testing.T) {
	kat := newCastCatalog(t)
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, connectRoute, nil)
	r.Header.Set("Authorization", "Bearer x")
	names, shown := &deviceNames{r: r, kc: katalog.New(kat.URL), known: map[string]knownTitle{}}, true
	title := func() *string {
		t.Helper()
		seen := devicesSeen(signer, "kid-1", playPhone, &devices.List{Plays: []store.DevicePlay{{ID: "s", ItemID: castFilm, DeviceID: playTV, Shown: &shown}}})
		if len(seen) != 1 || !names.name(seen) {
			t.Fatalf("seen %v", seen)
		}
		return seen[0].Playing.Title
	}
	if title() == nil {
		t.Fatal("the title is not named")
	}
	kat.mu.Lock()
	delete(kat.ages, castFilm)
	kat.mu.Unlock()
	if title() == nil {
		t.Error("it is asked of at every change")
	}
	for key, k := range names.known {
		if left := time.Until(k.until); left < 55*time.Second || left > time.Minute {
			t.Errorf("the catalog's answer is taken for %s more", left)
		}
		k.until = time.Now()
		names.known[key] = k
	}
	if got := title(); got != nil {
		t.Errorf("a title that was removed is still named after a minute: %s", *got)
	}
}

// Nobody is told of another account's devices, there or playing: not at
// first, and not as either account's change.
func Test14C11NobodyIsToldOfAnotherAccountsDevices(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia, parent := bearerWith(t, dw.is, "kid-1", nil), bearerWith(t, dw.is, "parent-1", nil)
	before, _ := in.connects(t, parent, deviceN(1), "Parent's phone", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", nil)
	session := in.opens(t, mia, "play", castFilm, playTV)
	in.beats(t, mia, session, everything(castFilm, "null", 60))
	before.quiet(t, "another account plays")
	after, others := in.connects(t, parent, deviceN(2), "Parent's tablet", nil)
	if len(others) != 1 || others[0].(map[string]any)["ref"] != before.ref {
		t.Errorf("a device that connects while another account plays is told of %v", others)
	}
	if e := before.next(t, "the tablet's coming"); e.data["ref"] != after.ref {
		t.Errorf("told of %v, want the account's own tablet", e)
	}
	in.beats(t, mia, session, `{"state":"paused"}`)
	tv.close()
	before.quiet(t, "another account's pause and leaving")
	after.quiet(t, "another account's pause and leaving")
}

// A stream an admin stops ends for the person's other devices too.
func Test14C11AnAdminsStopIsTold(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	in.connects(t, mia, playTV, "Living Room TV", nil)
	session := in.opens(t, mia, "play", castFilm, playTV)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	if code, body := in.ask(t, http.MethodDelete, adminStreamsRoute+"/"+session, adminNamed(t, dw.is), ""); code != http.StatusNoContent {
		t.Fatalf("the admin's stop: %d %q", code, body)
	}
	if e := phone.next(t, "the admin's stop"); e.name != "device" || e.data["playing"] != nil {
		t.Errorf("an admin's stop is told as %v", e)
	}
}

// A row is its connection's: the end and the refresh of another do not touch
// it. A device whose connection closed takes no place of the 32.
func Test14C11ARowIsItsConnections(t *testing.T) {
	cw := newCastWorld(t)
	ctx := context.Background()
	connect := func(id, conn string) {
		t.Helper()
		if err := cw.st.ConnectDevice(ctx, "kid-1", store.Device{ID: id, Name: "n", Kind: "tv", Shown: true, Instance: "i", Conn: conn}); err != nil {
			t.Fatalf("the device %s by %s: %v", id, conn, err)
		}
	}
	closes := func(conn string, want int) {
		t.Helper()
		if err := cw.st.CloseDevices(ctx, []string{conn}); err != nil {
			t.Fatal(err)
		}
		if n := cw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NOT NULL`); n != want {
			t.Errorf("after the end of %s %d devices are closed, want %d", conn, n, want)
		}
	}
	connect(playTV, "first")
	connect(playTV, "second")
	connect(playPhone, "phone")
	closes("first", 0)
	cw.exec(t, `UPDATE devices SET refreshed_at = now() - interval '40 seconds'`)
	there, _, err := cw.st.RefreshDevices(ctx, "i", []string{"first", "second"})
	if err != nil || len(there) != 1 || there[0] != "second" {
		t.Errorf("the refresh finds %v there (%v), want the second connection alone", there, err)
	}
	if n := cw.count(t, `SELECT count(*) FROM devices WHERE (refreshed_at > now() - interval '10 seconds') = (conn = 'second')`); n != 2 {
		t.Error("a refresh is of its instance's connections, and of them all")
	}
	closes("second", 1)
	for n := range 40 {
		connect(deviceN(n), fmt.Sprint("n", n))
		closes(fmt.Sprint("n", n), n+2)
	}
}

// A connection that comes as the server ends is closed in the database too,
// though its row is written after those of the others were.
func Test14C11AConnectionThatComesAsTheServerEndsLeavesNoDevice(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	// As an opening of the account's that takes its time does.
	if _, err := c.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended('play:kid-1', 0))`); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = probeConnect(in, mia)
	}()
	eventually(t, "the connection waits", func() bool {
		return dw.count(t, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) == 1
	})
	in.stop()
	time.Sleep(300 * time.Millisecond) // the others' rows are closed by now
	if _, err := c.Exec(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
		t.Fatal(err)
	}
	<-answered
	eventually(t, "the device that came last is closed", func() bool {
		return dw.count(t, `SELECT count(*) FROM devices WHERE closed_at IS NOT NULL`) == 1
	})
}

// A cast is a device of its own, there by the phone that casts: the others
// and the phone itself are told of it.
func Test14C11ACastIsADeviceByItsPhone(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	tablet, _ := in.connects(t, mia, deviceN(1), "Tablet", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	tablet.next(t, "the phone's coming")
	in.opens(t, mia, "play", castFilm, playPhone+"/cast")
	for what, a := range map[string]*app{"the tablet": tablet, "the phone": phone} {
		if e := a.next(t, what); e.data["name"] != "Living Room TV" || e.data["connected"] != true || e.data["ref"] == phone.ref ||
			playing(e)["title"] != "Sintel" || len(e.data["can"].([]any)) != 4 {
			t.Errorf("%s is told of the cast as %v", what, e)
		}
	}
	in.connects(t, mia, playPhone, "Phone", map[string]any{"shown": false})
	for range 2 {
		if e := tablet.next(t, "the phone is left out"); e.name != "gone" {
			t.Errorf("the phone is left out: %v, want it and its cast gone", e)
		}
	}
	// The phone goes, and what it cast plays on.
	dw.exec(t, `DELETE FROM devices WHERE device_id = $1`, playPhone)
	dw.tell(t, "kid-1")
	tablet.quiet(t, "the cast of a phone that was left out")
}

// The connection ends with its sign-in, with its account, and at once where
// the server ends, which says so in the database, so that the app is back at
// another instance before anybody has missed it.
func Test14C11WhatEndsAConnection(t *testing.T) {
	dw := newDeviceWorld(t)
	one, two := dw.instance(t), dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	soon := http.Header{"Authorization": {"Bearer " + dw.is.tokenWith(t, "kid-1", "chino", map[string]any{"exp": time.Now().Add(3 * time.Second).Unix()})}}
	brief, _ := one.connects(t, soon, deviceN(1), "Tablet", nil)
	brief.ends(t, "a sign-in that runs out")
	tv, _ := one.connects(t, mia, playTV, "Living Room TV", nil)
	phone, _ := two.connects(t, mia, playPhone, "Phone", nil)

	stopped := time.Now()
	one.stop()
	tv.ends(t, "the server ends")
	if took := time.Since(stopped); took > 2*time.Second {
		t.Errorf("a server that ends keeps a connection for %s", took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := one.Config.Shutdown(ctx); err != nil {
		t.Errorf("the server's end is held up: %v", err)
	}
	if n := dw.count(t, `SELECT count(*) FROM devices WHERE device_id = $1 AND closed_at IS NOT NULL`, playTV); n != 1 {
		t.Error("the end of the server's connections is not written")
	}
	tv, _ = two.connects(t, mia, playTV, "Living Room TV", nil)
	phone.quiet(t, "the TV is at another instance now")

	d, err := dw.st.DeleteUserData(context.Background(), "kid-1")
	if err != nil {
		t.Fatal(err)
	}
	phone.quiet(t, "a deletion that is not committed")
	if err := d.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	deleted := time.Now()
	tv.ends(t, "the account is deleted")
	phone.ends(t, "the account is deleted")
	if took := time.Since(deleted); took > 2*time.Second {
		t.Errorf("the connections of a deleted account end after %s", took)
	}
	if code, body := two.ask(t, http.MethodPost, connectRoute, mia, deviceBody(playTV, "Living Room TV", nil)); code != http.StatusUnauthorized || !strings.Contains(body, "account_deleted") {
		t.Errorf("a device of a deleted account: %d %q", code, body)
	}
	if n := dw.count(t, `SELECT count(*) FROM devices`); n != 0 {
		t.Errorf("%d rows are left of a deleted account's devices", n)
	}
}

// A server that no longer hears closes its connections, and takes them again
// once it does. A device it has lost sight of is taken for gone by the
// others, and one whose row is gone has its connection closed.
func Test14C11AServerThatDoesNotHearClosesItsConnections(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	tv, _ := in.connects(t, mia, playTV, "Living Room TV", nil)
	dw.exec(t, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'LISTEN%' || current_schema() || '%' AND pid <> pg_backend_pid()`)
	tv.ends(t, "the listening connection is cut")
	eventually(t, "the server hears again", func() bool {
		return in.post(t, connectRoute, mia, `{"device":{"id":"`+playPhone+`","kind":"none"}}`) == http.StatusBadRequest
	})
	var again *app
	eventually(t, "the TV is back", func() bool {
		code, _ := probeConnect(in, mia)
		return code == http.StatusOK
	})
	again, _ = in.connects(t, mia, playTV, "Living Room TV", nil)
	phone, others := in.connects(t, mia, playPhone, "Phone", nil)
	if len(others) != 1 {
		t.Errorf("after it: told of %v, want the TV", others)
	}
	again.next(t, "the phone's coming")

	dw.exec(t, `UPDATE devices SET refreshed_at = now() - interval '46 seconds' WHERE device_id = $1`, playTV)
	if _, _, err := dw.st.RefreshDevices(context.Background(), "another", nil); err != nil {
		t.Fatal(err)
	}
	if e := phone.next(t, "a device nobody refreshed"); e.name != "gone" {
		t.Errorf("a device nobody refreshed for 45 s: %v, want it gone", e)
	}
	again.ends(t, "a connection whose row is gone")
}

// probeConnect is the status of a connection of a device's that is closed at
// once.
func probeConnect(in *instance, header http.Header) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.URL+connectRoute, strings.NewReader(deviceBody(playTV, "Living Room TV", nil)))
	if err != nil {
		return 0, err
	}
	req.Header = header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

// Where what a server sends itself does not arrive, as behind a pooler, and
// where it keeps nothing or knows nobody, the route answers 404 devices_off;
// /api/config says features.devices false.
func Test14C11AServerThatCannotTellSaysSo(t *testing.T) {
	dw := newDeviceWorld(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	// A connection that hears another channel stands for the pooler's.
	deaf := dw.starts(t, strings.Replace(dw.dsn, "search_path=", "search_path=public%2C", 1))
	time.Sleep(5500 * time.Millisecond) // past the time it waits for its message
	if deaf.post(t, connectRoute, mia, `{}`) != http.StatusNotFound {
		t.Error("a server that does not hear itself takes a device")
	}
	h, err := NewRouter(config.Config{OIDCIssuer: dw.is.URL, OIDCAudience: "chino", OIDCEnabled: true, KatalogBaseURL: dw.catalog,
		StreamSigningKey: signingKey}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	if w := send(h, http.MethodPost, connectRoute, mia, `{}`); w.Code != http.StatusNotFound || answer(t, w)["error"] != "devices_off" {
		t.Errorf("a server without a database: %d %q", w.Code, w.Body)
	}
	hears := dw.instance(t)
	for path, want := range map[string]int{connectRoute + "?token=x": 401, connectRoute: 400} {
		for _, body := range []string{`{}`, `{"device":{"id":"x","kind":"tv"}}`, `{"device":{"id":"` + playTV + `","kind":"fridge"}}`,
			`{"device":{"id":"` + playTV + `/cast","kind":"tv"}}`} {
			if code := hears.post(t, path, mia, body); code != want {
				t.Errorf("POST %s %s: %d, want %d", path, body, code, want)
			}
		}
	}
	if code := hears.post(t, connectRoute, http.Header{}, `{}`); code != http.StatusUnauthorized {
		t.Errorf("without a bearer: %d", code)
	}
}

// A beat takes what 14.C11 adds, each field held to what it is.
func Test14C11ABeatIsHeldToItsForm(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	mia := bearerWith(t, cw.is, "kid-1", nil)
	id, _ := opensPlay(t, h, mia, "play", castFilm, playTV)
	for body, want := range map[string]int{
		`{"state":"loading"}`: 204, `{"volume":0,"muted":true,"rate":0.5,"durationSec":0}`: 204, `{"part":"credits","subtitle":"` + castFilm + `"}`: 204,
		`{"part":null,"subtitle":null,"audio":null,"volume":null}`: 204,
		`{"state":"stopped"}`: 400, `{"volume":101}`: 400, `{"volume":-1}`: 400, `{"rate":0}`: 400, `{"rate":17}`: 400, `{"durationSec":-1}`: 400,
		`{"part":"middle"}`: 400, `{"audio":"a b"}`: 400, `{"subtitle":""}`: 400, `{"audio":"` + strings.Repeat("a", 65) + `"}`: 400, `{"muted":"no"}`: 400,
	} {
		if w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", mia, body); w.Code != want {
			t.Errorf("the beat %s: %d %q, want %d", body, w.Code, w.Body, want)
		}
	}
	if w := send(h, http.MethodPost, playSessionsRoute+"/"+id+"/beat", mia, `{"part":null,"subtitle":null,"volume":null}`); w.Code != http.StatusNoContent {
		t.Errorf("the last beat: %d %q", w.Code, w.Body)
	}
	if n := cw.count(t, `SELECT count(*) FROM play_sessions WHERE said = '{"volume":0,"muted":true,"rate":0.5,"durationSec":0,"part":null,"subtitle":null}'`); n != 1 {
		t.Error("the session does not keep what its beats said")
	}
}

// Nothing stays of a connection that ended, and nothing that is logged names
// a device, its installation id or a title.
func Test14C11NothingStaysOfAConnection(t *testing.T) {
	var logged bytes.Buffer
	was := slog.Default()
	log.SetOutput(&logged)
	defer func() { log.SetOutput(os.Stderr); slog.SetDefault(was) }()
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	watching, _ := in.connects(t, mia, playPhone, "Watching", nil)
	in.opens(t, mia, "play", castFilm, playTV)
	http.DefaultClient.CloseIdleConnections()
	time.Sleep(200 * time.Millisecond)
	before := runtime.NumGoroutine()
	for n := range 300 {
		a, _ := in.connects(t, mia, deviceN(n%20), "Living Room TV", nil)
		a.close()
	}
	eventually(t, "the goroutines of 300 connections have ended", func() bool {
		http.DefaultClient.CloseIdleConnections()
		return runtime.NumGoroutine() <= before+3
	})
	dw.exec(t, `UPDATE devices SET closed_at = closed_at - interval '11 seconds'`)
	if _, _, err := dw.st.RefreshDevices(context.Background(), "another", nil); err != nil {
		t.Fatal(err)
	}
	if n := dw.count(t, `SELECT count(*) FROM devices`); n != 1 {
		t.Errorf("%d rows are left, want the one that is there", n)
	}
	log.SetOutput(os.Stderr)
	for _, name := range []string{"Living Room", "Watching", "Sintel", playPhone, deviceN(1), watching.ref} {
		if strings.Contains(logged.String(), name) {
			t.Errorf("the log names %q", name)
		}
	}
}

// A ref is the same at every instance with the key, another for another
// account, device or key, and says nothing of the installation id.
func Test14C11ARefStandsForADevice(t *testing.T) {
	signer := func(key string) *auth.Signer {
		s, err := auth.NewSigner(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ref := signer(signingKey).DeviceRef("kid-1", playTV)
	if ref != signer(signingKey).DeviceRef("kid-1", playTV) || len(ref) != 24 {
		t.Errorf("the ref %q", ref)
	}
	for what, other := range map[string]string{
		"another account": signer(signingKey).DeviceRef("kid-2", playTV), "another device": signer(signingKey).DeviceRef("kid-1", playPhone),
		"another key": signer("").DeviceRef("kid-1", playTV), "a cast": signer(signingKey).DeviceRef("kid-1", playTV+"/cast"),
	} {
		if other == ref {
			t.Errorf("%s has the same ref", what)
		}
	}
}

// A change waits for no app: one that takes nothing is closed, and the others
// are told meanwhile.
func Test14C11AnAppThatTakesNothingHoldsUpNobody(t *testing.T) {
	dw := newDeviceWorld(t)
	in := dw.instance(t)
	mia := bearerWith(t, dw.is, "kid-1", nil)
	phone, _ := in.connects(t, mia, playPhone, "Phone", nil)
	req, err := http.NewRequest(http.MethodPost, in.URL+connectRoute, strings.NewReader(deviceBody(playTV, "Living Room TV", nil)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = mia.Clone()
	// Its answer is never read.
	resp, err := (&http.Transport{ReadBufferSize: 1024}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	phone.next(t, "the TV's coming")
	big := strings.Repeat("x", 200_000)
	for n := range 100 {
		in.events.Publish(eventsse.Note{ItemID: fmt.Sprint(n), Phase: big})
		if e := phone.next(t, "a note"); e.data["itemId"] != fmt.Sprint(n) {
			t.Fatalf("note %d is told as %v", n, e.data["itemId"])
		}
	}
	eventually(t, "the app that takes nothing is closed", func() bool {
		return dw.count(t, `SELECT count(*) FROM devices WHERE device_id = $1 AND closed_at IS NULL`, playTV) == 0
	})
}
