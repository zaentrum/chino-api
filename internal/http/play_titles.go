package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zaentrum/chino-api/internal/katalog"
)

// playTitleLimit is how long a list of sessions waits for the catalog to name
// their titles, all of them together: a title it has not named by then is left
// out, and the list is answered all the same.
const playTitleLimit = 3 * time.Second

// playTitle is what a session plays, as the lists name it (people.md, The page
// watching now): a movie by its name and year, an episode by its series, code
// and name, an extra by its title beside them.
type playTitle struct {
	Name  string `json:"name"`
	Year  *int   `json:"year,omitempty"`
	Kind  string `json:"kind"`
	Show  string `json:"show,omitempty"`
	Code  string `json:"code,omitempty"`
	Extra string `json:"extra,omitempty"`
}

// line is t in one line: "Sintel (2010)", "Pioneer One · S01E01 · Earthfall",
// "Sintel · trailer". What is not known is left out.
func (t playTitle) line() string {
	join := func(parts ...string) string {
		kept := parts[:0]
		for _, p := range parts {
			if p != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, " · ")
	}
	switch {
	case t.Extra != "":
		return join(t.Show, t.Code, t.Name, t.Extra)
	case t.Kind == "episode":
		return join(t.Show, t.Code, t.Name)
	case t.Year != nil:
		return fmt.Sprintf("%s (%d)", t.Name, *t.Year)
	}
	return t.Name
}

// playTitles names what the sessions of one list play, asking the catalog with
// the bearer of whoever reads the list, so that it is held to what that person
// may see, and each title once.
type playTitles struct {
	r     *http.Request
	ctx   context.Context
	kc    *katalog.Client
	items map[string]*katalog.Item
	// failed is that a failure of the catalog's has been logged for this list:
	// a title of it may have no name for that alone.
	failed bool
}

// newPlayTitles is the titles of r's list, and the end of their time.
func newPlayTitles(r *http.Request, kc *katalog.Client) (*playTitles, context.CancelFunc) {
	return newPlayTitlesWithin(r, kc, playTitleLimit)
}

// newPlayTitlesWithin is newPlayTitles with the time limit.
func newPlayTitlesWithin(r *http.Request, kc *katalog.Client, limit time.Duration) (*playTitles, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	return &playTitles{r: r, ctx: ctx, kc: kc, items: map[string]*katalog.Item{}}, cancel
}

// item is the catalog's item id, with its extras where extras is true; nil
// where there is none, the person may not see it or the catalog did not say.
func (p *playTitles) item(id string, extras bool) *katalog.Item {
	key := id
	if extras {
		key += "+extras"
	}
	if it, asked := p.items[key]; asked {
		return it
	}
	get := p.kc.GetItem
	if extras {
		get = p.kc.GetItemDetail
	}
	it, err := get(p.ctx, bearerFrom(p.r), id)
	if err != nil {
		if !p.failed {
			p.failed = true
			logFailure(p.r, "katalog-api", "the title of a play session", err)
		}
		it = nil
	}
	p.items[key] = it
	return it
}

// of is the title of the item itemID, or of its extra extraID; nil where the
// item is not known.
func (p *playTitles) of(itemID string, extraID *string) *playTitle {
	it := p.item(itemID, extraID != nil)
	if it == nil {
		return nil
	}
	t := &playTitle{Name: it.Title, Year: it.Year, Kind: it.Type}
	if it.Type == "episode" {
		if it.SeasonNumber != nil && it.EpisodeNumber != nil {
			t.Code = fmt.Sprintf("S%02dE%02d", *it.SeasonNumber, *it.EpisodeNumber)
		}
		if it.ParentID != "" {
			if series := p.item(it.ParentID, false); series != nil {
				t.Show = series.Title
			}
		}
	}
	if extraID != nil {
		for _, x := range it.Extras {
			if x.ID == *extraID {
				t.Extra = x.Title
			}
		}
	}
	return t
}
