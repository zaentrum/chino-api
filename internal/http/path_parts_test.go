package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// pathParam is a parameter of a route's pattern, with the expression the
// pattern holds it to, if it does.
var pathParam = regexp.MustCompile(`\{([A-Za-z]+)(?::([^{}]*))?\}`)

// wellFormed is a value the route takes for its parameter name.
func wellFormed(name, pattern string) string {
	switch name {
	case "id":
		return "i1"
	case "extraId":
		return testExtra
	case "quality":
		return "high"
	case "rendId":
		if strings.HasPrefix(pattern, "s") {
			return "s0"
		}
		return "v0"
	}
	return "1"
}

// hostileParts are values of a path part, as they stand in the URL, that
// would name something else upstream, or add a query or a fragment to what
// is asked of it, if they were handed on as they came or decoded.
var hostileParts = []string{
	"..%2FOTHER%2Fhigh", "..%2fOTHER", "%2E%2E%2FOTHER", "a%2Fb", "%2F",
	"..", "%2E%2E", "%2e", ".%2E", "a%2Eb",
	"%3F", "1%3Fq=high", "1%23x", "%23",
	"%00", "1%00", "high%00",
	"%252F", "..%252FOTHER", "%252E%252E", "%253F", "%2500",
	"%5C", "..%5COTHER", "1%20", "1%0A", "1%3B", "1%26x",
	// nothing at all, and one character more than an id may have
	"", strings.Repeat("a", 65),
}

// partsOf are the names of pattern's parameters, in their order.
func partsOf(pattern string) []string {
	var out []string
	for _, m := range pathParam.FindAllStringSubmatch(pattern, -1) {
		out = append(out, m[1])
	}
	return out
}

// filled is pattern with each parameter well formed, but the one at index
// bad, which is value.
func filled(pattern string, bad int, value string) string {
	i := -1
	return pathParam.ReplaceAllStringFunc(pattern, func(p string) string {
		if i++; i == bad {
			return value
		}
		m := pathParam.FindStringSubmatch(p)
		return wellFormed(m[1], m[2])
	})
}

// A cast session's play routes are held the same: a hostile part is not sent
// on. The title's id is the session's, byte for byte, so another is refused
// as another title; every other part is 404.
func TestNoPathPartOfACastPlayRouteLeadsElsewhere(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	var parts int
	for _, route := range castRoutesOfATitle(t, h) {
		method, pattern := route[0], route[1]
		if !strings.Contains(pattern, "/play/") {
			continue
		}
		ofItem := strings.HasPrefix(pattern, "/api/v1/cast/items/")
		of := pattern
		if ofItem {
			of = strings.Replace(pattern, "{id}", castFilm, 1)
		}
		cw.up.take()
		if ofItem {
			do(h, method, filled(of, -1, ""), castHeader(session))
			if got := cw.up.take(); len(got) != 1 {
				t.Errorf("%s %s: went upstream %d times, well formed", method, filled(of, -1, ""), len(got))
			}
		}
		// the parts of the route as registered, the item's id among them
		for i, name := range partsOf(pattern) {
			parts++
			for _, value := range hostileParts {
				bad := filled(pattern, i, value)
				if ofItem && name != "id" {
					bad = filled(of, i-1, value)
				}
				w := do(h, method, bad, castHeader(session))
				if w.Code != http.StatusNotFound && (name != "id" || w.Code != http.StatusForbidden) {
					t.Errorf("%s %s: %d %q", method, bad, w.Code, w.Body)
				}
				if got := cw.up.take(); len(got) != 0 {
					t.Errorf("%s %s: went upstream: %v", method, bad, got)
				}
			}
		}
	}
	if parts < 40 {
		t.Errorf("%d parts of cast play routes", parts)
	}
}

