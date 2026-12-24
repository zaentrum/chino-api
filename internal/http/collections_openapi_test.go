package http

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.yaml.in/yaml/v2"
)

// The API description names, for each picture route that is not a title's,
// the statuses the route answers: the picture, not modified, none, and the
// catalog manager's failures, a 500 with its status.
func TestLC15TheAPIDescriptionSaysWhatThePictureRoutesAnswer(t *testing.T) {
	var doc struct {
		Paths map[string]struct {
			Get struct {
				Responses map[string]any `yaml:"responses"`
			} `yaml:"get"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapi, &doc); err != nil {
		t.Fatal(err)
	}
	var status atomic.Int64
	manager := newUpstreamOf(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) })
	is := newIssuer(t)
	h := collectionsRouter(t, is, nil, "http://katalog-api.invalid", manager.URL)
	person := bearerWith(t, is, "person-1", nil)
	for _, path := range []string{"/v1/collections/{id}/poster", "/v1/collections/{id}/backdrop", "/v1/people/{id}/profile"} {
		for _, s := range []int{200, 304, 404, 500, 502} {
			status.Store(int64(s))
			w := do(h, "GET", "/api"+strings.Replace(path, "{id}", "c-1", 1), person.Clone())
			if w.Code != s {
				t.Errorf("%s: %d %q, want %d", path, w.Code, w.Body, s)
			}
			if doc.Paths[path].Get.Responses[strconv.Itoa(s)] == nil {
				t.Errorf("openapi.yaml: %s answers %d and does not say so", path, s)
			}
		}
	}
}
