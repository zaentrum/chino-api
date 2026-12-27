package http

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
)

// Change 16.C24: the app's language, kept with the account.

const languageInvalid = `{"error":"language_invalid","detail":"language takes a language tag of at most 35 characters, or null"}` + "\n"

// spoken is the settings as the store answers them with language, as JSON
// text, and everything else at its first value.
func spoken(language string) string {
	return `{"language":` + language + `,"watchlist_by_kind":false,"home_rows_hidden":[]` + noPlayback + "}\n"
}

// What is no language tag is refused, whether or not a database keeps
// anything; a tag the store takes is answered, without a database, as any
// change it takes is: 404 "list not found".
func Test16C24WhatIsNoLanguageTagIsRefused(t *testing.T) {
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", nil)
	header := bearerWith(t, is, "viewer-1", nil)
	// 35 characters, the most a tag has here, and 36.
	longest := "de-Latn-CH-1901-x-abcdefgh-abcdefgh"
	if len(longest) != 35 {
		t.Fatalf("the longest tag has %d characters", len(longest))
	}
	for _, tag := range []string{"de", "DE", "gsw", "de-CH", "zh-Hans", "zh-Hant-TW", "es-419", "ca-valencia",
		"de-CH-1901", "zh-yue-HK", "en-US-u-ca-gregory", "en-x-own", "x-own", "qaa", longest} {
		checkSettings(t, h, header, []settingsCase{
			{tag, http.MethodPatch, `{"language":"` + tag + `"}`, http.StatusNotFound, "list not found\n"},
		})
	}
	for name, value := range map[string]string{
		"36 characters":          `"` + longest + `i"`,
		"empty":                  `""`,
		"one letter":             `"d"`,
		"an underscore":          `"de_CH"`,
		"a name":                 `"Deutsch (Schweiz)"`,
		"white space around":     `" de "`,
		"a line break after":     `"de\n"`,
		"a hyphen at the end":    `"de-"`,
		"two hyphens":            `"de--CH"`,
		"digits":                 `"12"`,
		"an extension of none":   `"de-u"`,
		"private use of none":    `"de-x"`,
		"a Kelvin sign":          "\"\u212Aa\"",
		"a list, as in a header": `"de, en;q=0.8"`,
		"a number":               `7`,
		"a boolean":              `true`,
		"a list":                 `["de"]`,
		"an object":              `{"tag":"de"}`,
	} {
		checkSettings(t, h, header, []settingsCase{
			{name, http.MethodPatch, `{"language":` + value + `}`, http.StatusBadRequest, languageInvalid},
		})
	}
}

// Against Postgres (CHINO_API_TEST_DATABASE_URL): the account keeps the
// language, null at first and after null; the other settings and another
// person's stay as they are, and a refused request changes nothing. An app
// that does not know the field changes the others and leaves it.
func Test16C24TheAccountKeepsTheAppsLanguage(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	de := `{"language":"de-CH","watchlist_by_kind":true,"home_rows_hidden":["next-up"]` + noPlayback + "}\n"
	checkSettings(t, h, bearerWith(t, is, "viewer-1", nil), []settingsCase{
		{"at first", http.MethodGet, ``, http.StatusOK, spoken(`null`)},
		{"cleared before anything is chosen", http.MethodPatch, `{"language":null}`, http.StatusOK, spoken(`null`)},
		{"chosen", http.MethodPatch, `{"language":"de"}`, http.StatusOK, spoken(`"de"`)},
		{"kept", http.MethodGet, ``, http.StatusOK, spoken(`"de"`)},
		{"a change of nothing", http.MethodPatch, `{}`, http.StatusOK, spoken(`"de"`)},
		{"another one, beside the other settings", http.MethodPatch,
			`{"language":"de-CH","watchlist_by_kind":true,"home_rows_hidden":{"add":["next-up"]}}`, http.StatusOK, de},
		{"refused", http.MethodPatch, `{"language":"de_DE","watchlist_by_kind":false}`, http.StatusBadRequest, languageInvalid},
		{"beside a field refused", http.MethodPatch, `{"language":"fr","theme":"dark"}`, http.StatusBadRequest, unknownTheme},
		{"an app that knows no language", http.MethodPatch, `{"watchlist_by_kind":true}`, http.StatusOK, de},
		{"still kept", http.MethodGet, ``, http.StatusOK, de},
		{"cleared", http.MethodPatch, `{"language":null}`, http.StatusOK,
			`{"language":null,"watchlist_by_kind":true,"home_rows_hidden":["next-up"]` + noPlayback + "}\n"},
		{"chosen again", http.MethodPatch, `{"language":"ja"}`, http.StatusOK,
			`{"language":"ja","watchlist_by_kind":true,"home_rows_hidden":["next-up"]` + noPlayback + "}\n"},
	})
	checkSettings(t, h, bearerWith(t, is, "viewer-2", nil), []settingsCase{
		{"another person's", http.MethodGet, ``, http.StatusOK, spoken(`null`)},
	})
}

