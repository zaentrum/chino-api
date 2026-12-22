package http

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// Deleting an account. A person deletes their own from any app — the app
// stores require it of every app that makes accounts — with DELETE /api/v1/me:
// chino-api deletes what it keeps of them (their progress, watch history,
// watchlists, likes and the settings their account keeps) and asks portal-api, with the account deletion token
// and the person's own bearer, to delete their account in the platform's
// realm. The order is: that the person asked is kept, by the account's id
// alone (store.BeginOwnDeletion); portal-api deletes the account, or finds it
// gone already; the data is deleted, in one transaction. Nothing is touched,
// and no transaction is open, before the account is gone: where portal-api
// refuses (the last admin; an administrator of Keycloak itself) or does not
// answer, everything is as it was, and asking again starts over. Where the
// data's deletion fails, or chino-api stops before it, or portal-api's answer
// never came, what was kept brings it to its end later (own_deletion.go).
//
// Once the data's deletion has begun, nothing more is kept for the person: a
// write sent while it is open waits for its end, and once it is committed
// that write, and any after it with a bearer still valid, is refused with 401
// account_deleted (storeFailed), on which the app signs the account out. The
// account's id is kept for store.DeletedAccountKept to refuse them, and
// nothing else of it. What is written before, while portal-api is asked, goes
// with the rest, or stays with the account.
//
// portal-api, deleting a person an admin deletes on the People page, asks
// for their data first with DELETE /api/v1/admin/accounts/{sub}/data — the
// account's subject, its Keycloak id — with the admin's bearer, holding the
// admin role, and the same token. That deletion is committed before
// portal-api deletes the account itself; where that later step fails, the
// person still has their account, and portal-api asks chino-api to forget the
// deletion with DELETE /api/v1/admin/accounts/{sub}/deleted?deletion=, the
// value the data's answer gave, so that their writes go in again at once.
// So the admin's deletion keeps the account's code, which a shared device
// guards it with, for as long as the account may stay, however late the undo
// comes and also where none does. chino-api can't tell that an account is
// gone: the code is cleared by DELETE /api/v1/admin/accounts/{sub}/lock once
// the account is gone (store.DeleteUserDataBeforeAccount). These two routes,
// as the lock's, take the bearer in the Authorization header alone
// (bearerInHeader).

// deletionFinish bounds what a person's deletion does once it has begun, on
// a context of its own: the calls by which portal-api deletes the account,
// and the deletion of the data after them. deletionAsk bounds each call, 20 s,
// so that where the first gives no answer a second fits; deletionEnd, 15 s,
// is kept for the data: two asks and the end add up to deletionFinish, 55 s,
// which the store holds the deletion for (store.BeginOwnDeletion).
// deletionAsk is a variable for the tests alone.
const (
	deletionEnd    = 15 * time.Second
	deletionFinish = 2*20*time.Second + deletionEnd
)

var deletionAsk = 20 * time.Second

// askPortal asks portal-api to delete the account of r's bearer, bounded by
// deletionAsk; where it gives no answer, or a 5xx, it asks once more: an
// account portal-api deleted, whose answer did not come, is answered gone
// the second time. A 4xx is not asked again: it would be answered the same.
// asked is how often it asked.
func askPortal(ctx context.Context, r *http.Request, pc *portal.Client, token string) (asked int, err error) {
	ask := func() error {
		ctx, cancel := context.WithTimeout(ctx, deletionAsk)
		defer cancel()
		return pc.DeleteAccount(ctx, bearerFrom(r), token)
	}
	err = ask()
	var answered *portal.Answered
	if errors.Is(err, portal.ErrPortalUnavailable) && (!errors.As(err, &answered) || answered.Status >= 500) {
		logErrorAt(slog.LevelWarn, r, "account deletion: portal-api gave no answer, or a 5xx; asked once more", err)
		return 2, ask()
	}
	return 1, err
}

// deleteMe handles DELETE /api/v1/me.
func deleteMe(st *store.Store, pc *portal.Client, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("token") {
			// The deprecated bearer in the query string: a link someone
			// could be sent. An account is deleted with the header only.
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bearer_in_url",
				"message": "Send the bearer in the Authorization header to delete an account."})
			return
		}
		if token == "" || !pc.Enabled() {
			writeJSON(w, http.StatusNotImplemented, deletionUnavailable)
			return
		}
		sub, err := auth.SubjectFromContext(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		begun, first, err := st.BeginOwnDeletion(r.Context(), sub)
		if err != nil {
			logFailureAt(slog.LevelError, r, "the database", "the account's deletion", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "data_not_deleted",
				"message": "Your data could not be deleted, so nothing was. Try again later."})
			return
		}
		// Begun, the deletion goes to its end whether or not the caller
		// waits for the answer. Its own context, which the caller's leaving
		// does not cancel, bounded by deletionFinish: the calls to
		// portal-api, then deletionEnd for the data.
		finish := context.WithoutCancel(r.Context())
		asks, cancelAsks := context.WithTimeout(finish, deletionFinish-deletionEnd)
		defer cancelAsks()
		asked, err := askPortal(asks, r, pc, token)
		ctx, cancel := context.WithTimeout(finish, deletionEnd)
		defer cancel()
		var refused *portal.AccountRefused
		switch {
		case err == nil || errors.Is(err, portal.ErrAccountGone):
			account := "deleted"
			if err != nil {
				account = "gone"
			}
			deleted, derr := deleteOwnData(ctx, st, sub)
			if derr != nil {
				// The account is gone, which is what the person asked and
				// what the app has to know: it signs the account out. The
				// data needs nobody any more (own_deletion.go).
				logErrorAt(slog.LevelError, r, "account deletion: the account is gone, its data could not be deleted yet; tried again", derr)
				writeJSON(w, http.StatusOK, map[string]any{"account": account, "deleted": store.Deleted{}, "data": "pending"})
				return
			}
			slog.Info("account deletion: a person deleted their account", "account", account,
				"progress", deleted.Progress, "watched", deleted.Watched, "watchlists", deleted.Watchlists, "likes", deleted.Likes, "settings", deleted.Settings)
			writeJSON(w, http.StatusOK, map[string]any{"account": account, "deleted": deleted})
		case errors.As(err, &refused):
			// The account stays, as far as this deletion goes. Where another
			// ask may still run at portal-api, this one's first or an earlier
			// deletion's, it is looked up later all the same.
			if first && asked == 1 {
				if derr := st.DropOwnDeletion(ctx, begun); derr != nil {
					logErrorAt(slog.LevelWarn, r, "account deletion: a refused deletion is still kept; portal-api is asked about it later", derr)
				}
			}
			if answer, named := refusedByCase[refused.Code]; named {
				writeJSON(w, http.StatusConflict, answer)
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": "refused", "message": refused.Message})
		default:
			logErrorAt(slog.LevelError, r, "account deletion: portal-api did not delete the account", err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "account_not_deleted",
				"message": "Your account could not be deleted right now. Try again later."})
		}
	}
}

