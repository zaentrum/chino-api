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

// A VobSub subtitle is two files: its index (.idx), which a cast session
// opens at the .vtt address every subtitle has, and its pictures (.sub), which
// chino-stream serves at /api/play/subs/{id}.sub. The session's list names the
// second address beside the first (castSubtitles), and the route of it
// (castRoutes) is held as the first is, to the session's title and its list,
// and to a VobSub subtitle of it (castVobSub).

// castSubtitle is a subtitle as a cast session's list gives it: as the
// sender's own list does, and for a VobSub one the address of its pictures.
type castSubtitle struct {
	katalog.Subtitle
	PicturesURL string `json:"pictures_url,omitempty"`
}

// isVobSub reports whether the catalog recorded s as a VobSub subtitle.
func isVobSub(s katalog.Subtitle) bool { return strings.EqualFold(s.Format, "vobsub") }

// castSubtitles is subs, a session's subtitles with their addresses under
// /api/v1/cast, each VobSub one with the address of its pictures.
func castSubtitles(subs []katalog.Subtitle) []castSubtitle {
	out := make([]castSubtitle, len(subs))
	for i, s := range subs {
		out[i].Subtitle = s
		if isVobSub(s) {
			out[i].PicturesURL = castPath("/api/v1/play/subs/" + s.ID + ".sub")
		}
	}
	return out
}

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
					Subtitles []castSubtitle `json:"subtitles"`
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
			if !slices.ContainsFunc(list.Subtitles, func(s castSubtitle) bool { return s.ID == id && isVobSub(s.Subtitle) }) {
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

// proxySubtitlePictures forwards a cast session's request of a VobSub
// subtitle's pictures to chino-stream, by the subtitle's id.
func proxySubtitlePictures(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/subs/"+id+".sub", bearerFrom(r))
	}
}