// TestNoPathPartOfAPlayRouteLeadsElsewhere puts each hostile value in each
// free part of each route of the media group, the subtitle and font routes
// among them: 404, and nothing is asked of chino-stream, katalog-manager or
// katalog-api.
func TestNoPathPartOfAPlayRouteLeadsElsewhere(t *testing.T) {
	up := newFake(t, nil)
	h, err := NewRouter(config.Config{
		OIDCIssuer:       "http://127.0.0.1:1/realms/none",
		OIDCAudience:     "chino-web",
		OIDCEnabled:      true,
		KatalogBaseURL:   up.URL,
		ArtworkBaseURL:   up.URL,
		StreamBaseURL:    up.URL,
		StreamSigningKey: signingKey,
	}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	query := "?stream=" + streamToken(t)

	routes := mediaRoutes(t, h)
	var subtitles, fonts, parts int
	for _, route := range routes {
		method, pattern := route[0], route[1]
		path := func(bad int, value string) string { return filled(pattern, bad, value) }
		// Well formed, the route goes upstream, so a 404 below is the
		// part's doing.
		before := len(up.requests())
		do(h, method, path(-1, "")+query, nil)
		if len(up.requests()) != before+1 {
			t.Errorf("%s %s: %d upstream requests, well formed", method, path(-1, ""), len(up.requests())-before)
		}
		for i := range partsOf(pattern) {
			parts++
			for _, value := range hostileParts {
				before := len(up.requests())
				w := do(h, method, path(i, value)+query, nil)
				if w.Code != http.StatusNotFound {
					t.Errorf("%s %s: %d, want 404", method, path(i, value), w.Code)
				}
				for _, r := range up.requests()[before:] {
					t.Errorf("%s %s: went upstream as %s", method, path(i, value), r.URL.EscapedPath()+"?"+r.URL.RawQuery)
				}
			}
		}
		if strings.HasPrefix(pattern, "/api/v1/play/subs/") {
			subtitles++
		}
		if strings.HasPrefix(pattern, "/api/v1/play/fonts/") {
			fonts++
		}
	}
	// The walk found what it is to walk.
	if len(routes) < 40 || subtitles != 3 || fonts != len(fontExtensions) || parts < 80 {
		t.Errorf("%d routes, %d of subtitles, %d of fonts, %d parts", len(routes), subtitles, fonts, parts)
	}
}

// On a signed-in route "." and ".." are no id: a path made with one would
// name something else upstream. 404, after the sign-in check, and nothing is
// asked.
func TestADotIsNoIDOnASignedInRoute(t *testing.T) {
	up := newFake(t, nil)
	is := newIssuer(t)
	h, err := NewRouter(config.Config{
		OIDCIssuer:        is.URL,
		OIDCAudience:      "chino",
		OIDCEnabled:       true,
		KatalogBaseURL:    up.URL,
		ArtworkBaseURL:    up.URL,
		StreamBaseURL:     up.URL,
		KatalogManagerURL: up.URL,
		PortalBaseURL:     up.URL,
		StreamSigningKey:  signingKey,
	}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	media := map[string]bool{}
	for _, route := range mediaRoutes(t, h) {
		media[route[1]] = true
	}
	person := bearerWith(t, is, "person-1", nil)
	var routes int
	err = chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.Contains(route, "{id}") || strings.HasPrefix(route, "/api/v1/cast/") || media[route] || method == http.MethodOptions {
			return nil
		}
		routes++
		for _, id := range []string{".", ".."} {
			path := strings.Replace(route, "{id}", id, 1)
			before := len(up.requests())
			if w := do(h, method, path, person); w.Code != http.StatusNotFound {
				t.Errorf("%s %s: %d %q, want 404", method, path, w.Code, w.Body)
			}
			if w := do(h, method, path, nil); w.Code != http.StatusUnauthorized {
				t.Errorf("%s %s without a sign-in: %d, want 401", method, path, w.Code)
			}
			for _, r := range up.requests()[before:] {
				t.Errorf("%s %s: went upstream as %s", method, path, r.URL.EscapedPath())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if routes < 15 {
		t.Errorf("%d signed-in routes with an id", routes)
	}
}

// Every free part of a media route has a form: the route's own pattern, or
// one of pathForms.
func TestEveryPathPartOfAPlayRouteHasAForm(t *testing.T) {
	for _, route := range mediaRoutes(t, router(t, "http://katalog-api.invalid", "http://katalog-manager.invalid", true)) {
		for _, m := range pathParam.FindAllStringSubmatch(route[1], -1) {
			if name, expr := m[1], m[2]; expr == "" && pathForms[name] == nil {
				t.Errorf("%s %s: {%s} is handed on as it comes", route[0], route[1], name)
			}
		}
	}
}

// The qualities of a title's routes are those chino-stream serves under
// them; an extra's are the transcoded ladder's alone.
func TestTheQualitiesOfATitleAndOfAnExtra(t *testing.T) {
	stream := newFake(t, nil)
	h := streamRouter(t, stream.URL)
	query := "?stream=" + streamToken(t)
	asked := func(path string) bool {
		before := len(stream.requests())
		do(h, "GET", path+query, nil)
		return len(stream.requests()) != before
	}
	ladder := []string{"high", "medium", "low"}
	copies := []string{"copy", "video", "audiocopy0", "audiocopy12", "surround0", "surround3"}
	none := []string{"highx", "xlow", "High", "original", "audiocopy", "surround", "audiocopyx", "v0", "s0", "packaged-ids"}
	for _, q := range slices.Concat(ladder, copies, none) {
		served := !slices.Contains(none, q)
		if got := asked("/api/v1/items/i1/play/" + q + "/index.m3u8"); got != served {
			t.Errorf("a title's %s: asked chino-stream %t", q, got)
		}
		served = slices.Contains(ladder, q)
		if got := asked("/api/v1/items/i1/extras/" + testExtra + "/play/" + q + "/index.m3u8"); got != served {
			t.Errorf("an extra's %s: asked chino-stream %t", q, got)
		}
	}
}

// What follows are chino-stream's playlists, as its test packages hold them
// and its handlers write them; {q} is the query it writes onto each address.

// packagedMaster is the master of its package with subtitles and two audio
// groups.
const packagedMaster = `#EXTM3U
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-MEDIA:TYPE=AUDIO,URI="a0/playlist.m3u8{q}",GROUP-ID="audio",LANGUAGE="en",NAME="English",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2"
#EXT-X-MEDIA:TYPE=AUDIO,URI="a1/playlist.m3u8{q}",GROUP-ID="audio",LANGUAGE="de",NAME="German",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2"
#EXT-X-MEDIA:TYPE=AUDIO,URI="a2/playlist.m3u8{q}",GROUP-ID="audio-surround",LANGUAGE="en",NAME="English 5.1",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="6"
#EXT-X-MEDIA:TYPE=SUBTITLES,URI="s0/playlist.m3u8{q}",GROUP-ID="subs",LANGUAGE="en",NAME="English",DEFAULT=NO,AUTOSELECT=YES
#EXT-X-MEDIA:TYPE=SUBTITLES,URI="s12/playlist.m3u8{q}",GROUP-ID="subs",LANGUAGE="de",NAME="German",DEFAULT=NO,AUTOSELECT=YES
#EXT-X-STREAM-INF:BANDWIDTH=7436924,CODECS="hvc1.1.6.L120.90,mp4a.40.2",RESOLUTION=1920x1080,AUDIO="audio",SUBTITLES="subs"
v0/playlist.m3u8{q}
#EXT-X-STREAM-INF:BANDWIDTH=1505267,CODECS="avc1.64001f,mp4a.40.2",RESOLUTION=1280x720,AUDIO="audio",SUBTITLES="subs"
v1/playlist.m3u8{q}
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=105666,CODECS="hvc1.1.6.L120.90",RESOLUTION=1920x1080,URI="v0/iframes.m3u8{q}"
`

// packagedPlaylist is a video or audio rendition's, and its I-frames'.
const packagedPlaylist = `#EXTM3U
#EXT-X-TARGETDURATION:7
#EXT-X-MAP:URI="init.mp4{q}"
#EXTINF:6.006,
#EXT-X-BYTERANGE:68776@84
seg-00001.m4s{q}
#EXTINF:2.127,
seg-00002.m4s{q}
#EXT-X-ENDLIST
`

// subtitlePlaylist is a subtitle rendition's.
const subtitlePlaylist = `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXTINF:6.000,
seg-00001.vtt{q}
#EXT-X-ENDLIST
`

// ladderPlaylist is one of a rendition made or copied on the fly: a ladder
// rung, an audio track, the copy, the copied video, a copied or converted
// audio track.
const ladderPlaylist = `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXT-X-MAP:URI="init.mp4{q}"
#EXTINF:6.000,
0.m4s{q}
#EXTINF:2.500,
137.m4s{q}
#EXT-X-ENDLIST
`

// transcodeMaster is an on-the-fly master of the ladder at rung, with a
// package's 5.1 companion beside its audio tracks.
func transcodeMaster(rung string) string {
	return `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English 5.1",URI="a1/playlist.m3u8{q}"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",URI="audio/0/index.m3u8{q}"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="German",URI="audio/11/index.m3u8{q}"
#EXT-X-STREAM-INF:BANDWIDTH=8000000,AUDIO="audio"
` + rung + `/index.m3u8{q}
`
}

// passthroughMaster is the master of the muxed stream copy.
const passthroughMaster = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=8000000
copy/index.m3u8{q}
`

// streamCopyMaster is the master of the stream copy of an original: its
// video, and each audio track copied or converted.
const streamCopyMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",URI="audiocopy0/index.m3u8{q}"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="surround",NAME="English 5.1",URI="surround0/index.m3u8{q}"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="German",URI="audiocopy12/index.m3u8{q}"
#EXT-X-STREAM-INF:BANDWIDTH=8000000,AUDIO="audio"
video/index.m3u8{q}
#EXT-X-STREAM-INF:BANDWIDTH=8000000,AUDIO="surround"
video/index.m3u8{q}
`

// trickplayCues is a package's trickplay file.
const trickplayCues = `WEBVTT

00:00:00.000 --> 00:00:10.000
sprite-0001.jpg#xywh=0,0,320,180

00:16:40.000 --> 00:16:50.000
sprite-0012.jpg#xywh=320,0,320,180
`

// uriAttr and jpgCue find the addresses a playlist names in a tag, and the
// sheets a trickplay file names.
var (
	uriAttr = regexp.MustCompile(`URI="([^"]+)"`)
	jpgCue  = regexp.MustCompile(`(?m)^([^ #\n]+\.jpg)`)
)

// Every address a master of chino-stream's names, and every one its
// playlists name, passes: a player that follows them from the master is
// answered by chino-stream under the same path.
func TestEveryAddressOfAMasterPasses(t *testing.T) {
	const title = "1adde700-0000-4000-8000-000000000001"
	masters := []struct {
		name, path, body string
		extra            bool
	}{
		{name: "packaged", body: packagedMaster},
		{name: "ladder high", body: transcodeMaster("high")},
		{name: "ladder medium", body: transcodeMaster("medium")},
		{name: "ladder low", body: transcodeMaster("low")},
		{name: "passthrough", body: passthroughMaster},
		{name: "stream copy", body: streamCopyMaster},
		{name: "an extra, packaged", body: packagedMaster, extra: true},
		{name: "an extra, ladder", body: transcodeMaster("medium"), extra: true},
	}
	for _, m := range masters {
		t.Run(m.name, func(t *testing.T) {
			base := "/items/" + title + "/play/"
			upBase := "/api/play/" + title + "/"
			if m.extra {
				base = "/items/" + title + "/extras/" + testExtra + "/play/"
				upBase = "/api/play/" + title + "/extras/" + testExtra + "/"
			}
			var mu sync.Mutex
			var asked []string
			stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				asked = append(asked, r.URL.Path)
				mu.Unlock()
				rest := strings.TrimPrefix(r.URL.Path, upBase)
				body := "bytes"
				switch {
				case rest == "master.m3u8":
					body = m.body
				case rest == "trickplay/thumbnails.vtt":
					body = trickplayCues
				case strings.HasSuffix(rest, "/iframes.m3u8"):
					body = packagedPlaylist
				case strings.HasSuffix(rest, "/playlist.m3u8") && strings.HasPrefix(rest, "s"):
					body = subtitlePlaylist
				case strings.HasSuffix(rest, "/playlist.m3u8"):
					body = packagedPlaylist
				case strings.HasSuffix(rest, "/index.m3u8"):
					body = ladderPlaylist
				}
				_, _ = io.WriteString(w, strings.ReplaceAll(body, "{q}", "?"+r.URL.RawQuery))
			}))
			t.Cleanup(stream.Close)
			h := streamRouter(t, stream.URL)

			start := "/api/v1" + base + "master.m3u8?stream=" + streamToken(t) + "&caps=avc:1080,hvc:2160,aac&q=high"
			queue := []string{start}
			if !m.extra {
				// A package's trickplay file is beside the master, not in it.
				queue = append(queue, "/api/v1"+base+"trickplay/thumbnails.vtt?stream="+streamToken(t))
			}
			seen := map[string]bool{}
			for len(queue) > 0 {
				at := queue[0]
				queue = queue[1:]
				u, err := url.Parse(at)
				if err != nil {
					t.Fatal(err)
				}
				if seen[u.Path] {
					continue
				}
				seen[u.Path] = true
				mu.Lock()
				before := len(asked)
				mu.Unlock()
				w := do(h, "GET", at, nil)
				want := upBase + strings.TrimPrefix(u.Path, "/api/v1"+base)
				mu.Lock()
				got := slices.Clone(asked[before:])
				mu.Unlock()
				if w.Code != http.StatusOK || !slices.Equal(got, []string{want}) {
					t.Errorf("%s: %d, asked chino-stream %q, want %q", u.Path, w.Code, got, want)
					continue
				}
				var named []string
				switch {
				case strings.HasSuffix(u.Path, ".m3u8"):
					for _, line := range strings.Split(w.Body.String(), "\n") {
						if a := uriAttr.FindStringSubmatch(line); a != nil {
							named = append(named, a[1])
						} else if line != "" && !strings.HasPrefix(line, "#") {
							named = append(named, line)
						}
					}
				case strings.HasSuffix(u.Path, "thumbnails.vtt"):
					for _, c := range jpgCue.FindAllStringSubmatch(w.Body.String(), -1) {
						// the sheets' cues carry no query: the player's token
						named = append(named, c[1]+"?"+u.RawQuery)
					}
				}
				for _, n := range named {
					ref, err := url.Parse(n)
					if err != nil {
						t.Fatal(err)
					}
					queue = append(queue, u.ResolveReference(ref).String())
				}
			}
			// Each playlist the master names was opened, and what it names.
			if len(seen) < 4 {
				t.Errorf("walked %d addresses", len(seen))
			}
		})
	}
}
