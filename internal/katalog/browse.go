package katalog

import (
	"context"
	"net/url"
)

// Page is one page of a list, and how many titles the whole list holds with
// the same filters.
type Page struct {
	Items []Item
	Total int
}

// ListPage is one page of katalog-api's list of kind (movies, series,
// episodes, albums), with its total. extra are the browse filters; a name may
// hold several values (genre).
func (c *Client) ListPage(ctx context.Context, bearer, kind, q string, limit, offset int, extra url.Values) (Page, error) {
	raw, err := c.listPage(ctx, bearer, "/api/v1/"+kind, q, limit, offset, extra)
	if err != nil {
		return Page{}, err
	}
	out := Page{Items: make([]Item, 0, len(raw.Items)), Total: raw.Total}
	for _, u := range raw.Items {
		out.Items = append(out.Items, u.toItem())
	}
	return out, nil
}
