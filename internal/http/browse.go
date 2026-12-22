package http

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/zaentrum/chino-api/internal/katalog"
)

// How much of a list's filters is passed on, as much as katalog-api reads: so
// many genres, and so many characters of title_contains.
const (
	maxListGenres    = 64
	maxTitleContains = 200
)

// buildBrowseFilter forwards chino-web's browse query parameters
// (year_min, year_max, rating_min, genre - repeated for several -,
// title_contains, sort) to the katalog-api
// `/api/v1/{movies,series}` endpoint. katalog-api expects native
// params (parseListOpts in katalog-api/internal/http/items.go), NOT
// OData $filter / $orderby — we tried OData once and katalog-api
// silently dropped the values, which is why Top Rated used to come
// back alphabetic. Defensive: bad values are dropped rather than
// erroring the request.
func buildBrowseFilter(r *http.Request) url.Values {
	out := url.Values{}
	q := r.URL.Query()

	if v := q.Get("year_min"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 1800 && n < 2200 {
			out.Set("year_min", strconv.Itoa(n))
		}
	}
	if v := q.Get("year_max"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 1800 && n < 2200 {
			out.Set("year_max", strconv.Itoa(n))
		}
	}
	if v := q.Get("rating_min"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 10 {
			out.Set("rating_min", strconv.FormatFloat(f, 'f', 1, 64))
		}
	}
	for _, v := range q["genre"] {
		if v != "" && len(out["genre"]) < maxListGenres && !slices.Contains(out["genre"], v) {
			out.Add("genre", v)
		}
	}
	// The filter bar's search (change 5.C1): the titles whose title holds it.
	if v := strings.TrimSpace(q.Get("title_contains")); v != "" {
		if r := []rune(v); len(r) > maxTitleContains {
			v = string(r[:maxTitleContains])
		}
		out.Set("title_contains", v)
	}
	switch q.Get("sort") {
	case "rating", "year", "title", "newest":
		out.Set("sort", q.Get("sort"))
	}
	return out
}

// listGenres returns the catalogue's distinct genre names so the browse
// filter chips on chino-web reflect what's actually in the library.
func listGenres(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		names, err := kc.ListGenres(r.Context(), bearerFrom(r))
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"genres": names})
	}
}
