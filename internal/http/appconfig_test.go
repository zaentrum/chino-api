package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
)

// features.feedback is true exactly when bug reports can be filed: with an
// OpenProject token, as the router builds the feedback client.
func TestAppConfigReportsWhetherFeedbackIsOn(t *testing.T) {
	for _, c := range []struct {
		token string
		want  bool
	}{
		{"", false},
		{"  ", false},
		{"a-token", true},
	} {
		rec := httptest.NewRecorder()
		appConfig(config.Config{OpenProjectURL: "https://openproject.example", OpenProjectToken: c.token}, false, nil, nil, nil, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("token %q: status %d", c.token, rec.Code)
		}
		var doc struct {
			Features map[string]bool `json:"features"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("token %q: %v", c.token, err)
		}
		got, ok := doc.Features["feedback"]
		if !ok || got != c.want {
			t.Errorf("token %q: features.feedback = %v (present %v), want %v", c.token, got, ok, c.want)
		}
	}
}

// features.downloads is what DOWNLOADS_ENABLED made of cfg.DownloadsEnabled,
// beside features.feedback, which it leaves as it is.
func TestAppConfigReportsWhetherDownloadsAreOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		rec := httptest.NewRecorder()
		appConfig(config.Config{DownloadsEnabled: on, OpenProjectToken: "a-token"}, false, nil, nil, nil, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("downloads %v: status %d", on, rec.Code)
		}
		var doc struct {
			Features map[string]bool `json:"features"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("downloads %v: %v", on, err)
		}
		if got, ok := doc.Features["downloads"]; !ok || got != on {
			t.Errorf("features.downloads = %v (present %v), want %v", got, ok, on)
		}
		if !doc.Features["feedback"] {
			t.Errorf("downloads %v: features.feedback = false, want true", on)
		}
	}
}

// 19.C4: features.extensions says whether the platform serves the apps what
// its addons add to them, as EXTENSIONS_ENABLED made cfg.ExtensionsEnabled,
// beside the other features, which it leaves as they are.
func TestRC19C4AppConfigSaysWhetherTheAddonsAddToTheApps(t *testing.T) {
	for _, on := range []bool{true, false} {
		rec := httptest.NewRecorder()
		appConfig(config.Config{ExtensionsEnabled: on, DownloadsEnabled: true}, false, nil, nil, nil, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		var doc struct {
			Features map[string]bool `json:"features"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("extensions %v: %d %v", on, rec.Code, err)
		}
		if got, ok := doc.Features["extensions"]; !ok || got != on {
			t.Errorf("features.extensions = %v (present %v), want %v", got, ok, on)
		}
		if !doc.Features["downloads"] {
			t.Errorf("extensions %v: features.downloads = false, want true", on)
		}
	}
}

// 3.C21: oidcRedirectUris.mobile names the redirect URIs registered for the
// phone app's client, in the order and the spelling they were given in: a
// provider compares letter by letter, and so does the app. With none named
// the field is missing, as it is on a server from before it, and not an empty
// list or a null.
func Test3C21AppConfigNamesThePhoneAppsRedirectURIs(t *testing.T) {
	answer := func(uris []string) map[string]json.RawMessage {
		rec := httptest.NewRecorder()
		appConfig(config.Config{OIDCClientIDMobile: "chino-mobile", OIDCRedirectURIsMobile: uris}, false, nil, nil, nil, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%v: %d %v", uris, rec.Code, err)
		}
		return doc
	}

	const own, earlier = "io.github.zaentrum.chino:/oauth/callback", "cloud.nalet.chino:/oauth/callback"
	doc := answer([]string{own, earlier})
	if got, want := string(doc["oidcRedirectUris"]), `{"mobile":["`+own+`","`+earlier+`"]}`; got != want {
		t.Errorf("oidcRedirectUris = %s, want %s", got, want)
	}
	var ids map[string]string
	if err := json.Unmarshal(doc["oidcClientId"], &ids); err != nil || ids["mobile"] != "chino-mobile" {
		t.Errorf("oidcClientId = %s (%v): the client's name stays where it was", doc["oidcClientId"], err)
	}

	for _, none := range [][]string{nil, {}} {
		if got, ok := answer(none)["oidcRedirectUris"]; ok {
			t.Errorf("%v: oidcRedirectUris = %s, want no field", none, got)
		}
	}
}
