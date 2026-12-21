package http

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/store"
)

// streamTokenTTL is the lifetime of a minted stream token. Long enough
// that an OIDC silent-renew (every ~5 min) plus a few network hiccups
// never invalidates an in-flight playback, short enough that a leaked
// token's blast radius is bounded.
const streamTokenTTL = 6 * time.Hour

// postStreamToken mints a stream token bound to the authenticated user.
// The player swaps the rotating OIDC access token out of <video src>
// for this stable token so token renewals no longer rotate the URL,
// kill the HTTP connection, and SIGKILL the in-flight ffmpeg.
//
// Bound to the user (not a specific item). Scoped server-side via
// StreamMiddleware to the URLs a client cannot put a header on — the
// media and artwork routes, the /events stream, the /play/events beacon
// — so a leaked token can stream the user's media (and post telemetry as
// them) but can't poke at /me/* or /items/* mutations.
//
// None is minted for a subject that holds a ";" or a "|", which would read
// back as marks or end the user part, or is longer than 255 bytes
// (auth.ErrPassSubject): 403, as plain text. None is minted for a person
// whose right libraries names more libraries than a pass holds,
// auth.MaxPassLibraries (64), so that the pass stays within what proxies and
// players keep of an address: 403 with errPassLibraries, as plain text. A
// pass with some of them left out would hide titles without a word. None is minted for an account whose deletion has begun: 401
// account_deleted, or 503 where it waited too long for that deletion to end
// (accountRefused). One minted before runs out by itself. Where the check
// itself fails - the database down - with the caller still there, it is
// logged and the token minted: a token takes no database, and without one
// the apps show no artwork and start no playback. Where the caller went
// (the request's context ended, the check with it), it is answered as a
// failed request, with no token.
// errPassLibraries is the answer, with 403, to a person whose right
// libraries names more libraries than a pass holds.
var errPassLibraries = "This account has more libraries than a stream pass can hold (" +
	strconv.Itoa(auth.MaxPassLibraries) + "), so it can't play here. An admin can narrow its libraries."

func postStreamToken(signer *auth.Signer, st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if err := st.CheckAccount(r.Context(), userID); err != nil {
			if accountRefused(w, r, err, "a stream token") {
				return
			}
			if r.Context().Err() != nil {
				storeFailed(w, r, err)
				return
			}
			logFailure(r, "the database", "the account's check, minted all the same", err)
		}
		// The token carries the person's rights, as the bearer says them, a
		// mark for each, so the media routes hold the person to them as the
		// bearer routes do.
		token, exp, err := signer.MintPass(userID, auth.RightsFromContext(r.Context()), streamTokenTTL)
		if passRefused(w, r, userID, err) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"stream_token": token,
			"expires_at":   exp.UTC().Format(time.RFC3339),
		})
	}
}

// passRefused answers r where err is why no pass was minted for userID, and
// reports whether it did: a stream token's, or a play session's.
func passRefused(w http.ResponseWriter, r *http.Request, userID string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, auth.ErrPassSubject):
		// A subject that holds a ; or a | would read back as another
		// account, or as no token: the identity provider's subjects
		// are UUIDs, so this is one set up otherwise.
		slog.Error("stream token: none is minted for a subject that holds a ; or a |, or is longer than 255 bytes", "sub", logline.Quote(userID))
		http.Error(w, "no stream token for this account: its subject holds a ; or a |, or is longer than 255 bytes", http.StatusForbidden)
	case errors.Is(err, auth.ErrPassLibraries):
		// A pass with some of the libraries left out would hide titles
		// without a word: none, and the person is told why.
		slog.Warn("stream token: none is minted for an account with more libraries than a pass holds",
			"sub", logline.Quote(userID), "most", auth.MaxPassLibraries)
		http.Error(w, errPassLibraries, http.StatusForbidden)
	default:
		logFailure(r, "the stream token", "minting it", err)
		http.Error(w, "no stream token", http.StatusInternalServerError)
	}
	return true
}
