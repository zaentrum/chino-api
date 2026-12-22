package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// Change 16.C24: a failure that is a case of its own answers a code
// (ADR-0023, part 4). Each keeps the line it had as its detail, or says the
// case in one, and none has a message.

// Against Postgres (CHINO_API_TEST_DATABASE_URL): a list's name that is
// taken, creating and renaming, and the list too many.
func Test16C24AListRefusedHasACode(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	header := bearerWith(t, is, "viewer-1", nil)
	create := func(name string) (int, string) {
		w := send(h, http.MethodPost, "/api/v1/me/watchlists", header, `{"name":"`+name+`"}`)
		return w.Code, w.Body.String()
	}
	code, body := create("Sunday nights")
	if code != http.StatusCreated {
		t.Fatalf("created: %d %s", code, body)
	}
	taken := `{"error":"list_name_taken","values":{"name":"Sunday nights"},"detail":"name exists"}` + "\n"
	// The name as it is kept, trimmed.
	if code, body := create("  Sunday nights "); code != http.StatusConflict || body != taken {
		t.Errorf("a taken name: %d %q, want 409 %q", code, body, taken)
	}

	code, body = create("Later")
	if code != http.StatusCreated {
		t.Fatalf("created: %d %s", code, body)
	}
	other, err := st.ListWatchlists(context.Background(), "viewer-1")
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for _, l := range other {
		if l.Name == "Later" {
			id = l.ID
		}
	}
	w := send(h, http.MethodPatch, "/api/v1/me/watchlists/"+id, header, `{"name":"Sunday nights"}`)
	if w.Code != http.StatusConflict || w.Body.String() != taken || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("renamed to a taken name: %d %q %q, want 409 %q", w.Code, w.Header().Get("Content-Type"), w.Body, taken)
	}

	for n := len(other); n < 50; n++ {
		if _, err := st.CreateWatchlist(context.Background(), "viewer-1", fmt.Sprintf("list %d", n)); err != nil {
			t.Fatalf("list %d: %v", n, err)
		}
	}
	limit := `{"error":"list_limit","values":{"limit":50},"detail":"too many lists"}` + "\n"
	if code, body := create("one more"); code != http.StatusConflict || body != limit {
		t.Errorf("a list too many: %d %q, want 409 %q", code, body, limit)
	}
}

// A report to a server that files none.
func Test16C24ReportingSwitchedOffHasACode(t *testing.T) {
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	w := send(h, http.MethodPost, "/api/v1/feedback", bearerWith(t, is, "viewer-1", nil), ``)
	want := `{"error":"feedback_off","detail":"feedback not configured"}` + "\n"
	if w.Code != http.StatusServiceUnavailable || w.Body.String() != want || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("%d %q %q, want 503 %q", w.Code, w.Header().Get("Content-Type"), w.Body, want)
	}
}

// A server that deletes no account says so with the code alone, to the
// person and to portal-api.
func Test16C24AccountDeletionUnavailableHasNoMessage(t *testing.T) {
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := accountRouter(t, is, fp.URL, "", nil)
	want := `{"error":"account_deletion_unavailable","detail":"accounts are not deleted from the apps on this server"}` + "\n"
	kid := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", realm("zaentrum-user"))}}
	if w := do(h, http.MethodDelete, "/api/v1/me", kid); w.Code != http.StatusNotImplemented || w.Body.String() != want {
		t.Errorf("the person: %d %q, want 501 %q", w.Code, w.Body, want)
	}
	admin := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "parent-1", "chino", realm("zaentrum-admin"))}}
	h, err := NewRouter(config.Config{OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		AdminRole: "zaentrum-admin", KatalogBaseURL: "http://katalog-api.invalid", StreamSigningKey: signingKey,
		PortalBaseURL: fp.URL}, nil, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	if w := do(h, http.MethodDelete, "/api/v1/admin/accounts/kid-1/data", admin); w.Code != http.StatusNotImplemented || w.Body.String() != want {
		t.Errorf("portal-api: %d %q, want 501 %q", w.Code, w.Body, want)
	}
}

