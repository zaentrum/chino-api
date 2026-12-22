package http

import (
	"context"
	"net/http"
	"testing"

	"github.com/zaentrum/chino-api/internal/portal"
)

// Against Postgres: the routes of an admin's deletion take the bearer in the
// Authorization header alone, as the lock's routes do: the deprecated ?token=
// is refused with 401, also where a header came with it, and nothing is
// deleted or forgotten.
func TestAnAdminsDeletionTakesNoBearerInTheURL(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := deletionRouter(t, is, "http://portal-api.invalid", st)
	person := bearerWith(t, is, "url-bearer-kid", nil)
	if w := send(h, http.MethodPost, "/api/v1/items/m1/progress", person, `{"position_sec":600,"duration_sec":5400}`); w.Code != http.StatusNoContent {
		t.Fatalf("before: %d %s", w.Code, w.Body)
	}
	admin := is.tokenWith(t, "admin-1", "chino", realm("zaentrum-admin", "zaentrum-user"))
	token := http.Header{}
	token.Set(portal.DeletionHeader, deletionToken)
	both := token.Clone()
	both.Set("Authorization", "Bearer "+admin)
	const data = "/api/v1/admin/accounts/url-bearer-kid/data"

	refused := func(what, path string) {
		t.Helper()
		for how, header := range map[string]http.Header{"in the URL alone": token, "in the URL and a header": both} {
			if w := do(h, http.MethodDelete, path, header); w.Code != http.StatusUnauthorized || w.Body.String() != errBearerInURL+"\n" {
				t.Errorf("%s, the bearer %s: %d %q, want 401 %q", what, how, w.Code, w.Body, errBearerInURL)
			}
		}
	}
	refused("the data", data+"?token="+admin)
	if pos, err := st.GetProgress(context.Background(), "url-bearer-kid", "m1"); err != nil || pos != 600 {
		t.Errorf("after the refused deletion: position %d, %v; want 600", pos, err)
	}

	_, deletion := adminDeletion(t, h, is, "url-bearer-kid")
	refused("the undo", "/api/v1/admin/accounts/url-bearer-kid/deleted?deletion="+deletion+"&token="+admin)
	if w := send(h, http.MethodPost, "/api/v1/items/m1/progress", person, `{"position_sec":600,"duration_sec":5400}`); w.Code != http.StatusUnauthorized {
		t.Errorf("after the refused undo: %d %s, want the deletion kept", w.Code, w.Body)
	}
}
