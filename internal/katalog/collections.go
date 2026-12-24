package katalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// The collections of the catalog (L.C15): katalog-api's, which answers each
// for the person who asks (L.C14). What they see of a collection is decided
// there, from the bearer and the limits every catalog request carries
// (newRequest): a collection they may not see two titles of is as one there is
// not, and a count, a total and a title's place are those of what they may
// see. chino-api passes all of it on and adds the addresses of the pictures
// and, to a collection's titles, what a list's titles carry.
//
// A katalog-api from before the collections answers both of its routes 404 and
// knows no include=collections: there is no collection then, and a title is in
// none.

// Collection is one collection of a page of them, as katalog-api sends it.
// PosterURL and BackdropURL are chino-api's: the address of a picture the
// collection has, omitted where it has none.
type Collection struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Count       int    `json:"count"`
	HasPoster   bool   `json:"has_poster"`
	HasBackdrop bool   `json:"has_backdrop"`
	PosterURL   string `json:"poster_url,omitempty"`
	BackdropURL string `json:"backdrop_url,omitempty"`
}

// CollectionList is a page of collections: Total is how many the person is
// given in all, Limit and Offset the page's, as katalog-api answers them.
type CollectionList struct {
	Collections []Collection `json:"collections"`
	Total       int          `json:"total"`
	Limit       int          `json:"limit"`
	Offset      int          `json:"offset"`
}

// CollectionDetail is one collection with its titles in its order. Description
// is omitted when it has none.
type CollectionDetail struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Count       int    `json:"count"`
	HasPoster   bool   `json:"has_poster"`
	HasBackdrop bool   `json:"has_backdrop"`
	PosterURL   string `json:"poster_url,omitempty"`
	BackdropURL string `json:"backdrop_url,omitempty"`
	Items       []Item `json:"items"`
}

// ItemCollection is a collection a title is in, as the title's detail says it:
// how many of its titles the person may see, and the title's place among
// those, 1 for the first.
type ItemCollection struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Count    int    `json:"count"`
	Position int    `json:"position"`
}

// pictureURLs are the addresses of the pictures of the collection id on
// chino-api, "" for one it has not.
func pictureURLs(id string, hasPoster, hasBackdrop bool) (poster, backdrop string) {
	base := "/api/v1/collections/" + url.PathEscape(id)
	if hasPoster {
		poster = base + "/poster"
	}
	if hasBackdrop {
		backdrop = base + "/backdrop"
	}
	return poster, backdrop
}

// The size of a page of collections katalog-api serves when asked for none or
// for more than the most (its pageOf): what an empty page says where
// katalog-api has no collections to say it itself.
const (
	collectionsPage    = 50
	collectionsMostFor = 200
)

// ListCollections is a page of the collections the viewer of ctx is given, by
// name. limit and offset are the client's, 0 for one it did not send:
// katalog-api bounds them. A katalog-api without collections has none.
func (c *Client) ListCollections(ctx context.Context, bearer string, limit, offset int) (*CollectionList, error) {
	q := url.Values{}
	if limit != 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset != 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	var list CollectionList
	found, err := c.getJSON(ctx, bearer, "/api/v1/collections", q, "collections", &list)
	if err != nil {
		return nil, err
	}
	if !found {
		if limit <= 0 || limit > collectionsMostFor {
			limit = collectionsPage
		}
		list = CollectionList{Limit: limit, Offset: max(offset, 0)}
	}
	if list.Collections == nil {
		list.Collections = []Collection{}
	}
	for i := range list.Collections {
		cl := &list.Collections[i]
		cl.PosterURL, cl.BackdropURL = pictureURLs(cl.ID, cl.HasPoster, cl.HasBackdrop)
	}
	return &list, nil
}

// GetCollection is the collection id with its titles, as a list's titles are.
// (nil, nil) for one the viewer of ctx is not given, as for an id of none, for
// an answer that is no collection, and of a katalog-api without collections.
func (c *Client) GetCollection(ctx context.Context, bearer, id string) (*CollectionDetail, error) {
	var raw struct {
		CollectionDetail
		Items []upstreamItem `json:"items"`
	}
	found, err := c.getJSON(ctx, bearer, "/api/v1/collections/"+url.PathEscape(id), nil, "collection", &raw)
	// An answer without an id, {}, is no collection.
	if err != nil || !found || raw.ID == "" {
		return nil, err
	}
	out := raw.CollectionDetail
	out.PosterURL, out.BackdropURL = pictureURLs(out.ID, out.HasPoster, out.HasBackdrop)
	out.Items = make([]Item, 0, len(raw.Items))
	for _, u := range raw.Items {
		out.Items = append(out.Items, u.toItem())
	}
	c.servedKinds(ctx, out.Items...)
	return &out, nil
}

// getJSON reads katalog-api's answer at path with the query q for the viewer
// of ctx into out. found is false for its 404. what names the answer in an
// error.
func (c *Client) getJSON(ctx context.Context, bearer, path string, q url.Values, what string, out any) (found bool, err error) {
	req, err := c.newRequest(ctx, path, q, bearer)
	if err != nil {
		return false, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, fmt.Errorf("katalog %s: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, fmt.Errorf("katalog %s: %d %s", what, resp.StatusCode, string(body))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return false, fmt.Errorf("decode katalog %s: %w", what, err)
	}
	return true, nil
}
