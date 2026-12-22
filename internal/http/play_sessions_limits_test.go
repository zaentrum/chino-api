package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/store"
)

// A play request waits 3 seconds at most to hear whether its session is
// alive: with the sessions' table locked, more requests than the pool has
// connections each end 503 session_unchecked, nothing played, and another
// table is read while they wait.
func TestPC7APlayRequestAsksForItsSessionNoLongerThanThreeSeconds(t *testing.T) {
	cw := newCastWorld(t)
	st, err := store.New(t.Context(), cw.dsn+"&pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	h := cw.routerOn(t, st, cw.up.URL, cw.up.URL)
	_, pass := opensPlay(t, h, bearerWith(t, cw.is, "kid-1", nil), "play", castFilm, playPhone)

	ctx := context.Background()
	c, err := pgx.Connect(ctx, cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Deferred, so that a test that fails lets the requests go.
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE play_sessions IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	cw.up.take()
	const requests = 4
	answers := make(chan *httptest.ResponseRecorder, requests)
	began := time.Now()
	for range requests {
		go func() {
			answers <- do(h, "GET", "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+pass, nil)
		}()
	}
	for waiting := 0; waiting < 2; time.Sleep(20 * time.Millisecond) {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted AND relation = 'play_sessions'::regclass`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Since(began) > 2*time.Second {
			t.Fatalf("%d requests wait on the locked table, want the pool's 2", waiting)
		}
	}

	read, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := st.GetProgress(read, "kid-1", castFilm); err != nil {
		t.Errorf("another table's read, while the requests wait: %v", err)
	}
	for range requests {
		select {
		case w := <-answers:
			refusedWith(t, "a play request", w, http.StatusServiceUnavailable, "session_unchecked")
			if w.Header().Get("Retry-After") != "1" || w.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("Retry-After %q, Cache-Control %q", w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"))
			}
		case <-time.After(time.Until(began.Add(10 * time.Second))):
			t.Fatal("a play request still waits after 10 seconds")
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("%d requests upstream", len(got))
	}
}

// The 3 seconds are the question's alone: what follows it takes as long as
// it takes.
func TestPC7TheRequestAfterTheQuestionHasNoLimitOfIts(t *testing.T) {
	cw := newCastWorld(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(playCheckLimit + 500*time.Millisecond):
			_, _ = w.Write([]byte("#EXTM3U\n"))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	h := cw.routerTo(t, slow.URL)
	_, pass := opensPlay(t, h, bearerWith(t, cw.is, "kid-1", nil), "play", castFilm, playPhone)
	w := do(h, "GET", "/api/v1/items/"+castFilm+"/play/master.m3u8?stream="+pass, nil)
	if w.Code != http.StatusOK || w.Body.String() != "#EXTM3U\n" {
		t.Errorf("a slow upstream: %d %q", w.Code, w.Body)
	}
}

// openapi.yaml lists session_unchecked on every route that answers a session
// that ended, but the beat.
func TestPC7OpenAPIListsSessionUnchecked(t *testing.T) {
	doc := string(openapi)
	ended := strings.Count(doc, `"410": { $ref: "#/components/responses/SessionEnded" }`)
	unchecked := strings.Count(doc, `"503": { $ref: "#/components/responses/SessionUnchecked" }`)
	if unchecked != ended-1 {
		t.Errorf("%d routes list the 503, %d the 410", unchecked, ended)
	}
	if s := yamlBlock(doc, "    PlaySessionUnchecked:"); !strings.Contains(s, "enum: [session_unchecked]") {
		t.Errorf("PlaySessionUnchecked:\n%s", s)
	}
}
