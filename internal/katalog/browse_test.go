package katalog

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	olderHealthz = `{"status":"ok"}`
	newerHealthz = `{"status":"ok","features":{"browse_filters":true}}`
)

// settled waits for the request for the features that runs in the
// background, if one does, to have ended.
func settled(t *testing.T, c *Client) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		c.features.mu.Lock()
		asking := c.features.asking
		c.features.mu.Unlock()
		if !asking {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the request for the features does not end")
		}
	}
}

// answeredSoon is BrowseFilters, which must answer while katalog-api has not.
func answeredSoon(t *testing.T, c *Client) bool {
	t.Helper()
	got := make(chan bool, 1)
	go func() { got <- c.BrowseFilters() }()
	select {
	case v := <-got:
		return v
	case <-time.After(500 * time.Millisecond):
		t.Fatal("BrowseFilters waits for katalog-api")
		return false
	}
}

// heldCatalog is a katalog-api whose /healthz answers only once the test
// sends the answer.
type heldCatalog struct {
	*httptest.Server
	asked  atomic.Int32
	answer chan string
}

func newHeldCatalog(t *testing.T) *heldCatalog {
	k := &heldCatalog{answer: make(chan string)}
	k.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.asked.Add(1)
		select {
		case body := <-k.answer:
			_, _ = io.WriteString(w, body)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(k.Close)
	return k
}

// give answers the request the catalog holds.
func (k *heldCatalog) give(t *testing.T, body string) {
	t.Helper()
	select {
	case k.answer <- body:
	case <-time.After(5 * time.Second):
		t.Fatal("no request waits for an answer")
	}
}

// 5.C1: what katalog-api takes is asked again after a minute, so an upgrade
// and a way back are seen; where it does not answer, its last answer stands,
// and it is asked again soon.
func Test5C1BrowseFiltersAreAskedAgain(t *testing.T) {
	var (
		asked  atomic.Int32
		answer atomic.Value
	)
	answer.Store("")
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		body := answer.Load().(string)
		if body == "" {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(kat.Close)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := New(kat.URL)
	c.now = func() time.Time { return now }

	for _, step := range []struct {
		name   string
		after  time.Duration
		answer string
		want   bool
		asked  int32
	}{
		{"it does not answer at first", 0, "", false, 1},
		{"not asked again at once", time.Second, newerHealthz, false, 1},
		{"asked again soon", 5 * time.Second, newerHealthz, true, 2},
		{"kept", 59 * time.Second, olderHealthz, true, 2},
		{"an older one, seen after a minute", 2 * time.Second, olderHealthz, false, 3},
		{"the newer one again", time.Minute, newerHealthz, true, 4},
		{"it does not answer: the last answer stands", time.Minute, "", true, 5},
	} {
		now = now.Add(step.after)
		answer.Store(step.answer)
		c.BrowseFilters()
		settled(t, c)
		if got := c.BrowseFilters(); got != step.want || asked.Load() != step.asked {
			t.Errorf("%s: %v after %d requests, want %v after %d", step.name, got, asked.Load(), step.want, step.asked)
		}
	}
}

// 5.C1: no call waits for katalog-api: it is answered what was last said, and
// the flag changes once the request in the background has its answer.
func Test5C1BrowseFiltersChangeAfterTheBackgroundAnswer(t *testing.T) {
	kat := newHeldCatalog(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := New(kat.URL)
	c.now = func() time.Time { return now }

	for _, step := range []struct {
		name          string
		answer        string
		before, after bool
	}{
		{"the first answer", newerHealthz, false, true},
		{"an older one, a minute later", olderHealthz, true, false},
	} {
		if got := answeredSoon(t, c); got != step.before {
			t.Errorf("%s, not yet given: %v, want %v", step.name, got, step.before)
		}
		kat.give(t, step.answer)
		settled(t, c)
		if got := c.BrowseFilters(); got != step.after {
			t.Errorf("%s: %v, want %v", step.name, got, step.after)
		}
		now = now.Add(featuresTTL)
	}
}

// 5.C1: many calls at once ask katalog-api once.
func Test5C1BrowseFiltersAreAskedOnceAtATime(t *testing.T) {
	kat := newHeldCatalog(t)
	c := New(kat.URL)
	var calls sync.WaitGroup
	for range 50 {
		calls.Add(1)
		go func() {
			defer calls.Done()
			c.BrowseFilters()
		}()
	}
	calls.Wait()
	kat.give(t, newerHealthz)
	settled(t, c)
	// A second request would be out by now, or end here unanswered.
	kat.Close()
	if n := kat.asked.Load(); n != 1 {
		t.Errorf("katalog-api was asked %d times, want once", n)
	}
}

// 5.C1: where katalog-api takes the connection and never answers, no call
// waits, and the request in the background ends at its time limit and leaves
// no goroutine.
func Test5C1BrowseFiltersOfACatalogThatNeverAnswers(t *testing.T) {
	kat := newHeldCatalog(t)
	c := New(kat.URL)
	c.features.wait = time.Second
	if answeredSoon(t, c) {
		t.Error("true before any answer")
	}
	settled(t, c)
	stacks := make([]byte, 1<<20)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if !strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), "refreshFeatures") {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the goroutine of the request is still there")
		}
	}
}
