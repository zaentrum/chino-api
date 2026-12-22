package http

import (
	"net/http"
	"regexp"

	"github.com/go-chi/chi/v5"
)

// The free parts of a media route's path go on in the path asked of another
// service, and a part comes as the client wrote it (%2F) or decoded (%3F, a
// ?), so each is held to its form. A part whose route gives a pattern for it
// (rendId, seg, audioIdx, streamIndex, n, an extra's quality) is held by the
// pattern; the others are held here.

// rungShapes are the shapes of a rung chino-stream serves under
// /api/play/{id}/{quality}/ of a title: the transcoded ladder, the stream
// copy, the copied video, a copied audio track and one converted to 5.1. Its
// stream copy masters name the last four, so a title's routes take them; an
// extra has the ladder alone (router.go).
const rungShapes = "(high|medium|low|copy|video|audiocopy[0-9]+|surround[0-9]+)"

// pathForms are the forms of the parts no route's pattern holds, by the
// parameter's name.
var pathForms = map[string]*regexp.Regexp{
	// the id of a title, a person, a subtitle or a font: one path segment
	// with nothing in it that a path or a URL reads as anything but itself
	"id":      regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`),
	"quality": regexp.MustCompile(`^` + rungShapes + `$`),
	"extraId": extraID,
}

// heldToForm is the middleware of the media group that answers 404 to a path
// with a part that is empty or has not its form, before anything is asked of
// the catalog, of chino-stream or of katalog-manager.
func heldToForm(next http.Handler) http.Handler {
	return partsHeld(next, func(name, value string) bool {
		form := pathForms[name]
		return value != "" && (form == nil || form.MatchString(value))
	})
}

// noEmptyPart is the middleware of a cast session's play routes that answers
// 404 to a path with an empty part. Their other forms are their patterns and
// the session's own title, subtitles and fonts, another of which is 403.
func noEmptyPart(next http.Handler) http.Handler {
	return partsHeld(next, func(_, value string) bool { return value != "" })
}

// partsHeld serves a request with next where ok takes each part of its path,
// and answers 404 otherwise. A route's pattern does not do for an empty part:
// chi matches one whatever the pattern says.
func partsHeld(next http.Handler, ok func(name, value string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		params := chi.RouteContext(r.Context()).URLParams
		for i, name := range params.Keys {
			// "*" is chi's own, of a mounted router
			if name != "*" && !ok(name, params.Values[i]) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// noDotID is the middleware of the signed-in routes that answers 404 to "."
// and ".." as {id}: a path made with one names something else.
func noDotID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := chi.URLParam(r, "id"); id == "." || id == ".." {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}
