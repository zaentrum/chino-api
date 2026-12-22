package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The later end of a person's own deletion (deleteMe). One is still kept
// where the account is gone and the deletion of its data failed, where
// chino-api stopped in between, where portal-api's answer never came, and
// where a restored backup of the database brought it back. The person's
// sign-in is not kept and could not be used: the account may be gone. So
// chino-api asks portal-api, as itself, with the account deletion token,
// whether the identity provider still has the account
// (portal.Client.AccountGone), and deletes the data only where the answer
// names that account and says gone. An account that is there
// store.OwnDeletionEnds after it was asked for stays, and its deletion is
// forgotten. Anything else, a portal-api from before the route among it,
// leaves both as they are for a later try.

// ownDeletionsEvery is how often a replica looks for deletions to end.
const ownDeletionsEvery = time.Minute

// EndOwnDeletions ends the own deletions still kept, at the start and every
// ownDeletionsEvery until ctx ends; never without a database, or where
// accounts are not deleted here: a chino-api that has lost the token or
// portal-api's address then says how many nobody ends.
func EndOwnDeletions(ctx context.Context, cfg config.Config, st *store.Store) {
	pc := portal.New(cfg.PortalBaseURL)
	if st == nil {
		return
	}
	if cfg.AccountDeletionToken == "" || !pc.Enabled() {
		n, err := st.CountOwnDeletions(ctx)
		switch {
		case err != nil:
			slog.Warn("account deletion: the deletions still to end could not be counted, and none is ended without the deletion token and portal-api's address", "err", err)
		case n > 0:
			slog.Warn("account deletion: deletions are still to end, and none is without the deletion token (ACCOUNT_DELETION_TOKEN) and portal-api's address (PORTAL_BASE_URL)", "deletions", n)
		}
		return
	}
	for {
		endOwnDeletions(ctx, st, pc, cfg.AccountDeletionToken)
		select {
		case <-ctx.Done():
			return
		case <-time.After(ownDeletionsEvery):
		}
	}
}

// endOwnDeletions tries each own deletion that is free, once: a try puts it
// behind the others, a minute away at least. A failure that may be one
// account's alone holds up no other; after one that would meet the next
// account too, the rest waits for the next run.
func endOwnDeletions(ctx context.Context, st *store.Store, pc *portal.Client, token string) {
	for ctx.Err() == nil {
		o, found, err := st.ClaimOwnDeletion(ctx)
		if err != nil {
			slog.Warn("account deletion: the deletions still to end could not be read", "err", err)
			return
		}
		if !found || !endOwnDeletion(ctx, st, pc, token, o) {
			return
		}
	}
}

// endOwnDeletion tries o and says whether another is worth trying now.
func endOwnDeletion(ctx context.Context, st *store.Store, pc *portal.Client, token string, o store.OwnDeletion) (goOn bool) {
	ask, cancel := context.WithTimeout(ctx, deletionAsk)
	gone, err := pc.AccountGone(ask, o.UserID, token)
	cancel()
	ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), deletionEnd)
	defer cancel()
	switch {
	case err != nil:
		slog.Warn("account deletion: portal-api did not say whether an account is gone; its data stays until it does", "account", o.UserID, "err", err)
		goOn = oneAccounts(err)
	case gone:
		deleted, err := deleteOwnData(ctx, st, o.UserID)
		if err == nil {
			slog.Info("account deletion: the data of an account that is gone is deleted, later than the account", "account", o.UserID,
				"progress", deleted.Progress, "watched", deleted.Watched, "watchlists", deleted.Watchlists, "likes", deleted.Likes, "settings", deleted.Settings)
			return true
		}
		slog.Error("account deletion: the account is gone, its data could not be deleted yet; tried again", "account", o.UserID, "err", err)
		goOn = true
	default:
		goOn = true
		dropped, err := st.DropEndedOwnDeletion(ctx, o)
		if dropped {
			slog.Info("account deletion: an account whose deletion was asked for is still there: it stays, and its data", "account", o.UserID)
			return true
		}
		if err != nil {
			slog.Warn("account deletion: the deletion of an account that stays is still kept", "account", o.UserID, "err", err)
		}
	}
	if err := st.LaterOwnDeletion(ctx, o); err != nil {
		slog.Warn("account deletion: a deletion waits for its hold to end before it is tried again", "account", o.UserID, "err", err)
	}
	return goOn
}

// oneAccounts reports whether portal-api, having failed one account so, may
// still answer for another: it answered 200 without saying it, or 500 or 502,
// which it answers where the identity provider fails one account. No answer
// at all, or another status, would meet the next account too.
func oneAccounts(err error) bool {
	var answered *portal.Answered
	if !errors.As(err, &answered) {
		return false
	}
	switch answered.Status {
	case http.StatusOK, http.StatusInternalServerError, http.StatusBadGateway:
		return true
	}
	return false
}

// deleteOwnData deletes what is kept of sub, whose account is gone, and what
// is kept of the deletion with it: all of it, or nothing and an error.
func deleteOwnData(ctx context.Context, st *store.Store, sub string) (store.Deleted, error) {
	d, err := st.DeleteUserData(ctx, sub)
	if err != nil {
		return store.Deleted{}, err
	}
	if err := d.Commit(ctx); err != nil {
		return store.Deleted{}, err
	}
	return d.Deleted, nil
}
