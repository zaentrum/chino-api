package http

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/zaentrum/chino-api/internal/config"
)

// appConfig serves the unauthenticated, CORS-open discovery document that
// makes a chino server self-describing. A neutral self-host client that
// knows only the server URL GETs /api/config to learn the OIDC issuer +
// the public client id to use per platform, then runs OIDC discovery
// (.well-known/openid-configuration) against that issuer. The client ids
// here are the PUBLIC (no-secret) clients the operator must register in
// their IdP with the device-authorization grant + offline_access enabled.
// keepsSettings is whether this server keeps an account's settings: it has
// a database. With sign-in off (OIDC_ENABLED=false) a request has no
// account, and it keeps them for nobody. browseFilters is whether the
// catalog's lists take the filter bar's filters, as last heard, and it does
// not wait; nil is that they do not. mostWatched is the same of the most
// watched sorts, devices of telling a person's devices of each other, and
// wrongTitle of taking that a title is the wrong one.
func appConfig(cfg config.Config, keepsSettings bool, browseFilters, mostWatched, devices, wrongTitle func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Non-secret, so open CORS, and a cache of a minute: it changes when
		// the deployment is reconfigured, and browse_filters also when
		// katalog-api is upgraded or taken back. Identical for every caller where
		// PUBLIC_BASE_URL names the origin, and shared caches may keep it;
		// else apiBase is the request's own, and only the caller's may.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if cfg.PublicBaseURL != "" {
			w.Header().Set("Cache-Control", "public, max-age=60")
		} else {
			w.Header().Set("Cache-Control", "private, max-age=60")
		}
		doc := map[string]any{
			"product":      "chino",
			"apiBase":      publicAPIBase(cfg, r),
			"oidcIssuer":   cfg.OIDCIssuer,
			"oidcAudience": cfg.OIDCAudience,
			"oidcEnabled":  cfg.OIDCEnabled,
			"oidcClientId": map[string]string{
				"tv":     cfg.OIDCClientIDTV,
				"mobile": cfg.OIDCClientIDMobile,
				"web":    cfg.OIDCClientIDWeb,
				"portal": cfg.OIDCClientIDPortal,
			},
			// What this server offers that a client should show only when
			// it does. feedback: POST /api/v1/feedback files bug reports
			// (it answers 503 when this is false). downloads: a phone may
			// keep a packaged title to play without a connection
			// (DOWNLOADS_ENABLED); a client offers no download while it is
			// false. watchlist_kinds: the account keeps whether its lists
			// show movies and shows apart (GET and PATCH
			// /api/v1/me/settings, watchlist_by_kind), and a list is
			// answered by kind (?kind=, ?include=counts); without a
			// database, or with sign-in off, nothing is kept, and a client
			// leaves the setting out. home_rows: the account keeps the home rows it
			// switched off (home_rows_hidden, change 16.C28), true where the
			// settings store is kept, as for watchlist_kinds. language: the account
			// keeps the language chosen for the apps (language, change 16.C24),
			// true where the settings store is kept. playback_settings: the
			// account keeps audio_language, subtitle_language, auto_skip_intro,
			// auto_play_next and countdown_seconds (change 16.C33), true where
			// the settings store is kept; an app sends none of them where it is
			// false or missing. extensions: the platform serves what
			// its addons add to the apps, at
			// /api/portal/contributions/chino (EXTENSIONS_ENABLED); a client
			// asks nothing of a server where it is false. browse_filters:
			// GET /api/v1/items takes genre more than once and
			// title_contains, and answers total (change 5.C1); true where the
			// katalog-api behind this server takes them, and a client draws
			// the filter bar only then. most_watched: GET /api/v1/items takes
			// sort=watched_by_me and watched_here and says times_watched
			// (change 5.C23); true where the katalog-api behind this server
			// ranks by them and the server keeps viewings (a database, sign-in
			// on), and a client offers the two sorts only then.
			// history_most_watched: GET /api/v1/me/viewings/most-watched
			// ranks the watch history (change 16.C32), true where
			// most_watched is, as it counts by the same ranking; a client
			// offers the choice most watched only then. devices: the server
			// tells a person's devices of each other and carries what one
			// asks of another (people.md, A person's own devices), and takes
			// what a beat says for that; true once a message it sent itself
			// through the database has arrived. An older server has no such
			// field. device_moves: a second device of a person takes a stream
			// over (14.C13: from at the opening, take, session in a saved
			// place); true where devices is. wrongTitle: a person says that a
			// title is the wrong one (PUT and DELETE /api/v1/items/{id}/wrong,
			// wrong on a title and its episodes, change 6.C32); true with a
			// database, sign-in and STREAM_SIGNING_KEY, where katalog-manager
			// takes how many say it, having the same key, and katalog-api says
			// which match a title has.
			"features": map[string]bool{
				"browse_filters":       browseFilters != nil && browseFilters(),
				"most_watched":         keepsSettings && cfg.OIDCEnabled && mostWatched != nil && mostWatched(),
				"history_most_watched": keepsSettings && cfg.OIDCEnabled && mostWatched != nil && mostWatched(),
				"feedback":             feedbackEnabled(cfg),
				"downloads":            cfg.DownloadsEnabled,
				"watchlist_kinds":      keepsSettings && cfg.OIDCEnabled,
				"home_rows":            keepsSettings && cfg.OIDCEnabled,
				"language":             keepsSettings && cfg.OIDCEnabled,
				"playback_settings":    keepsSettings && cfg.OIDCEnabled,
				"extensions":           cfg.ExtensionsEnabled,
				"devices":              devices != nil && devices(),
				"device_moves":         devices != nil && devices(),
				"wrongTitle":           wrongTitle != nil && wrongTitle(),
			},
		}
		// The redirect URIs registered for the phone app's client (3.C21): an
		// app signs in through its own where it is named here, and through
		// the one every app had before where it isn't, or where the field is
		// missing, as on an older server. So nothing named, no field.
		if len(cfg.OIDCRedirectURIsMobile) > 0 {
			doc["oidcRedirectUris"] = map[string][]string{"mobile": cfg.OIDCRedirectURIsMobile}
		}
		writeJSON(w, http.StatusOK, doc)
	}
}

