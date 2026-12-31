// Package wrongcounts tells katalog-manager how many people say that a title is
// the wrong one (change K.C52): the number alone, whole each time, with the
// match it is of. Who says it stays in chino-api (store, wrong.go).
package wrongcounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/store"
)

const (
	// wait is how long the catalog may take to answer.
	wait = 5 * time.Second
	// askedEvery is how long the catalog's answer whether it takes numbers is
	// kept, askedRetry how soon it is asked again where it gave none.
	askedEvery = time.Minute
	askedRetry = 5 * time.Second
	// unsentEvery is how often a number the catalog did not take is looked for.
	unsentEvery = time.Minute
	// againEvery is how often every number is told again, groups of againMost
	// with againPause between them. The catalog lets go of one that was not told
	// for a day.
	againEvery = time.Hour
	againMost  = 20
	againPause = 2 * time.Second
	// sweepEvery is how often what has had its time is deleted.
	sweepEvery = time.Minute
)

// Sender tells the numbers. The nil one, without a database or a key, tells
// nothing and says that the catalog takes none.
type Sender struct {
	st     *store.Store
	signer *auth.WrongSigner
	base   string
	http   *http.Client
	// unsent and again are unsentEvery and againEvery, shorter in a test.
	unsent, again time.Duration

	mu     sync.Mutex
	takes  bool
	until  time.Time
	asking bool
}