// The cases of a refused or impossible account deletion, in the form of
// ADR-0023, part 4 (change 16.C24): the app has the sentence for each.
var (
	deletionUnavailable = codeAnswer{Error: "account_deletion_unavailable",
		Detail: "accounts are not deleted from the apps on this server"}
	// The same to an admin who counts the gone accounts or deletes the data
	// of one: with a sentence, which the apps are not sent (16.C24).
	deletionUnavailableToAdmin = codeAnswer{Error: deletionUnavailable.Error,
		Message: "Accounts are not deleted on this server.",
		Detail:  deletionUnavailable.Detail}
	refusedByCase = map[string]codeAnswer{
		portal.LastAdmin: {Error: "account_last_admin",
			Detail: "portal-api refused: the last admin"},
		portal.IdentityAdmin: {Error: "account_identity_admin",
			Detail: "portal-api refused: an administrator of the sign-in service"},
	}
)

// fromPortal reports whether r is portal-api's, on a route of an admin's
// deletion of an account: an admin's bearer, with the admin role, and the
// account deletion token. Else it has answered r: 501 where no token is set
// up, 403 without it.
func fromPortal(w http.ResponseWriter, r *http.Request, admin adminAccess, token string) bool {
	if !admin.allow(w, r) {
		return false
	}
	if token == "" {
		writeJSON(w, http.StatusNotImplemented, deletionUnavailable)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(portal.DeletionHeader)), []byte(token)) != 1 {
		slog.Warn("account deletion: an admin's route was asked for without the deletion token", "route", logline.Route(r))
		http.Error(w, "forbidden: an account's data is deleted with the account, by portal-api", http.StatusForbidden)
		return false
	}
	return true
}

// deleteAccountData handles DELETE /api/v1/admin/accounts/{sub}/data: what
// chino-api keeps of an account an admin is deleting. For portal-api: the
// admin's bearer, with the admin role, and the account deletion token.
func deleteAccountData(st *store.Store, admin adminAccess, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromPortal(w, r, admin, token) {
			return
		}
		d, err := st.DeleteUserDataBeforeAccount(r.Context(), accountOf(r))
		if err == nil {
			err = d.Commit(r.Context())
		}
		if err != nil {
			logFailureAt(slog.LevelError, r, "the database", "an account's data, for portal-api", err)
			http.Error(w, "the data could not be deleted", http.StatusInternalServerError)
			return
		}
		answer := map[string]any{"deleted": d.Deleted}
		if d.ID != "" {
			// What the deletion is forgotten by, should the account stay.
			answer["deletion"] = d.ID
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

// forgetDeletion handles DELETE
// /api/v1/admin/accounts/{sub}/deleted?deletion=…: an admin's deletion of an
// account whose later step failed. portal-api deletes the account's data
// first (deleteAccountData, which answers the deletion's value) and the
// account after; where that fails, the person still has their account, and
// chino-api stops keeping that deletion's id (store.ForgetDeletion): their
// writes go in again at once. The data deleted stays deleted. Where the id
// kept is another deletion's (the person's own, since) or none is, there is
// nothing of this deletion's to undo: 409 deletionNotKept, and the id stays.
// For portal-api, as the data: an admin's bearer, with the admin role, and
// the account deletion token. 204; 400 without deletion, or with it twice.
func forgetDeletion(st *store.Store, admin adminAccess, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromPortal(w, r, admin, token) || !once(w, r, "deletion", "deletion is given once") {
			return
		}
		deletion := r.URL.Query().Get("deletion")
		if deletion == "" {
			http.Error(w, "deletion is required", http.StatusBadRequest)
			return
		}
		err := st.ForgetDeletion(r.Context(), accountOf(r), deletion)
		switch {
		case errors.Is(err, store.ErrDeletionNotKept):
			writeJSON(w, http.StatusConflict, deletionNotKept)
		case accountRefused(w, r, err, "an undo of a deletion"):
		case err != nil:
			storeFailed(w, r, err)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// deletionNotKept is the answer, with 409, to the undoing of a deletion of
// which no id is kept: it was undone already or is past its hour, or another
// deletion of the account has kept its own since, which stays. A code of
// ADR-0023, part 4, that needs no values.
var deletionNotKept = codeAnswer{Error: "deletion_not_kept",
	Detail: "no id of this deletion is kept: nothing of its own to undo"}
