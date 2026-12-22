package katalog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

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

	const older, newer = `{"status":"ok"}`, `{"status":"ok","features":{"browse_filters":true}}`
	for _, step := range []struct {
		name   string
		after  time.Duration
		answer string
		want   bool
		asked  int32
	}{
		{"it does not answer at first", 0, "", false, 1},
		{"not asked again at once", time.Second, newer, false, 1},
		{"asked again soon", 5 * time.Second, newer, true, 2},
		{"kept", 59 * time.Second, older, true, 2},
		{"an older one, seen after a minute", 2 * time.Second, older, false, 3},
		{"the newer one again", time.Minute, newer, true, 4},
		{"it does not answer: the last answer stands", time.Minute, "", true, 5},
	} {
		now = now.Add(step.after)
		answer.Store(step.answer)
		if got := c.BrowseFilters(context.Background()); got != step.want || asked.Load() != step.asked {
			t.Errorf("%s: %v after %d requests, want %v after %d", step.name, got, asked.Load(), step.want, step.asked)
		}
	}
}

// 5.C1: a viewer who goes does not end the request whose answer every viewer
// gets.
func Test5C1BrowseFiltersOutliveTheViewerWhoAsks(t *testing.T) {
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok","features":{"browse_filters":true}}`)
	}))
	t.Cleanup(kat.Close)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if !New(kat.URL).BrowseFilters(gone) {
		t.Error("asked by a viewer who had gone: false")
	}
}
