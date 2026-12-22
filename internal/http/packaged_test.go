package http

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// With 50,000 packaged titles a limited person's second call of the packaged
// ids asks the catalog nothing, and the long list leaves another person's
// kept answer of one title in place.
func TestALimitedPersonsPackagedIdsAreAskedOnce(t *testing.T) {
	is := newIssuer(t)
	ids := make([]string, 50000)
	for i := range ids {
		ids[i] = fmt.Sprintf("t-%d", i)
	}
	packaged, err := json.Marshal(map[string]any{"ids": ids})
	if err != nil {
		t.Fatal(err)
	}
	// Every second title is the person's.
	kat := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Katalog-Held-To", "libraries")
		out := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if id != "" && strings.IndexByte("02468", id[len(id)-1]) >= 0 {
				out = append(out, id)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
	})
	stream := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/play/packaged-ids" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(packaged)
			return
		}
		_, _ = io.WriteString(w, "media")
	})
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: kat.URL, StreamBaseURL: stream.URL, ArtworkBaseURL: "http://katalog-manager.invalid",
		StreamSigningKey: signingKey}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	kid := limitedTo(t, is, "kid-1", []string{"kids"})
	guest := limitedTo(t, is, "guest-1", []string{"guests"})
	get := func(path string, header http.Header) (string, int) {
		t.Helper()
		w := do(h, "GET", path, header)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String(), len(kat.take())
	}

	get("/api/v1/items/t-2/play/info", guest)
	first, asked := get("/api/v1/play/packaged-ids", kid)
	var got struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal([]byte(first), &got); err != nil || len(got.IDs) != 25000 || got.IDs[0] != "t-0" {
		t.Fatalf("the first call: %d ids, %v", len(got.IDs), err)
	}
	if asked != 250 {
		t.Errorf("the first call asked the catalog %d times, want 250", asked)
	}
	second, asked := get("/api/v1/play/packaged-ids", kid)
	if second != first || asked != 0 {
		t.Errorf("the second call asked the catalog %d times, want none; the same answer: %v", asked, second == first)
	}
	if _, asked := get("/api/v1/items/t-2/play/info", guest); asked != 0 {
		t.Errorf("another person's kept answer was pushed out: asked %d times", asked)
	}
}
