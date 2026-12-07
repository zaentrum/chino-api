package http

import (
	"net/http"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// GET /api/v1/me answers who the bearer's person is and what they may do
// (people.md, What chino-api does with them): the account's id and name, as
// the bearer gives them, the rights as chino-api read them from it
// (auth.Rights), and whether the account has a code (the account lock). The
// apps read the rights here and never from a token.
//
//	{"sub": "…", "name": "Mia",
//	 "rights": {"libraries": ["kids", "shows"], "maxRating": 12,
//	            "downloads": false, "maxHeight": 1080, "maxStreams": 2},
//	 "lock": {"set": false}}
//
// A right the bearer does not carry is null, and downloads is true; a name
// it does not give is null. Without a database lock.set is false; a
// database that fails is answered as a read that failed (storeFailed).

// meAnswer is the answer of GET /api/v1/me.
type meAnswer struct {
	Sub    string      `json:"sub"`
	Name   *string     `json:"name"`
	Rights rightsShown `json:"rights"`
	Lock   lockShown   `json:"lock"`
}

// rightsShown are a person's rights as GET /api/v1/me says them.
type rightsShown struct {
	Libraries  []string `json:"libraries"`
	MaxRating  *int     `json:"maxRating"`
	Downloads  bool     `json:"downloads"`
	MaxHeight  *int     `json:"maxHeight"`
	MaxStreams *int     `json:"maxStreams"`
}

// lockShown is whether the account has a code, as GET /api/v1/me says it.
type lockShown struct {
	Set bool `json:"set"`
}

// getMe handles GET /api/v1/me.
func getMe(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sub, err := auth.SubjectFromContext(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		rights := auth.RightsFromContext(r.Context())
		answer := meAnswer{Sub: sub, Rights: rightsShown{
			Libraries:  rights.Libraries,
			MaxRating:  rights.MaxRating,
			Downloads:  !rights.NoDownloads,
			MaxHeight:  rights.MaxHeight,
			MaxStreams: rights.MaxStreams,
		}}
		if name := auth.NameFromContext(r.Context()); name != "" {
			answer.Name = &name
		}
		if st != nil {
			lock, err := st.LockOf(r.Context(), sub)
			if err != nil {
				storeFailed(w, r, err)
				return
			}
			answer.Lock.Set = lock.Set
		}
		writeJSON(w, http.StatusOK, answer)
	}
}
