package http

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

// The second step after a restore of the database (#66): an admin has counted
// the accounts that are gone (account_count.go) and has the data of one of
// them deleted, with DELETE /api/v1/admin/accounts/{sub}/gone. One account a
// request; none deletes several.
//
// What a count said is not relied on: portal-api is asked for the account
// again, right before its data is deleted, and only a 200 that names it and
// says gone lets the deletion go on. An account that is there, one made again
// since the count among them, and one that can't be told of keep everything.
//
// Unlike DELETE …/data, which portal-api calls before it deletes an account,
// this needs no deletion token from the caller, as it can delete nothing of an
// account that exists; and it takes the account's code too, which the other
// leaves for as long as the account may stay.

// accountIsThere is the answer, with 409, for an account that is not gone.
var accountIsThere = codeAnswer{Error: "account_there",
	Message: "The account is there. Its data stays.",
	Detail:  "the account is there: its data stays"}

// deleteGoneAccount handles DELETE /api/v1/admin/accounts/{sub}/gone.
func deleteGoneAccount(st *store.Store, pc *portal.Client, admin adminAccess, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		if token == "" || !pc.Enabled() {
			writeJSON(w, http.StatusNotImplemented, deletionUnavailableToAdmin)
			return
		}
		if st == nil {
			http.Error(w, errNoAccountData, http.StatusServiceUnavailable)
			return
		}
		sub := accountOf(r)
		ask, cancelAsk := context.WithTimeout(r.Context(), deletionAsk)
		defer cancelAsk()
		gone, err := pc.AccountGone(ask, sub, token)
		if err != nil {
			logErrorAt(slog.LevelWarn, r, "account deletion: portal-api did not say whether an account is gone; its data stays", unheard(err))
			writeJSON(w, http.StatusBadGateway, cannotTell(err))
			return
		}
		if !gone {
			writeJSON(w, http.StatusConflict, accountIsThere)
			return
		}
		// Begun, it goes to its end whether or not the caller waits.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deletionEnd)
		defer cancel()
		d, err := st.DeleteUserData(ctx, sub)
		if err == nil {
			err = d.Commit(ctx)
		}
		if err != nil {
			logErrorAt(slog.LevelError, r, "account deletion: the data of an account that is gone could not be deleted", err)
			http.Error(w, errDatabase, http.StatusInternalServerError)
			return
		}
		slog.Info("account deletion: an admin deleted the data of an account that is gone", "rows", d.Rows)
		writeJSON(w, http.StatusOK, map[string]any{"account": "gone", "rows": d.Rows, "deleted": d.Deleted})
	}
}
