package config

import (
	"slices"
	"testing"
)

// katalog-manager is where KATALOG_MANAGER_URL says; unset (or blank), where
// ANALYZER_BASE_URL, its former name, says; else its Service in the namespace.
func TestKatalogManagerURL(t *testing.T) {
	for _, tc := range []struct{ manager, analyzer, want string }{
		{"", "", "http://katalog-manager-api"},
		{"", "http://katalog-manager-api.zaentrum.svc.cluster.local", "http://katalog-manager-api.zaentrum.svc.cluster.local"},
		{"http://km:8080", "http://katalog-manager-api.zaentrum.svc.cluster.local", "http://km:8080"},
		{"  ", "http://from-the-old-name", "http://from-the-old-name"},
		{"http://km:8080", "", "http://km:8080"},
	} {
		t.Setenv("KATALOG_MANAGER_URL", tc.manager)
		t.Setenv("ANALYZER_BASE_URL", tc.analyzer)
		if got := Load().KatalogManagerURL; got != tc.want {
			t.Errorf("KATALOG_MANAGER_URL %q, ANALYZER_BASE_URL %q: %q, want %q", tc.manager, tc.analyzer, got, tc.want)
		}
	}
}

// 6.C32: an addon is known by the role ADDON_ROLE names, zaentrum-addon where it
// names none.
func Test6C32AddonRole(t *testing.T) {
	for value, want := range map[string]string{"": "zaentrum-addon", "  ": "zaentrum-addon", "our-addons": "our-addons"} {
		t.Setenv("ADDON_ROLE", value)
		if got := Load().AddonRole; got != want {
			t.Errorf("ADDON_ROLE %q: %q, want %q", value, got, want)
		}
	}
}

// Downloads are on unless DOWNLOADS_ENABLED turns them off; a value that is
// neither on nor off leaves them on.
func TestDownloadsEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"  ", true},
		{"true", true},
		{"1", true},
		{"ON", true},
		{"false", false},
		{"False", false},
		{"0", false},
		{"no", false},
		{" off ", false},
		{"maybe", true},
	} {
		t.Setenv("DOWNLOADS_ENABLED", tc.value)
		if got := Load().DownloadsEnabled; got != tc.want {
			t.Errorf("DOWNLOADS_ENABLED %q: %v, want %v", tc.value, got, tc.want)
		}
	}
}

// 19.C4: the platform serves what its addons add to the apps unless
// EXTENSIONS_ENABLED says it doesn't, for a portal-api older than chino-api; a
// value that is neither on nor off leaves it on.
func TestRC19C4ExtensionsEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"true", true},
		{"ON", true},
		{"false", false},
		{"0", false},
		{" off ", false},
		{"no", false},
		{"maybe", true},
	} {
		t.Setenv("EXTENSIONS_ENABLED", tc.value)
		if got := Load().ExtensionsEnabled; got != tc.want {
			t.Errorf("EXTENSIONS_ENABLED %q: %v, want %v", tc.value, got, tc.want)
		}
	}
}

// 3.C21: the redirect URIs registered for the phone app's client are those
// OIDC_REDIRECT_URIS_MOBILE names, separated by commas, each as it is written
// but for the spaces around it; unset or blank, none.
func Test3C21RedirectURIsMobile(t *testing.T) {
	const own, earlier = "io.github.zaentrum.chino:/oauth/callback", "cloud.nalet.chino:/oauth/callback"
	for _, tc := range []struct {
		value string
		want  []string
	}{
		{"", nil},
		{"  ", nil},
		{" , ", nil},
		{own, []string{own}},
		{own + "," + earlier, []string{own, earlier}},
		{" " + own + " ,, " + earlier + ",", []string{own, earlier}},
	} {
		t.Setenv("OIDC_REDIRECT_URIS_MOBILE", tc.value)
		if got := Load().OIDCRedirectURIsMobile; !slices.Equal(got, tc.want) {
			t.Errorf("OIDC_REDIRECT_URIS_MOBILE %q: %q, want %q", tc.value, got, tc.want)
		}
	}
}

// An upstream's base address goes without the slashes it ends in, so that a
// route joined to it has one: katalog-api's, chino-stream's, the artwork's,
// katalog-manager's under either name, portal-api's and OpenProject's.
func TestUpstreamBaseAddressesLoseTheirTrailingSlashes(t *testing.T) {
	for _, base := range []string{"http://up.example/", "http://up.example//", " http://up.example/ "} {
		for _, key := range []string{"KATALOG_BASE_URL", "STREAM_BASE_URL", "ARTWORK_BASE_URL", "KATALOG_MANAGER_URL",
			"PORTAL_BASE_URL", "OPENPROJECT_URL"} {
			t.Setenv(key, base)
		}
		t.Setenv("ANALYZER_BASE_URL", "")
		c := Load()
		for key, got := range map[string]string{"KATALOG_BASE_URL": c.KatalogBaseURL, "STREAM_BASE_URL": c.StreamBaseURL,
			"ARTWORK_BASE_URL": c.ArtworkBaseURL, "KATALOG_MANAGER_URL": c.KatalogManagerURL,
			"PORTAL_BASE_URL": c.PortalBaseURL, "OPENPROJECT_URL": c.OpenProjectURL} {
			if got != "http://up.example" {
				t.Errorf("%s %q: %q, want http://up.example", key, base, got)
			}
		}
	}
	t.Setenv("KATALOG_MANAGER_URL", "")
	t.Setenv("ANALYZER_BASE_URL", "http://up.example/km/")
	if got := Load().KatalogManagerURL; got != "http://up.example/km" {
		t.Errorf("ANALYZER_BASE_URL http://up.example/km/: %q, want http://up.example/km", got)
	}
}

// 16.C26: the Secret zaentrum-feedback's kind and project reach chino-api as
// FEEDBACK_KIND and FEEDBACK_PROJECT, its url and token as OPENPROJECT_URL
// and OPENPROJECT_TOKEN whatever its kind. OpenProject's address keeps its
// default; the GitLab's has none, so that a Secret of the kind gitlab
// without its url is seen to have none.
func Test16C26TheFeedbackSecretsKindAndProject(t *testing.T) {
	for _, tc := range []struct{ kind, url, wantURL string }{
		{"", "", "https://openproject.example"},
		{"openproject", "", "https://openproject.example"},
		{"gitlab", "", ""},
		{"gitlab", " https://gitlab.example.org/ ", "https://gitlab.example.org"},
		{"jira", "", "https://openproject.example"},
	} {
		t.Setenv("FEEDBACK_KIND", tc.kind)
		t.Setenv("FEEDBACK_PROJECT", " group/reports ")
		t.Setenv("OPENPROJECT_URL", tc.url)
		t.Setenv("OPENPROJECT_TOKEN", "a-token")
		c := Load()
		if c.FeedbackKind != tc.kind || c.FeedbackProject != "group/reports" || c.OpenProjectToken != "a-token" {
			t.Errorf("kind %q: kind %q, project %q, token set %v", tc.kind, c.FeedbackKind, c.FeedbackProject, c.OpenProjectToken != "")
		}
		if c.OpenProjectURL != tc.wantURL {
			t.Errorf("kind %q, OPENPROJECT_URL %q: the address %q, want %q", tc.kind, tc.url, c.OpenProjectURL, tc.wantURL)
		}
	}
}
