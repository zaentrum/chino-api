package katalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// longList is n ids, the even ones rated 6 and the odd ones 16, and their
// ratings: a viewer capped at 12 may be served every other one.
func longList(n int) (ids []string, ages map[string]int) {
	ids, ages = make([]string, n), map[string]int{}
	for i := range ids {
		ids[i] = fmt.Sprintf("t%d", i)
		ages[ids[i]] = 6 + 10*(i%2)
	}
	return ids, ages
}

func cappedAt(age int) auth.Limits { return auth.Limits{MaxRating: &age} }

// askedOf is how many ids the catalog was asked about since the last askedOf.
func askedOf(v *visibleCatalog) (n int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, times := range v.asked {
		n += times
	}
	v.asked = map[string]int{}
	return n
}

// expireLists puts every kept list past its time.
func expireLists(c *Client) {
	c.visible.mu.Lock()
	defer c.visible.mu.Unlock()
	for k, l := range c.visible.lists {
		l.until = time.Now().Add(-time.Second)
		c.visible.lists[k] = l
	}
}

// A long list is kept for its limits: asked about once in visibleTTL, and
// after that only for the ids the kept set does not hold.
func TestALongListIsAskedOnceInAWhile(t *testing.T) {
	ids, ages := longList(50000)
	v := newVisibleCatalog(t, ages)
	c := New(v.URL)
	ctx := context.Background()

	first, err := c.VisibleList(ctx, cappedAt(12), ids)
	if n := askedOf(v); err != nil || len(first) != 25000 || first[0] != "t0" || first[1] != "t2" || n != 50000 {
		t.Fatalf("the first call: %d titles, %v, asked about %d ids", len(first), err, n)
	}
	second, err := c.VisibleList(ctx, cappedAt(12), ids)
	if n := askedOf(v); err != nil || !slices.Equal(second, first) || n != 0 {
		t.Errorf("the second call: %d titles, %v, asked about %d ids, want none", len(second), err, n)
	}

	// Another list of the same limits: two ids of its own, one of them twice,
	// and t0 gone from it.
	v.mu.Lock()
	ages["new6"], ages["new16"] = 6, 16
	v.mu.Unlock()
	until := c.visible.lists[cappedAt(12).Key()].until
	next := append([]string{"new6", "new16", "new6"}, ids[1:]...)
	got, err := c.VisibleList(ctx, cappedAt(12), next)
	if n := askedOf(v); err != nil || len(got) != 25000 || got[0] != "new6" || got[1] != "t2" || n != 2 {
		t.Errorf("a list with new ids: %d titles from %q, %v, asked about %d ids, want 2", len(got), got[:2], err, n)
	}
	if later := c.visible.lists[cappedAt(12).Key()].until; !later.Equal(until) {
		t.Errorf("new ids moved the set's time from %v to %v: its older answers would outlive theirs", until, later)
	}
}

// A long list is not kept among the answers of single titles: those of
// everyone else stay.
func TestALongListLeavesTheOthersAnswersKept(t *testing.T) {
	ids, ages := longList(50000)
	v := newVisibleCatalog(t, ages)
	c := New(v.URL)
	ctx := context.Background()
	if ok, err := c.VisibleOne(ctx, cappedAt(6), "t2"); err != nil || !ok {
		t.Fatalf("another person's title: %v %v", ok, err)
	}
	if _, err := c.VisibleList(ctx, cappedAt(12), ids); err != nil {
		t.Fatal(err)
	}
	askedOf(v)
	if ok, err := c.VisibleOne(ctx, cappedAt(6), "t2"); err != nil || !ok {
		t.Fatalf("after the long list: %v %v", ok, err)
	}
	if n := askedOf(v); n != 0 {
		t.Errorf("another person's kept answer was pushed out: asked again about %d ids", n)
	}
}

