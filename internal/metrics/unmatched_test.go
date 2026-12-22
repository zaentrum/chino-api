package metrics

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
)

// routeLabels are the route labels of the request counter.
func routeLabels(t *testing.T) []string {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != "chino_api_http_requests_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "route" && !slices.Contains(out, l.GetValue()) {
					out = append(out, l.GetValue())
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// A request no route matches is counted under one label, whatever its path,
// which the caller chooses, or its method: under a mounted router too, and
// with a path that is not UTF-8, which is no label's value.
func TestRequestsNoRouteMatchesShareOneLabel(t *testing.T) {
	HTTPRequests.Reset()
	mux := chi.NewRouter()
	mux.Use(Middleware)
	mux.Route("/api", func(r chi.Router) {
		r.Get("/items/{id}", func(http.ResponseWriter, *http.Request) {})
	})

	for _, c := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/api/items/1", 200},
		{"GET", "/one", 404},
		{"GET", "/two", 404},
		{"GET", "/api/three", 404},
		{"GET", "/api/items/1/four", 404},
		{"GET", "/%ff%fe", 404},
		{"GET", "/api/%ff", 404},
		{"POST", "/api/items/1", 405},
		{"BREW", "/api/items/1", 405},
		{"BREW", "/five", 405},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader("")))
		if w.Code != c.status {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, w.Code, c.status)
		}
	}

	if got, want := routeLabels(t), []string{"/api/items/{id}", "unmatched"}; !slices.Equal(got, want) {
		t.Errorf("route labels %q, want %q", got, want)
	}
}
