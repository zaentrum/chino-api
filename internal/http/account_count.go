package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The accounts chino-api keeps data of whose account is gone (#66). A database
// restored from a backup made before an account was deleted has that account's
// rows again, and nothing says so: no deletion of it is kept to end
// (own_deletion.go). GET /api/v1/admin/accounts/gone counts them. It runs when
// an admin asks, not at a start and not on a timer, and it changes nothing.
//
// Each account chino-api keeps a row of (store.BeginAccountCount) is asked for
// by its own id (portal.Client.AccountGone): no list of the provider's
// accounts is compared, as one that came in part would have everybody missing
// look gone. Gone is only a 200 that names that account and says gone; every
// other answer is "unknown". After a failure the next account would meet too
// (oneAccounts) no further account is asked, and the answer says it is
// incomplete. Deleting is a second step, one account at a time
// (account_gone.go).

// Variables for the tests alone.
var (
	// goneAsks is how many accounts are asked for at the same time.
	goneAsks = 8
	// goneListed is how many accounts each list of the answer names at most;
	// the numbers count every one.
	goneListed = 500
	// goneCountFor bounds one count, shorter than the request's own bound (the
	// router's 2 minutes), so that what was found is still answered.
	goneCountFor = 100 * time.Second
)

// accountState is what a count found of one account.
type accountState int

const (
	accountNotAsked accountState = iota
	accountThere
	accountGone
	accountUnknown
)

// goneCount is the answer of a count. Accounts is how many chino-api keeps
// data of: There, Gone, Unknown and NotAsked add up to it. Complete is false
// where the count stopped before its end, and Stopped then says why.
type goneCount struct {
	Complete        bool             `json:"complete"`
	Stopped         *codeAnswer      `json:"stopped,omitempty"`
	Accounts        int              `json:"accounts"`
	There           int              `json:"there"`
	Gone            int              `json:"gone"`
	Unknown         int              `json:"unknown"`
	NotAsked        int              `json:"notAsked"`
	GoneAccounts    []countedAccount `json:"goneAccounts"`
	UnknownAccounts []countedAccount `json:"unknownAccounts"`
}

// countedAccount is an account a count lists: its id, the latest time a row of
// it carries, and how many rows are kept of it. No name and no title.
type countedAccount struct {
	Sub          string `json:"sub"`
	LastActivity string `json:"lastActivity"`
	Rows         int64  `json:"rows"`
}

// countRunning is the answer, with 409, while another count is under way.
var countRunning = codeAnswer{Error: "count_running",
	Detail: "a count of the accounts is under way: ask again when it has ended"}

// errNoAccountData is the answer, with 503, of a server without a database.
const errNoAccountData = "no database: this server keeps no account data"

// getGoneAccounts handles GET /api/v1/admin/accounts/gone.
func getGoneAccounts(st *store.Store, pc *portal.Client, admin adminAccess, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if token == "" || !pc.Enabled() {
			writeJSON(w, http.StatusNotImplemented, deletionUnavailableToAdmin)
			return
		}
		if st == nil {
			http.Error(w, errNoAccountData, http.StatusServiceUnavailable)
			return
		}
		accounts, done, err := st.BeginAccountCount(r.Context())
		if errors.Is(err, store.ErrCountRunning) {
			writeJSON(w, http.StatusConflict, countRunning)
			return
		}
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		defer done()

		// The request's context: a caller who goes ends the count.
		ctx, cancel := context.WithTimeout(r.Context(), goneCountFor)
		defer cancel()
		states, stop := askGone(ctx, pc, token, accounts)

		count := countOf(accounts, states)
		switch {
		case stop != nil:
			logErrorAt(slog.LevelWarn, r, "account count: stopped, portal-api did not say whether an account is gone", unheard(stop))
			count.Stopped = cannotTell(stop)
		case count.NotAsked > 0:
			count.Stopped = &codeAnswer{Error: "time_up",
				Values: map[string]any{"seconds": int(goneCountFor / time.Second)},
				Detail: "the count ran out of time before every account was asked for"}
		}
		count.Complete = count.Stopped == nil
		slog.Info("account count: counted the accounts chino-api keeps data of", "accounts", count.Accounts,
			"there", count.There, "gone", count.Gone, "unknown", count.Unknown, "notAsked", count.NotAsked)
		writeJSON(w, http.StatusOK, count)
	}
}

// askGone asks portal-api for each of accounts by its id, in their order,
// goneAsks at a time, and answers what was found of each. After a failure
// that would meet the next account too, which is stop, no further account is
// asked for; nor once ctx ends, which also ends the questions under way: those
// count as not asked.
func askGone(ctx context.Context, pc *portal.Client, token string, accounts []store.AccountData) (states []accountState, stop error) {
	states = make([]accountState, len(accounts))
	var (
		mu   sync.Mutex
		next int
		wg   sync.WaitGroup
	)
	take := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if stop != nil || ctx.Err() != nil || next == len(accounts) {
			return 0, false
		}
		next++
		return next - 1, true
	}
	found := func(i int, gone bool, err error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil && ctx.Err() != nil:
			// Cut off with the count: nothing was said of the account.
		case err != nil:
			states[i] = accountUnknown
			if stop == nil && !oneAccounts(err) {
				stop = err
			}
		case gone:
			states[i] = accountGone
		default:
			states[i] = accountThere
		}
	}
	for range min(goneAsks, len(accounts)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i, ok := take(); ok; i, ok = take() {
				ask, cancel := context.WithTimeout(ctx, deletionAsk)
				gone, err := pc.AccountGone(ask, accounts[i].UserID, token)
				cancel()
				found(i, gone, err)
			}
		}()
	}
	wg.Wait()
	return states, stop
}

// countOf is the numbers and lists of what was found of accounts, in their
// order: the longest without activity first, so that a list that is cut keeps
// those, and leaves out the latest.
func countOf(accounts []store.AccountData, states []accountState) goneCount {
	c := goneCount{Accounts: len(accounts), GoneAccounts: []countedAccount{}, UnknownAccounts: []countedAccount{}}
	list := func(to *[]countedAccount, a store.AccountData) {
		if len(*to) < goneListed {
			*to = append(*to, countedAccount{Sub: a.UserID, Rows: a.Rows, LastActivity: a.LastActivity.UTC().Format(time.RFC3339)})
		}
	}
	for i, a := range accounts {
		switch states[i] {
		case accountThere:
			c.There++
		case accountGone:
			c.Gone++
			list(&c.GoneAccounts, a)
		case accountUnknown:
			c.Unknown++
			list(&c.UnknownAccounts, a)
		default:
			c.NotAsked++
		}
	}
	return c
}

// cannotTell says why a count stopped at err: portal-api gave no answer, or
// one the next account would get too, its status with it: 503 where the
// identity provider does not answer or is not the platform's own, 403 where
// the deletion token differs, 404 from a portal-api without the route.
func cannotTell(err error) *codeAnswer {
	a := &codeAnswer{Error: "portal_cannot_tell",
		Message: "portal-api can't say whether accounts are gone. Nothing was deleted.",
		Detail:  "portal-api can't say whether accounts are gone"}
	var answered *portal.Answered
	if errors.As(err, &answered) {
		a.Values = map[string]any{"status": answered.Status}
	}
	return a
}
