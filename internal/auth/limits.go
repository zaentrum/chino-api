package auth

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Limits are the rights that say which titles of the catalog a person is
// served: a title has to be allowed by the cap and be in one of the
// libraries. The zero value limits nothing.
type Limits struct {
	// MaxRating is the person's rating cap, an age; nil for none.
	MaxRating *int
	// Libraries are the ids of the libraries the person sees; nil for every
	// library, empty for none.
	Libraries []string
}

// Limits are the rights of r that say which titles its person is served.
func (r Rights) Limits() Limits { return Limits{MaxRating: r.MaxRating, Libraries: r.Libraries} }

// LimitsFromContext are the limits of the request's person
// (RightsFromContext).
func LimitsFromContext(ctx context.Context) Limits { return RightsFromContext(ctx).Limits() }

// WithLibraries is ctx for a person who sees the libraries ids alone, none of
// them for an empty list.
func WithLibraries(ctx context.Context, ids []string) context.Context {
	r, _ := ctx.Value(rightsKey).(Rights)
	r.Libraries = append([]string{}, ids...)
	return context.WithValue(ctx, rightsKey, r)
}

// Limited reports whether l limits its person at all.
func (l Limits) Limited() bool { return l.MaxRating != nil || l.Libraries != nil }

// The parameters katalog-api takes a person's limits in. It holds an answer
// to those of the request's bearer as well, so a parameter only ever takes
// away.
const (
	maxRatingParam = MaxRatingClaim
	librariesParam = LibrariesClaim
)

// SetQuery sets the parameters of q, a query of katalog-api's, that hold its
// answer to l, in place of any that were there: max_rating the cap, and
// libraries the ids joined by commas, empty for a person who sees none.
func (l Limits) SetQuery(q url.Values) {
	q.Del(maxRatingParam)
	q.Del(librariesParam)
	if l.MaxRating != nil {
		q.Set(maxRatingParam, strconv.Itoa(*l.MaxRating))
	}
	if l.Libraries != nil {
		q.Set(librariesParam, strings.Join(l.libraries(), ","))
	}
}

// Key names l among the limits of all persons: an answer kept for a person
// with these limits is one for every person with the same, in whatever order
// the libraries were listed, and for nobody else.
func (l Limits) Key() string {
	cap, libraries := "-", "*"
	if l.MaxRating != nil {
		cap = strconv.Itoa(*l.MaxRating)
	}
	if l.Libraries != nil {
		libraries = strings.Join(l.libraries(), ",")
	}
	return cap + "/" + libraries
}

// libraries are l's libraries, sorted, each once.
func (l Limits) libraries() []string {
	ids := slices.Clone(l.Libraries)
	slices.Sort(ids)
	return slices.Compact(ids)
}
