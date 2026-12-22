package katalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// noteCatalog is a katalog-api that answers theirs, as it was when asked, once
// hold lets it, counting the questions.
func noteCatalog(t *testing.T, theirs *atomic.Bool, hold <-chan struct{}) (*Client, *atomic.Int32) {
	t.Helper()
	questions := &atomic.Int32{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yes := theirs.Load()
		questions.Add(1)
		if hold != nil {
			<-hold
		}
		if yes {
			_, _ = w.Write([]byte(`{"ids":["a"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ids":[]}`))
	}))
	t.Cleanup(up.Close)
	return New(up.URL), questions
}

// A no kept from before a note is asked again, one asked since is not; a kept
// yes answers as ever; and what the note was answered is what the routes of
// the title are answered.
func TestANoFromBeforeANoteDoesNotDecideIt(t *testing.T) {
	var theirs atomic.Bool
	c, questions := noteCatalog(t, &theirs, nil)
	ctx := context.Background()
	expect := func(what string, since time.Time, want bool, asked int32) {
		t.Helper()
		got, err := c.VisibleSince(ctx, cappedAt(12), "a", since)
		if err != nil || got != want || questions.Load() != asked {
			t.Errorf("%s: %v %v after %d questions, want %v after %d", what, got, err, questions.Load(), want, asked)
		}
	}
	// The routes' answer: not theirs, kept.
	if ok, err := c.VisibleOne(ctx, cappedAt(12), "a"); ok || err != nil {
		t.Fatalf("at first: %v %v", ok, err)
	}
	expect("a note of before the answer", time.Now().Add(-time.Minute), false, 1)
	theirs.Store(true)
	note := time.Now()
	expect("a note since", note, true, 2)
	if ok, err := c.VisibleOne(ctx, cappedAt(12), "a"); !ok || err != nil || questions.Load() != 2 {
		t.Errorf("the title's routes after the note: %v %v after %d questions", ok, err, questions.Load())
	}
	expect("a kept yes, a later note", time.Now(), true, 2)
}

// The streams of the same limits, which get a note at once, ask once between
// them, and one that goes meanwhile takes nothing from the others.
func TestANoteIsAskedOnceForEveryStream(t *testing.T) {
	var theirs atomic.Bool
	theirs.Store(true)
	hold := make(chan struct{})
	c, questions := noteCatalog(t, &theirs, hold)
	note := time.Now()

	gone, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := c.VisibleSince(gone, cappedAt(12), "a", note)
		first <- err
	}()
	for questions.Load() == 0 {
		select {
		case err := <-first:
			t.Fatalf("answered before the catalog was: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	var others sync.WaitGroup
	var yes atomic.Int32
	var waiting []*waited
	for range 20 {
		w := &waited{Context: context.Background(), waiting: make(chan struct{})}
		waiting = append(waiting, w)
		others.Add(1)
		go func() {
			defer others.Done()
			if ok, err := c.VisibleSince(w, cappedAt(12), "a", note); ok && err == nil {
				yes.Add(1)
			}
		}()
	}
	for _, w := range waiting {
		<-w.waiting
	}
	cancel()
	if err := <-first; err != context.Canceled {
		t.Errorf("the stream that went: %v", err)
	}
	close(hold)
	others.Wait()
	if yes.Load() != 20 || questions.Load() != 1 {
		t.Errorf("%d of 20 streams were answered yes, after %d questions; want 20 after 1", yes.Load(), questions.Load())
	}
}

// reaches says whether n questions were asked, waiting a few seconds for them.
func reaches(questions *atomic.Int32, n int32) bool {
	late := time.After(3 * time.Second)
	for questions.Load() < n {
		select {
		case <-late:
			return false
		case <-time.After(time.Millisecond):
		}
	}
	return true
}

// A note published after a question went out is not answered by it: the title
// may have become theirs in between.
func TestALaterNoteDoesNotJoinAnOlderQuestion(t *testing.T) {
	var theirs atomic.Bool
	hold := make(chan struct{})
	c, questions := noteCatalog(t, &theirs, hold)
	ask := func() <-chan bool {
		since, answer := time.Now(), make(chan bool, 1)
		go func() {
			ok, err := c.VisibleSince(context.Background(), cappedAt(12), "a", since)
			answer <- ok && err == nil
		}()
		return answer
	}
	older := ask()
	if !reaches(questions, 1) {
		t.Fatal("not asked")
	}
	theirs.Store(true)
	later := ask()
	asked := reaches(questions, 2)
	close(hold)
	if was, is := <-older, <-later; !asked || was || !is {
		t.Errorf("asked anew: %v; the older note %v, the later %v; want the later one asked anew and yes", asked, was, is)
	}
}

// An answer that comes late is not kept over one asked since.
func TestAnOlderAnswerDoesNotOverwriteANewerOne(t *testing.T) {
	var theirs atomic.Bool
	questions := &atomic.Int32{}
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yes := theirs.Load()
		if questions.Add(1) == 1 {
			<-release
		}
		if yes {
			_, _ = w.Write([]byte(`{"ids":["a"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ids":[]}`))
	}))
	t.Cleanup(up.Close)
	c := New(up.URL)
	ctx := context.Background()
	older := make(chan error, 1)
	go func() {
		_, err := c.VisibleSince(ctx, cappedAt(12), "a", time.Now())
		older <- err
	}()
	if !reaches(questions, 1) {
		t.Fatal("not asked")
	}
	// The title's routes ask meanwhile, and keep what they are told.
	theirs.Store(true)
	if ok, err := c.VisibleOne(ctx, cappedAt(12), "a"); !ok || err != nil {
		t.Fatalf("meanwhile: %v %v", ok, err)
	}
	close(release)
	if err := <-older; err != nil {
		t.Fatal(err)
	}
	if ok, err := c.VisibleOne(ctx, cappedAt(12), "a"); !ok || err != nil || questions.Load() != 2 {
		t.Errorf("after the late answer: %v %v after %d questions, want yes after 2", ok, err, questions.Load())
	}
}

// A catalog that cannot say is an error, and nothing is kept of it: the next
// note asks again.
func TestANoteTheCatalogCannotAnswer(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ids":["a"]}`))
	}))
	t.Cleanup(up.Close)
	c := New(up.URL)
	if ok, err := c.VisibleSince(context.Background(), cappedAt(12), "a", time.Now()); ok || err == nil {
		t.Fatalf("katalog-api failing: %v %v", ok, err)
	}
	down.Store(false)
	if ok, err := c.VisibleSince(context.Background(), cappedAt(12), "a", time.Now()); !ok || err != nil {
		t.Errorf("katalog-api back: %v %v", ok, err)
	}
}
