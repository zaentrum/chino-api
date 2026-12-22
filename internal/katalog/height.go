package katalog

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/zaentrum/chino-api/internal/auth"
)

// The highest quality of a person's on the play requests proxied to
// chino-stream: max_height, the right's own name. chino-stream then serves
// them no rendition that is taller.

// playQuery is the query r goes to chino-stream with: the client's without any
// max_height of its own, the rest of it as it came, and before it the
// person's highest quality as their bearer or their pass says it
// (auth.RightsFromContext), where they have one. It stands first so that
// nothing a client writes after it can cut it off (a "#").
func playQuery(r *http.Request) string {
	var parts []string
	if h := auth.RightsFromContext(r.Context()).MaxHeight; h != nil {
		parts = append(parts, auth.MaxHeightClaim+"="+strconv.Itoa(*h))
	}
	if r.URL.RawQuery != "" {
		for _, kv := range strings.Split(r.URL.RawQuery, "&") {
			name, _, _ := strings.Cut(kv, "=")
			if u, err := url.QueryUnescape(name); err == nil {
				name = u
			}
			if name != auth.MaxHeightClaim {
				parts = append(parts, kv)
			}
		}
	}
	return strings.Join(parts, "&")
}