// Against Postgres: the language goes with the account's data.
func Test16C24TheLanguageGoesWithTheAccount(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	fp := newFakePortal(t)
	h := accountRouter(t, is, fp.URL, deletionToken, st)
	kid := http.Header{"Authorization": {"Bearer " + is.tokenWith(t, "kid-4", "chino", realm("zaentrum-user"))}}
	checkSettings(t, h, kid, []settingsCase{
		{"chosen", http.MethodPatch, `{"language":"de"}`, http.StatusOK, spoken(`"de"`)},
	})
	if w := do(h, http.MethodDelete, "/api/v1/me", kid); w.Code != http.StatusOK {
		t.Fatalf("deleted: %d %s", w.Code, w.Body)
	}
	checkSettings(t, h, kid, []settingsCase{{"deleted", http.MethodGet, ``, http.StatusOK, spoken(`null`)}})
}

// /api/config says features.language where the server keeps the choice: with
// a database and sign-in on.
func Test16C24AppConfigSaysWhetherTheAccountKeepsTheLanguage(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	h := filesRouter(t, is, "http://katalog-api.invalid", st)
	if f := featuresOf(t, do(h, http.MethodGet, "/api/config", nil)); !f["language"] {
		t.Error("with a database: features.language is not true")
	}
	for name, c := range map[string]config.Config{
		"sign-in off": {OIDCEnabled: false, KatalogBaseURL: "http://katalog-api.invalid", StreamSigningKey: signingKey},
	} {
		off, err := NewRouter(c, st, eventsse.NewBroker())
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := featuresOf(t, do(off, http.MethodGet, "/api/config", nil))["language"]; !ok || got {
			t.Errorf("%s: features.language = %v (present %v), want false", name, got, ok)
		}
	}
	none := filesRouter(t, is, "http://katalog-api.invalid", nil)
	if got, ok := featuresOf(t, do(none, http.MethodGet, "/api/config", nil))["language"]; !ok || got {
		t.Errorf("without a database: features.language = %v (present %v), want false", got, ok)
	}
}

// openapi.yaml lists the field and the code of its refusal.
func Test16C24OpenAPIListsTheLanguage(t *testing.T) {
	doc := string(openapi)
	if s := yamlBlock(doc, "    Settings:"); !strings.Contains(s, "required: [language, watchlist_by_kind, home_rows_hidden,") {
		t.Errorf("Settings has no language:\n%s", s)
	}
	if s := yamlBlock(doc, "    SettingsChange:"); !strings.Contains(s, "        language:") {
		t.Errorf("SettingsChange has no language:\n%s", s)
	}
	if s := yamlBlock(doc, "    SettingRefusal:"); !strings.Contains(s, "language_invalid") {
		t.Errorf("SettingRefusal does not list language_invalid:\n%s", s)
	}
}