// feedbackEnabled says whether bug reports can be filed: only where the
// tracker the configuration names has every key it needs (feedbackSetting).
// The router builds the tracker on the same condition, so /api/config never
// promises what the endpoint refuses.
func feedbackEnabled(cfg config.Config) bool {
	on, _ := feedbackSetting(cfg)
	return on
}

// publicAPIBase reports the external "<origin>/api" this server is reached
// at. Prefers the configured canonical PublicBaseURL; otherwise derives the
// origin from the request: its Host where it is a host in its own syntax
// (hostSyntax: a name or an address, a port of 1 to 65535, no path, no
// userinfo), with the reverse proxy's X-Forwarded-Proto where it is http or
// https. A Host of any other form gives "/api", the API at the origin the
// caller reached.
func publicAPIBase(cfg config.Config, r *http.Request) string {
	if cfg.PublicBaseURL != "" {
		return strings.TrimRight(cfg.PublicBaseURL, "/") + "/api"
	}
	if !hostSyntax.MatchString(r.Host) {
		return "/api"
	}
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if xf, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ","); strings.EqualFold(strings.TrimSpace(xf), "http") ||
		strings.EqualFold(strings.TrimSpace(xf), "https") {
		scheme = strings.ToLower(strings.TrimSpace(xf))
	}
	return scheme + "://" + r.Host + "/api"
}

// hostSyntax is a Host in its own syntax: a DNS name or an IPv4 address, or
// an IPv6 address in brackets, and a port of 1 to 65535.
var hostSyntax = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*|\[[0-9A-Fa-f:.]+\])` +
	`(?::(?:[1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?$`)
