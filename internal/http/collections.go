package http

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// The catalog's collections for the apps (L.C15). katalog-api decides what a
// person is given of them, from their bearer and limits, as for every list
// (katalog/collections.go), and katalog-manager, which holds the pictures,
// whom it gives those to. chino-api adds no rule of its own: it has none it
// could hold a collection to, which is not a title (gate).

// listCollections -> GET /api/v1/collections?limit=&offset=: the collections
// the viewer is given, by name, each with the addresses of its pictures. A
// catalog without collections has none; one that fails is 502, as for every
// list.
func listCollections(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		number := func(name string) int {
			n, err := strconv.Atoi(r.URL.Query().Get(name))
			if err != nil {
				return 0 // as katalog-api takes one it can't read
			}
			return n
		}
		list, err := kc.ListCollections(r.Context(), bearerFrom(r), number("limit"), number("offset"))
		if err != nil {
			catalogFailedCode(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

// getCollection -> GET /api/v1/collections/{id}: the collection with its
// titles in its order, each as a list answers one, with the viewer's
// watched_at. 404 for one the viewer is not given, as for one there is not.
func getCollection(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if id == "" { // its path would name the list
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		c, err := kc.GetCollection(r.Context(), bearerFrom(r), id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if c == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		userID, _ := auth.SubjectFromContext(r.Context())
		stampWatchedSlice(r.Context(), st, userID, c.Items)
		writeJSON(w, http.StatusOK, c)
	}
}

// proxyCollectionArtwork -> GET /api/v1/collections/{id}/poster and
// /backdrop: the picture from katalog-manager, asked with the credential of
// the request (its bearer, or the stream pass in its query) as a title's
// artwork is. It answers 404 to a person who is not given the collection, as
// for one there is not, and for a picture there is none of.
func proxyCollectionArtwork(kc *katalog.Client, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/artwork/collection/"+id+"/"+kind, bearerFrom(r))
	}
}
