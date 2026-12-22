package http

import (
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// The streams playing now, and stopping one (P.C10; people.md, The page
// watching now):
//
//   - GET /api/v1/admin/play/sessions, for an admin: the sessions that are
//     alive, of every account;
//   - DELETE /api/v1/admin/play/sessions/{sessionId}, for an admin: ends one,
//     with by admin and the admin's name, which its player is told at its
//     next beat or play request (play_sessions.go).
//
// Both are for the admin role, as the other admin routes, with the bearer in
// the Authorization header alone.

// playRequired is whether a stream needs a session. It does not (P.C12): a
// player that opens none plays, and is not listed.
const playRequired = false

// playNow is a session that is alive, as an admin is shown it. What is not
// known is left out; a visit to zap names no title.
type playNow struct {
	ID        string         `json:"id"`
	Sub       string         `json:"sub"`
	Name      string         `json:"name,omitempty"`
	Kind      string         `json:"kind"`
	Title     *playTitle     `json:"title,omitempty"`
	Device    playListDevice `json:"device"`
	Client    string         `json:"client,omitempty"`
	State     *string        `json:"state,omitempty"`
	Height    *int           `json:"height,omitempty"`
	Quality   string         `json:"quality,omitempty"`
	StartedAt string         `json:"startedAt"`
}

// playQuality is the name of the quality of the height a beat said (chapter
// 11, section 11.9): a height up to 3% below a standard one counts as it, and
// every other takes the name of the next lower of the table, with its own
// number. "" for no height.
func playQuality(height int) string {
	for _, standard := range []int{240, 360, 480, 540, 576, 720, 1080, 1440, 2160, 4320} {
		if height <= standard && height*100 >= standard*97 {
			height = standard
			break
		}
	}
	name := "Lowest"
	switch {
	case height <= 0:
		return ""
	case height >= 2160:
		return "Ultra (2160p)"
	case height >= 1080:
		name = "High"
	case height >= 720:
		name = "Medium"
	case height >= 480:
		name = "Low"
	}
	return fmt.Sprintf("%s (%dp)", name, height)
}

// getPlayingNow handles GET /api/v1/admin/play/sessions: {"sessions": […],
// "required": false}, newest first, their titles asked of the catalog with
// the admin's bearer.
func getPlayingNow(st *store.Store, kc *katalog.Client, admin adminAccess) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if st == nil {
			http.Error(w, errNoPlayStores, http.StatusServiceUnavailable)
			return
		}
		sessions, err := st.ListPlaySessions(r.Context())
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		titles, done := newPlayTitles(r, kc)
		defer done()
		out := make([]playNow, 0, len(sessions))
		for _, s := range sessions {
			p := playNow{ID: s.ID, Sub: s.UserID, Name: s.UserName, Kind: s.Kind,
				Device: playListDevice{Name: s.DeviceName, Kind: s.DeviceKind}, Client: s.Client,
				State: s.State, Height: s.Height, StartedAt: s.StartedAt.UTC().Format(time.RFC3339)}
			if s.Height != nil {
				p.Quality = playQuality(*s.Height)
			}
			if s.Kind != store.PlayKindZap {
				p.Title = titles.of(s.ItemID, s.ExtraID)
			}
			out = append(out, p)
		}
		writeJSON(w, http.StatusOK, map[string]any{"sessions": out, "required": playRequired})
	}
}

// stopPlaying handles DELETE /api/v1/admin/play/sessions/{sessionId}: 204
// where this ended the session; 410 session_ended with by whom where it had
// ended, or there is none.
func stopPlaying(st *store.Store, admin adminAccess) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.allow(w, r) {
			return
		}
		if st == nil {
			http.Error(w, errNoPlayStores, http.StatusServiceUnavailable)
			return
		}
		id := chi.URLParam(r, "sessionId")
		if !auth.PlaySessionID(id) {
			auth.WriteSessionEnded(w, store.PlayEndedByTimeout, "")
			return
		}
		end, err := st.StopPlaySession(r.Context(), id, playText(auth.NameFromContext(r.Context())))
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		if end != nil {
			auth.WriteSessionEnded(w, end.By, end.Name)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