// A change of a title's rating shows when the kept set runs out, one of the
// person's own limits at once.
func TestAKeptListFollowsAChange(t *testing.T) {
	ages := map[string]int{"a": 6, "b": 6}
	v := newVisibleCatalog(t, ages)
	c := New(v.URL)
	ctx := context.Background()
	list := func(limits auth.Limits) string {
		got, err := c.VisibleList(ctx, limits, []string{"a", "b"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}
	start := time.Now()
	if got := list(cappedAt(12)); got != "a b" {
		t.Fatalf("at first: %q", got)
	}
	if until := c.visible.lists[cappedAt(12).Key()].until; until.Before(start.Add(visibleTTL-time.Second)) || until.After(time.Now().Add(visibleTTL)) {
		t.Errorf("kept until %v from %v, want visibleTTL", until, start)
	}
	v.mu.Lock()
	ages["b"] = 16
	v.mu.Unlock()
	if got := list(cappedAt(12)); got != "a b" {
		t.Errorf("within its time: %q, want the kept set", got)
	}
	if got := list(cappedAt(5)); got != "" {
		t.Errorf("the person's cap lowered: %q, want nothing at once", got)
	}
	expireLists(c)
	if got := list(cappedAt(12)); got != "a" {
		t.Errorf("past its time, b rated anew: %q, want a", got)
	}
}

// A catalog that fails is an error, and nothing is kept of the call: not the
// ids it had answered, nor over what was kept before.
func TestALongListThatCannotBeAnsweredIsNotShown(t *testing.T) {
	ids, ages := longList(500)
	v := newVisibleCatalog(t, ages)
	c := New(v.URL)
	ctx := context.Background()
	setFail := func(fail bool) {
		v.mu.Lock()
		v.fail = fail
		v.mu.Unlock()
	}
	setFail(true)
	if got, err := c.VisibleList(ctx, cappedAt(12), ids); err == nil || got != nil {
		t.Fatalf("katalog-api failing: %d titles, %v", len(got), err)
	}
	setFail(false)
	if got, err := c.VisibleList(ctx, cappedAt(12), ids); err != nil || len(got) != 250 {
		t.Fatalf("katalog-api back: %d titles, %v", len(got), err)
	}
	setFail(true)
	if got, err := c.VisibleList(ctx, cappedAt(12), append([]string{"one-more"}, ids...)); err == nil || got != nil {
		t.Errorf("an id more, katalog-api failing: %d titles, %v, want no answer", len(got), err)
	}
	if got, err := c.VisibleList(ctx, cappedAt(12), ids); err != nil || len(got) != 250 {
		t.Errorf("what is kept, katalog-api failing: %d titles, %v", len(got), err)
	}
}

// waited is a context that says when its Done is first asked for: a call of
// VisibleList asks for it as it waits for its turn.
type waited struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (w *waited) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

// Calls of one set of limits at once ask the catalog once between them: the
// others wait, and take what the first kept, or its failure.
func TestCallsAtOnceAskOnceBetweenThem(t *testing.T) {
	for _, fails := range []bool{false, true} {
		var questions atomic.Int32
		asked, answer := make(chan struct{}, 8), make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			questions.Add(1)
			asked <- struct{}{}
			<-answer
			if fails {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"ids":["a"]}`))
		}))
		c := New(up.URL)
		results := make(chan string, 4)
		call := func(ctx context.Context) {
			got, err := c.VisibleList(ctx, cappedAt(12), []string{"a", "b"})
			results <- fmt.Sprintf("%q %v", got, err != nil)
		}
		go call(context.Background())
		<-asked
		var waiting []*waited
		for range 3 {
			w := &waited{Context: context.Background(), waiting: make(chan struct{})}
			waiting = append(waiting, w)
			go call(w)
		}
		for _, w := range waiting {
			<-w.waiting
		}
		// One that goes while it waits is answered so, and asks nothing.
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.VisibleList(gone, cappedAt(12), []string{"a"}); err != context.Canceled {
			t.Errorf("a caller gone while it waits: %v", err)
		}
		close(answer)
		want := `["a"] false`
		if fails {
			want = `[] true`
		}
		for range 4 {
			if got := <-results; got != want {
				t.Errorf("failing %v: %s, want %s", fails, got, want)
			}
		}
		if n := questions.Load(); n != 1 {
			t.Errorf("failing %v: asked %d times, want once", fails, n)
		}
		up.Close()
	}
}

// A call that goes while its question is out is no failure of the catalog's:
// one waiting for the turn asks for itself.
func TestACallThatGoesDoesNotFailTheWaitingOne(t *testing.T) {
	var questions atomic.Int32
	asked, release := make(chan struct{}, 1), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if questions.Add(1) == 1 {
			asked <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = w.Write([]byte(`{"ids":["a"]}`))
	}))
	t.Cleanup(up.Close)
	t.Cleanup(func() { close(release) })
	c := New(up.URL)

	gone, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := c.VisibleList(gone, cappedAt(12), []string{"a", "b"})
		first <- err
	}()
	<-asked
	w := &waited{Context: context.Background(), waiting: make(chan struct{})}
	second := make(chan string, 1)
	go func() {
		got, err := c.VisibleList(w, cappedAt(12), []string{"a", "b"})
		second <- fmt.Sprintf("%q %v", got, err)
	}()
	<-w.waiting
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the call that went: %v", err)
	}
	if got := <-second; got != `["a"] <nil>` {
		t.Errorf("the call that waited: %s", got)
	}
}

// The sets hold no more ids between them than there is room for: what ran out
// goes, then the sets that run out first; a list longer than all of it is not
// kept.
func TestTheKeptListsAreBounded(t *testing.T) {
	now := time.Now()
	set := func(n int, in time.Duration) listed {
		l := listed{until: now.Add(in), visible: map[string]bool{}}
		for i := range n {
			l.visible[fmt.Sprint(i)] = true
		}
		return l
	}
	m := map[string]listed{"ran out": set(3, -time.Second), "first": set(4, time.Second), "later": set(4, 2*time.Second)}
	names := func() string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	keepList(m, "new", set(2, 3*time.Second), 100, now)
	if got := names(); got != "first, later, new" {
		t.Errorf("with room for all, what ran out goes all the same: %s", got)
	}
	keepList(m, "newer", set(3, 4*time.Second), 10, now)
	if got := names(); got != "later, new, newer" {
		t.Errorf("without room: %s", got)
	}
	keepList(m, "new", set(11, 5*time.Second), 10, now)
	if got := names(); got != "later, newer" {
		t.Errorf("a list longer than the room, in place of its set: %s", got)
	}
}