// New is the Sender to the katalog-manager at base; nil without a database or
// without STREAM_SIGNING_KEY.
func New(st *store.Store, streamKeyB64, base string) (*Sender, error) {
	signer, err := auth.NewWrongSigner(streamKeyB64)
	if err != nil || signer == nil || st == nil {
		return nil, err
	}
	return &Sender{st: st, signer: signer, base: base, unsent: unsentEvery, again: againEvery, http: &http.Client{Timeout: wait,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Takes reports whether the catalog takes the numbers, as it last said: it never
// waits, and asks again in the background where that is out of date.
func (s *Sender) Takes() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.asking && !time.Now().Before(s.until) {
		s.asking = true
		go s.ask(context.Background())
	}
	return s.takes
}

// ask asks the catalog whether it takes the numbers. Where it does not answer
// the last answer stands.
func (s *Sender) ask(ctx context.Context) bool {
	status, _, err := s.send(ctx, http.MethodGet, "/api/library/wrong", nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asking = false
	if err != nil {
		s.until = time.Now().Add(askedRetry)
		return s.takes
	}
	s.takes, s.until = status == http.StatusOK, time.Now().Add(askedEvery)
	return s.takes
}

// off is what the catalog's answer to a number says: it takes none any more.
func (s *Sender) off() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.takes, s.until = false, time.Now().Add(askedEvery)
}

// Sweep deletes what st keeps of people's words once it has had its time
// (store.SweepWrong), at once and each minute until ctx ends: also where there is
// no Sender, as a word can be taken back without one. It returns at once without a
// database.
func Sweep(ctx context.Context, st *store.Store) {
	if st != nil {
		sweep(ctx, st, sweepEvery)
	}
}

func sweep(ctx context.Context, st *store.Store, every time.Duration) {
	next := time.NewTicker(every)
	defer next.Stop()
	for {
		if err := st.SweepWrong(ctx); err != nil {
			failed(ctx, "the sweep", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-next.C:
		}
	}
}

// Run tells the numbers until ctx ends: one that changed at once, one the
// catalog did not take each minute, and each once an hour, from a minute of this
// instance's own on.
func (s *Sender) Run(ctx context.Context) {
	if s == nil {
		return
	}
	unsent := time.NewTicker(s.unsent)
	defer unsent.Stop()
	probe := time.NewTicker(askedRetry)
	defer probe.Stop()
	round := time.NewTimer(rand.N(s.again))
	defer round.Stop()
	var again time.Time // of the round under way: what was told before it
	pause := time.NewTimer(0)
	defer pause.Stop()
	taken := s.ask(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-probe.C:
			// The numbers of while it took none go as soon as it does.
			if now := s.Takes(); now == taken {
				continue
			} else if taken = now; !now {
				continue
			}
		case <-s.st.WrongChanged():
		case <-unsent.C:
		case <-round.C:
			round.Reset(s.again)
			now, err := s.st.WrongClock(ctx)
			if err != nil {
				failed(ctx, "the hourly round", err)
				continue
			}
			again = now
			pause.Reset(0)
			continue
		case <-pause.C:
			if again.IsZero() {
				continue
			}
			if !s.Takes() {
				pause.Reset(s.unsent)
				continue
			}
			n, err := s.st.WrongAgain(ctx, again, againMost)
			if err != nil {
				failed(ctx, "the hourly round", err)
			} else if n == 0 {
				again = time.Time{}
				continue
			}
			if s.Tell(ctx) {
				pause.Reset(againPause)
			} else {
				pause.Reset(s.unsent)
			}
			continue
		}
		if s.Takes() {
			s.Tell(ctx)
		}
	}
}

// Tell tells every number that is due, and reports whether the catalog answered
// each: it stops at the first it does not, or that says it takes none.
func (s *Sender) Tell(ctx context.Context) bool {
	refused := 0
	defer func() {
		if refused > 0 {
			log.Printf("chino-api: wrong counts: katalog-manager did not take %d numbers; told again in a minute", refused)
		}
	}()
	for {
		n, due, err := s.st.NextWrong(ctx)
		if err != nil {
			failed(ctx, "the next number", err)
			return false
		}
		if !due {
			return true
		}
		if err := s.tell(ctx, n); errors.Is(err, errNotNow) {
			refused++
		} else if err != nil {
			failed(ctx, "katalog-manager", err)
			return false
		}
	}
}

// failed logs a failure, which names neither a title nor an account.
func failed(ctx context.Context, what string, err error) {
	if ctx.Err() == nil {
		log.Printf("chino-api: wrong counts: %s failed: %s", what, logline.Quote(err.Error()))
	}
}

// refusal is why the catalog did not take a number.
type refusal struct {
	Code     string     `json:"code"`
	Of       *string    `json:"of"`
	Revision *int       `json:"revision"`
	At       *time.Time `json:"at"`
	Seq      *int64     `json:"seq"`
}

// errNotNow: the catalog did not take a number, which stays due.
var errNotNow = errors.New("not taken now")

// tell tells n and keeps what became of it. Any error but errNotNow ends the
// pass.
func (s *Sender) tell(ctx context.Context, n store.WrongNumber) error {
	body, err := json.Marshal(struct {
		Count    int        `json:"count"`
		Of       string     `json:"of"`
		Revision int        `json:"revision"`
		At       *time.Time `json:"at"`
		Seq      int64      `json:"seq"`
	}{n.Count, n.Match.Of, n.Match.Revision, n.Match.At, n.Seq})
	if err != nil {
		return err
	}
	status, answer, err := s.send(ctx, http.MethodPut, "/api/library/items/"+url.PathEscape(n.ItemID)+"/wrong", body)
	if err != nil {
		return err
	}
	var why refusal
	if status != http.StatusNoContent {
		_ = json.Unmarshal(answer, &why)
	}
	switch {
	case status == http.StatusNoContent:
		return s.st.WrongTaken(ctx, n)
	case status == http.StatusConflict && why.Code == "MATCH_CHANGED" && why.Of != nil && why.Revision != nil:
		now := store.WrongMatch{Of: *why.Of, Revision: *why.Revision, At: why.At}
		if now.Same(n.Match) {
			return errNotNow
		}
		return s.st.WrongMatchChanged(ctx, n, now)
	case status == http.StatusConflict && why.Code == "NUMBER_OLDER" && why.Seq != nil:
		return s.st.WrongOlder(ctx, n, *why.Seq)
	case status == http.StatusNotFound && why.Code == "NOT_FOUND":
		return s.st.WrongTitleGone(ctx, n)
	case status == http.StatusNotFound, status == http.StatusMethodNotAllowed, status == http.StatusUnauthorized,
		status == http.StatusServiceUnavailable && why.Code == "OFF":
		// An older one, or one without the key: nothing is known of the title.
		s.off()
		return fmt.Errorf("it takes no numbers: %d", status)
	}
	return errNotNow
}

// send makes a signed request of the catalog's path. Its error names no path,
// which has the title.
func (s *Sender) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("no address: KATALOG_MANAGER_URL")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	s.signer.Sign(req, body, time.Now())
	resp, err := s.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, answer, err
}
