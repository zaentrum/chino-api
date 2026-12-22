package http

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// A VobSub subtitle is two files: its index (.idx), at the .vtt address every
// subtitle has, and its pictures (.sub), which chino-stream serves at
// /api/play/subs/{id}.sub. The subtitles list names the second address beside
// the first (sidecarEntry). A cast session's list does so under /api/v1/cast,
// and its route of the pictures (castRoutes) is held as the first is, to the
// session's title and its list, and to a VobSub subtitle of it (castVobSub).

// isVobSub reports whether the catalog recorded s as a VobSub subtitle.
func isVobSub(s katalog.Subtitle) bool { return strings.EqualFold(s.Format, "vobsub") }

// castVobSub holds the route of a subtitle's pictures (its URL parameter id)
// to a subtitle the session's list, made with the pass, names as VobSub: 404
// for any other, which has no second file.
func castVobSub(st *store.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := st.CastAnswers(r.Context(), castFrom(r.Context()).ID)
			if errors.Is(err, store.ErrCastSessionGone) {
				// Ended since castAuth found it.
				writeJSON(w, http.StatusUnauthorized, castBadSession)
				return
			}
			var (
				a    castAnswers
				list struct {
					Subtitles []katalog.Subtitle `json:"subtitles"`
				}
			)
			if err == nil {
				err = json.Unmarshal(raw, &a)
			}
			if err == nil {
				err = json.Unmarshal(a.Subtitles, &list)
			}
			if err != nil {
				logFailure(r, "the database", "a cast session's answers", err)
				http.Error(w, errDatabase, http.StatusInternalServerError)
				return
			}
			id := chi.URLParam(r, "id")
			if !slices.ContainsFunc(list.Subtitles, func(s katalog.Subtitle) bool { return s.ID == id && isVobSub(s) }) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// castVobSubPictures reports whether contentType is that of a VobSub
// subtitle's pictures, which chino-stream serves as bytes of no type of their
// own, application/octet-stream: the route of them (castFile) passes it as it
// comes.
func castVobSubPictures(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "application/octet-stream"
}

// proxySubtitlePictures forwards the request of a VobSub subtitle's pictures,
// a signed-in app's (GET /api/v1/play/subs/{id}.sub) or a cast session's, to
// chino-stream, by the subtitle's id.
func proxySubtitlePictures(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/subs/"+id+".sub", bearerFrom(r))
	}
}
