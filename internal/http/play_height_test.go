package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// P.C6: chino-api puts max_height on every play request it proxies to
// chino-stream for a person with the right, as their bearer or their pass
// says it, and takes out one a client sent.

// queriesAsked is a chino-stream that keeps the query of each request.
func queriesAsked(t *testing.T) (url string, last func() string) {
	t.Helper()
	var (
		mu    sync.Mutex
		query string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		query = r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return query
	}
}

// playRoutes are routes of every kind that goes to chino-stream, of a title,
// of an extra of its, and the others.
var playRoutes = func() [][2]string {
	const title = "/api/v1/items/5ab5ab00-0000-4000-8000-000000000001"
	const extra = title + "/extras/7a11e700-0000-4000-8000-000000000009/play/"
	routes := [][2]string{{"POST", title + "/play/prewarm"}}
	for _, leaf := range []string{"info", "master.m3u8", "high/index.m3u8", "high/init.mp4", "high/3.m4s",
		"copy/index.m3u8", "video/0.m4s", "audio/0/init.mp4", "v0/playlist.m3u8", "v0/iframes.m3u8", "v0/init.mp4",
		"v0/seg-00001.m4s", "s0/seg-00001.vtt", "trickplay/thumbnails.vtt", "trickplay/sprite-1.jpg", "subtitles/0.vtt"} {
		routes = append(routes, [2]string{"GET", title + "/play/" + leaf})
	}
	for _, leaf := range []string{"info", "master.m3u8", "v0/seg-00001.m4s", "high/index.m3u8", "audio/0/init.mp4"} {
		routes = append(routes, [2]string{"GET", extra + leaf})
	}
	for _, path := range []string{"subs/1.vtt", "subs/1.ass", "subs/1.sub", "fonts/1.ttf"} {
		routes = append(routes, [2]string{"GET", "/api/v1/play/" + path})
	}
	return routes
}()

func TestPC6EveryProxiedPlayRequestCarriesThePersonsHighestQuality(t *testing.T) {
	is := newIssuer(t)
	upstream, asked := queriesAsked(t)
	h, err := NewRouter(config.Config{
		OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: "http://katalog-api.invalid", ArtworkBaseURL: "http://katalog-manager.invalid",
		StreamBaseURL: upstream, StreamSigningKey: signingKey,
	}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	bearer := func(claims map[string]any) http.Header {
		return http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", claims)}}
	}
	_, limitedPass := passUser(t, h, bearer(map[string]any{"max_height": 720}))
	_, freePass := passUser(t, h, bearer(nil))
	// what a client writes of its own, spelt every way, an escape chino-stream
	// cannot decode either left as it came
	const own = "max_height=2160&caps=avc&max%5Fheight=2160&max_height&q=v0"

	for name, c := range map[string]struct {
		header      http.Header
		query, want string
	}{
		"a bearer with the right":          {bearer(map[string]any{"max_height": 1080}), own, "max_height=1080&caps=avc&q=v0"},
		"a bearer with the right, nothing": {bearer(map[string]any{"max_height": 480}), "", "max_height=480"},
		"a claim gone wrong":               {bearer(map[string]any{"max_height": "2160"}), "caps=avc", "max_height=480&caps=avc"},
		"a bearer without it":              {bearer(nil), own, "caps=avc&q=v0"},
		"a pass with the mark":             {nil, "stream=" + limitedPass + "&" + own, "max_height=720&stream=" + limitedPass + "&caps=avc&q=v0"},
		"a pass without it":                {nil, "stream=" + freePass + "&caps=avc", "stream=" + freePass + "&caps=avc"},
		"a pass without it, naming one":    {nil, "stream=" + freePass + "&max_height=480", "stream=" + freePass},
		"a fragment cannot cut it off":     {bearer(map[string]any{"max_height": 720}), "caps=avc#&b=1", "max_height=720&caps=avc"},
	} {
		for _, route := range playRoutes {
			url := route[1]
			if c.query != "" {
				url += "?" + c.query
			}
			w := do(h, route[0], url, c.header)
			if w.Code != http.StatusOK {
				t.Fatalf("%s, %s %s: %d %q", name, route[0], route[1], w.Code, w.Body)
			}
			if got := asked(); got != c.want {
				t.Errorf("%s, %s %s: chino-stream was asked ?%s, want ?%s", name, route[0], route[1], got, c.want)
			}
		}
	}
}

// Without OIDC there are no rights: the query goes on as it came, but for a
// client's own max_height, which is no one's right.
func TestPC6AClientNamesNoHighestQualityOfItsOwn(t *testing.T) {
	upstream, asked := queriesAsked(t)
	h, err := NewRouter(config.Config{KatalogBaseURL: "http://katalog-api.invalid",
		StreamBaseURL: upstream, StreamSigningKey: signingKey}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	w := do(h, "GET", "/api/v1/items/i1/play/master.m3u8?caps=avc&max_height=480&x=1;max_height=2160", nil)
	if got := asked(); w.Code != http.StatusOK || got != "caps=avc&x=1;max_height=2160" {
		t.Errorf("%d %q, chino-stream was asked ?%s", w.Code, w.Body, got)
	}
}
