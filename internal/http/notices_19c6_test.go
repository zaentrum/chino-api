package http

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

// noticesWithAPage is portal-api's answer with a notice that opens a page of
// its addon's own (19.C6), beside one that opens none.
const noticesWithAPage = `{"notices":[
	{"id":"0f0e0d0c-0b0a-4000-8000-000000000003","addon":"requests","addonTitle":"requests","addonIcon":"inbox",
	 "title":"Ready to ask for","body":"It is not in the library yet.","link":"","itemId":"",
	 "open":{"key":"title","with":{"kind":"movie","id":"4711"}},"createdAt":"2026-12-07T07:58:00Z","readAt":null},
	{"id":"0f0e0d0c-0b0a-4000-8000-000000000002","addon":"example","addonTitle":"Example","addonIcon":"puzzle",
	 "title":"Hello","body":"Plain text.","link":"","itemId":"","open":null,"createdAt":"2026-10-04T07:58:00Z","readAt":null}
],"unread":2}`

// 19.C6: chino-api's copy of the notifications passes on the page a notice
// opens, as portal-api serves it — its key and its values — so an app can
// look it up among the server's contributions and open it; a notice that
// opens none, or whose portal-api names none at all, is served open null.
func TestRC19C6TheNoticesPassOnThePageANoticeOpens(t *testing.T) {
	is := newIssuer(t)
	fp := newNoticePortal(t)
	fp.answer("GET /api/portal/me/notices", http.StatusOK, noticesWithAPage)
	h := accountRouter(t, is, fp.URL, "", nil)
	mia := is.tokenWith(t, "user-mia", "chino", realm("zaentrum-user"))

	w := do(h, http.MethodGet, "/api/v1/notices", http.Header{"Authorization": {"Bearer " + mia}})
	var got struct {
		Notices   []map[string]json.RawMessage `json:"notices"`
		Available bool                         `json:"available"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || !got.Available || len(got.Notices) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if open := string(got.Notices[0]["open"]); open != `{"key":"title","with":{"id":"4711","kind":"movie"}}` {
		t.Errorf("the page: %s", open)
	}
	if string(got.Notices[0]["addon"]) != `"requests"` || string(got.Notices[0]["link"]) != `""` {
		t.Errorf("the notice that opens it: %s", w.Body)
	}
	if open, ok := got.Notices[1]["open"]; !ok || string(open) != `null` {
		t.Errorf("none: %q, %v", open, ok)
	}

	// A portal-api that names no page at all, as one before 19.C6.
	fp.answer("GET /api/portal/me/notices", http.StatusOK, miasNotices)
	w = do(h, http.MethodGet, "/api/v1/notices", http.Header{"Authorization": {"Bearer " + mia}})
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.Available || len(got.Notices) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for i, n := range got.Notices {
		if open, ok := n["open"]; !ok || string(open) != `null` {
			t.Errorf("notice %d of a portal-api before: open %q, %v", i, open, ok)
		}
	}
}

// 19.C6: openapi.yaml documents a notice's open: nullable, its key and its
// values.
func TestRC19C6OpenAPIDocumentsTheNoticesPage(t *testing.T) {
	notice := yamlBlock(string(openapi), "    Notice:")
	props := yamlBlock(notice, "      properties:")
	if !slices.Contains(properties(props, 8), "open") {
		t.Fatalf("Notice in openapi.yaml has no open: %s", props)
	}
	open := yamlBlock(props, "        open:")
	if got := properties(yamlBlock(open, "          properties:"), 12); !slices.Equal(got, []string{"key", "with"}) {
		t.Errorf("open in openapi.yaml has %v", got)
	}
	if !slices.Contains(properties(open, 10), "nullable") {
		t.Error("open in openapi.yaml is not nullable")
	}
}
