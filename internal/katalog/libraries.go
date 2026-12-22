package katalog

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// A person limited to some of the catalog's libraries (auth.Limits) is served
// the titles of these alone. katalog-api decides which they are, as it does
// for the rating cap: on every request the client makes for the person
// (newRequest) and through /api/v1/visible.
//
// A katalog-api from before the libraries takes no notice of the parameter,
// and would answer with every library. One that holds an answer to them says
// so in the header heldToHeader, and an answer to a request that names
// libraries is taken only with it: behind an older katalog-api a limited
// person is served nothing, never everything.

// librariesParam is the parameter of katalog-api's that names the libraries
// of the request's person.
const librariesParam = "libraries"

// heldToHeader is the header of an answer katalog-api held to the libraries
// of its request, heldToLibraries its value.
const (
	heldToHeader    = "X-Katalog-Held-To"
	heldToLibraries = "libraries"
)

// errNotHeld is an answer of katalog-api's to a request that names libraries
// which does not say it was held to them: a failure of the catalog's.
var errNotHeld = errors.New("the answer does not say it was held to the person's libraries: " +
	"this katalog-api is from before the libraries, and nothing of it is served to a person limited to some")

// heldTransport sends requests to katalog-api, and takes an answer below 300
// to one that names libraries, or its 404, only when it says it was held to
// them (errNotHeld): the 404 of one that holds nothing to them would tell the
// ids of no title from those of another library.
type heldTransport struct{}

func (heldTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || !req.URL.Query().Has(librariesParam) || resp.Header.Get(heldToHeader) == heldToLibraries ||
		resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode != http.StatusNotFound {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, errNotHeld
}

// withoutLibraries is a raw query without its libraries parameters, the rest
// of it as it was: a client's own list is never passed on to a service that
// may take it for the person's.
func withoutLibraries(raw string) string {
	parts := strings.Split(raw, "&")
	kept := parts[:0]
	for _, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		if plain, err := url.QueryUnescape(name); err == nil {
			name = plain
		}
		if name != librariesParam {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "&")
}

// variesByCaller says that the Vary of h holds Authorization already, or "*",
// which is every header: what an upstream says itself is not said twice.
func variesByCaller(h http.Header) bool {
	for _, v := range h.Values("Vary") {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name == "*" || strings.EqualFold(name, "Authorization") {
				return true
			}
		}
	}
	return false
}

// privateCaching is v, a Cache-Control of an upstream's answer about one
// title, for the caller alone: a cache shared by several people may not keep
// it, as it is not served to a person whose cap or libraries leave the title
// out.
func privateCaching(v string) string {
	parts := strings.Split(v, ",")
	for i, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), "public") {
			parts[i] = strings.Replace(part, strings.TrimSpace(part), "private", 1)
		}
	}
	return strings.Join(parts, ",")
}