// portal-api names why it refuses to delete an account, and chino-api passes
// that on as its own code, without portal-api's words. A refusal that names
// no case chino-api knows is answered as before, with the words for the
// person; never with the body of an answer.
func Test16C24PortalsRefusalIsPassedOnByItsCode(t *testing.T) {
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := accountRouter(t, is, fp.URL, deletionToken, nil)
	bearer := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-1", "chino", realm("zaentrum-user"))}}
	for _, c := range []struct {
		name, body, want string
	}{
		{"the last admin", `{"error":"last_admin","detail":"Mia is the last admin."}`,
			`{"error":"account_last_admin","detail":"portal-api refused: the last admin"}`},
		{"an administrator of the sign-in service", `{"error":"identity_admin","detail":"Mia administers Keycloak."}`,
			`{"error":"account_identity_admin","detail":"portal-api refused: an administrator of the sign-in service"}`},
		{"a code alone", `{"error":"last_admin"}`,
			`{"error":"account_last_admin","detail":"portal-api refused: the last admin"}`},
		{"words, from a portal-api that names no case", "Mia is the last admin: make someone else an admin first.\n",
			`{"error":"refused","message":"Mia is the last admin: make someone else an admin first."}`},
		{"a case chino-api doesn't know, with words", `{"error":"new_case","message":"Ask an admin."}`,
			`{"error":"refused","message":"Ask an admin."}`},
		{"a case chino-api doesn't know, without", `{"error":"new_case","detail":"x"}`,
			`{"error":"refused","message":"This account cannot be deleted from here."}`},
		{"nothing", "", `{"error":"refused","message":"This account cannot be deleted from here."}`},
	} {
		fp.mu.Lock()
		fp.status, fp.body = http.StatusConflict, c.body
		fp.mu.Unlock()
		w := do(h, http.MethodDelete, "/api/v1/me", bearer)
		if w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != c.want {
			t.Errorf("%s: %d %s, want 409 %s", c.name, w.Code, w.Body, c.want)
		}
		if calls := fp.take(); len(calls) != 1 {
			t.Errorf("%s: %d calls to portal-api", c.name, len(calls))
		}
	}
}

// The routes that take the bearer in the header alone, the lock's and the
// admin's of an account, answer a bearer for another audience token_audience
// as every route does, and openapi.yaml says so at each.
func Test16C24TheHeaderOnlyRoutesAnswerAndListTokenAudience(t *testing.T) {
	is := newIssuer(t)
	h := oidcRouter(t, is) // audience chino
	other := http.Header{"Authorization": {"Bearer " + is.token(t, "viewer-1", "chino-web")}}
	for _, c := range []struct{ method, path, block, operation, response string }{
		{http.MethodPut, "/me/lock", "  /v1/me/lock:", "    put:", "LockUnauthorized"},
		{http.MethodPost, "/me/lock/check", "  /v1/me/lock/check:", "    post:", "LockUnauthorized"},
		{http.MethodDelete, "/admin/accounts/{sub}/data", "  /v1/admin/accounts/{sub}/data:", "    delete:", "AdminUnauthorized"},
		{http.MethodDelete, "/admin/accounts/{sub}/gone", "  /v1/admin/accounts/{sub}/gone:", "    delete:", "AdminUnauthorized"},
		{http.MethodDelete, "/admin/accounts/{sub}/deleted", "  /v1/admin/accounts/{sub}/deleted:", "    delete:", "AdminUnauthorized"},
		{http.MethodGet, "/admin/accounts/{sub}/lock", "  /v1/admin/accounts/{sub}/lock:", "    get:", "AdminUnauthorized"},
		{http.MethodDelete, "/admin/accounts/{sub}/lock", "  /v1/admin/accounts/{sub}/lock:", "    delete:", "AdminUnauthorized"},
	} {
		w := do(h, c.method, "/api/v1"+strings.ReplaceAll(c.path, "{sub}", "viewer-2"), other)
		if w.Code != http.StatusUnauthorized || w.Body.String() != wrongAudience {
			t.Errorf("%s %s: %d %q, want 401 %q", c.method, c.path, w.Code, w.Body, wrongAudience)
		}
		op := yamlBlock(yamlBlock(string(openapi), c.block), c.operation)
		if want := `"401": { $ref: "#/components/responses/` + c.response + `" }`; !strings.Contains(op, want) {
			t.Errorf("openapi.yaml: %s %s does not answer %s", c.method, c.path, c.response)
		}
	}
	for _, response := range []string{"LockUnauthorized", "AdminUnauthorized"} {
		s := yamlBlock(yamlBlock(string(openapi), "  responses:"), "    "+response+":")
		for _, want := range []string{"token_audience", "application/json:", "#/components/schemas/TokenAudience", "text/plain:", "?token="} {
			if !strings.Contains(s, want) {
				t.Errorf("openapi.yaml: %s does not say %s", response, want)
			}
		}
	}
}

// openapi.yaml lists every code of the change.
func Test16C24OpenAPIListsTheCodes(t *testing.T) {
	doc := string(openapi)
	for block, codes := range map[string][]string{
		"  /v1/me/watchlists:":          {"list_name_taken", "list_limit"},
		"  /v1/me/watchlists/{listId}:": {"list_name_taken"},
		"  /v1/feedback:":               {"feedback_off"},
		"    AccountRefusal:":           {"account_last_admin", "account_identity_admin", "account_deletion_unavailable"},
		"    TokenAudience:":            {"token_audience"},
	} {
		s := yamlBlock(doc, block)
		for _, code := range codes {
			if !strings.Contains(s, code) {
				t.Errorf("%s in openapi.yaml does not list %s", block, code)
			}
		}
	}
}
