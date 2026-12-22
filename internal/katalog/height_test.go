package katalog

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zaentrum/chino-api/internal/auth"
)

// P.C6: a cast session's requests go to chino-stream with its sender's highest
// quality as any person's do; a request for another upstream goes on as it
// came.
func TestPC6ACastCarriesTheSendersHighestQualityToChinoStreamAlone(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RawQuery
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	kc := New(srv.URL)
	kc.StreamBaseURL, kc.ArtworkBaseURL = srv.URL, srv.URL

	ctx := auth.WithCast(t.Context(), "sender-1", auth.RightsOfMarks(";max_height=720"))
	for path, want := range map[string]string{
		"/api/play/i1/master.m3u8":       "max_height=720&caps=avc",
		"/api/artwork/person/p1/profile": "caps=avc&max_height=2160",
		"/api/v1/items/i1":               "caps=avc&max_height=2160",
	} {
		r := httptest.NewRequest(http.MethodGet, "/x?caps=avc&max_height=2160", nil).WithContext(ctx)
		kc.ProxyStream(httptest.NewRecorder(), r, path, "")
		if asked != want {
			t.Errorf("%s: asked ?%s, want ?%s", path, asked, want)
		}
	}
}
