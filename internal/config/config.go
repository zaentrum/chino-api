package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Addr         string
	OIDCIssuer   string
	OIDCAudience string
	OIDCEnabled  bool

	// KatalogBaseURL is the in-cluster URL of katalog-api (Go read-only,
	// ADR-011 split, cloud_katalog_ro Postgres role). Owns the metadata
	// surface chino-api consumes: /api/v1/items, /movies, /series,
	// /episodes, /albums, /genres, /items/{id}, /series/{id}/episodes,
	// /items/{id}/segments, /items/{id}/asset.
	KatalogBaseURL string

	// StreamBaseURL is the in-cluster URL of chino-stream, the Go service
	// that handles HLS + trickplay + per-item /play/info. Distinct from
	// KatalogBaseURL — playback bytes never touch katalog-api.
	StreamBaseURL string

	// ArtworkBaseURL is the in-cluster URL of katalog-manager-api (the
	// CAP Java write surface). Artwork rows live in itemartworkdata
	// which is owned by the writer; katalog-api hasn't grown an artwork
	// endpoint yet. When it does, flip this to the same value as
	// KatalogBaseURL and the env var becomes a no-op.
	ArtworkBaseURL string

	// PgURL is the libpq-form Postgres URL chino-api uses for user-state
	// (playback progress + future watchlist / history). Same database as
	// the katalog service; different table prefix.
	// When empty, progress + telemetry endpoints respond gracefully but
	// don't persist — keeps local dev simple.
	PgURL string
	// PgListenURL is a direct address of the same database, for the one
	// connection that hears what the instances of chino-api tell each other
	// of a person's devices (PG_LISTEN_URL). It is needed only where PgURL is
	// a pooler's that hands a connection out for each transaction, on which
	// listening does not work; empty, PgURL is listened on.
	PgListenURL string

	// KatalogManagerURL is the in-cluster URL of katalog-manager, the
	// catalog's writer. The admin packaging routes forward to it with the
	// admin's bearer, which it checks itself: POST /api/v1/admin/items/{id}/
	// package as POST /api/items/{id}/package, the GET as GET
	// /api/analyze/items/{id}/steps. GET /api/v1/subtitles/languages asks its
	// GET /api/library/subtitles/languages with the viewer's bearer, and keeps
	// the answer for every viewer. KATALOG_MANAGER_URL; when it is unset,
	// ANALYZER_BASE_URL, its former name, which deployments point at
	// katalog-manager; else http://katalog-manager-api, the service's name
	// in the namespace.
	KatalogManagerURL string

	// PortalBaseURL is the in-cluster URL of portal-api. chino forwards the
	// user's bearer to GET /api/portal/slots/{slot} to surface addon-contributed
	// extension buttons, and to /api/portal/me/notices for the notices addons
	// left them. Empty/unreachable => no extensions (empty slot), no notices.
	PortalBaseURL string

	// AccountDeletionToken is the token chino-api and portal-api show each
	// other to delete a person's account and their data
	// (ACCOUNT_DELETION_TOKEN, Secret zaentrum-people's deletion-token on the
	// platform): DELETE /api/v1/me asks portal-api with it to delete the
	// signed-in person's account once their data is deleted here, and
	// portal-api calls DELETE /api/v1/admin/accounts/{sub}/data with it when
	// an admin deletes someone. Empty: neither is available.
	AccountDeletionToken string

	// AdminRole is the realm role, in the access token's realm_access.roles,
	// that opens /api/v1/admin/* (the packaging routes): ADMIN_ROLE, by
	// default zaentrum-admin, the role katalog-manager and the portal take an
	// administrator by.
	AdminRole string

	// AddonRole is the realm role an addon's account carries: such a caller is
	// no person, and may not say that a title is the wrong one. ADDON_ROLE, by
	// default zaentrum-addon, as katalog-manager and portal-api have it.
	AddonRole string

	// AdminSubjects is DEPRECATED: a comma-separated list of OIDC `sub`
	// values let through /api/v1/admin/* besides the admin role
	// (ADMIN_SUBJECTS), for a deployment that granted admin by subject.
	// Empty, the default, adds nobody. It goes in a coming release: give
	// those users the admin role instead.
	AdminSubjects []string

	// StreamSigningKey is the base64-encoded HMAC secret used to mint
	// and verify long-lived stream tokens that stand in for the OIDC
	// access token on <video src> URLs. Must be the SAME value in
	// chino-api and katalog-stream (the proxy forwards `?stream=` as-is
	// and katalog-stream re-verifies it). When empty, both services
	// generate ephemeral random keys at boot; URLs minted by one pod
	// won't validate at another, so the feature only works on a
	// single-pod deployment in that case. Production should set this
	// via a shared k8s Secret. katalog-manager needs it as well: how many
	// people say a title is the wrong one goes there signed with a key derived
	// from it, and is not offered while either service has none.
	StreamSigningKey string

	// OIDC client ids advertised by GET /api/config so a neutral self-host
	// client learns which PUBLIC (no-secret) OIDC client to use per
	// platform, then runs discovery against OIDCIssuer. The operator must
	// register these in their IdP with the device-authorization grant +
	// offline_access enabled. Default to the unified `chino` public client
	// (device-authorization + PKCE; its tokens carry aud=chino-web via an
	// audience mapper, so OIDCAudience stays chino-web). A deployment only
	// overrides a platform via env when it registers a distinct client.
	OIDCClientIDTV     string
	OIDCClientIDMobile string
	OIDCClientIDWeb    string
	// OIDCClientIDPortal is the zaentrum portal shell's client. The portal
	// SPA bakes `zaentrum-web` (its own client on the bundled realm) and
	// adopts this at runtime via /api/config — on a SHARED realm the
	// deployment points it at the per-instance client instead.
	OIDCClientIDPortal string
	// OIDCRedirectURIsMobile are the redirect URIs registered for the phone
	// app's client, OIDCClientIDMobile (OIDC_REDIRECT_URIS_MOBILE, separated
	// by commas). GET /api/config names them as oidcRedirectUris.mobile, and
	// a phone app signs in through its own where it is among them (3.C21); a
	// provider takes the exact string only, so an app can't tell otherwise.
	// Name one here only once it is registered. Empty: the field is left
	// out, and every app uses the one it had before,
	// cloud.nalet.chino:/oauth/callback.
	OIDCRedirectURIsMobile []string

	// PublicBaseURL, when set, is the canonical external origin of this
	// chino-api (e.g. https://chino.example.com). GET /api/config reports
	// "<PublicBaseURL>/api" as apiBase, cacheable by any cache; when empty
	// it derives the origin from the request (X-Forwarded-Proto + Host, each
	// in its own syntax), cacheable by the caller's cache alone.
	PublicBaseURL string

	// OpenProject wiring for POST /api/v1/feedback (bug-report pipeline).
	// Reports become Bug work packages in the feedback project of your
	// OpenProject instance, created as a dedicated service user
	// (HTTP Basic "apikey:<token>"). When OpenProjectToken is empty the
	// feedback endpoint answers 503 and the clients treat the feature as
	// off — keeps local dev and self-host installs working untouched.
	OpenProjectURL   string
	OpenProjectToken string

	// FeedbackKind is the tracker bug reports go into, the kind of the Secret
	// zaentrum-feedback (FEEDBACK_KIND, 16.C26): empty or FeedbackOpenProject,
	// a work package in OpenProject as above; FeedbackGitLab, an issue in the
	// GitLab project FeedbackProject at OpenProjectURL, filed with
	// OpenProjectToken, a project access token. The Secret's url and token
	// reach chino-api as OPENPROJECT_URL and OPENPROJECT_TOKEN whatever its
	// kind. Any other kind takes no reports.
	FeedbackKind string
	// FeedbackProject is the GitLab project's path or numeric id, the
	// Secret's project (FEEDBACK_PROJECT).
	FeedbackProject string

	// DownloadsEnabled says whether the apps may offer downloads: a phone
	// keeping a packaged title's renditions, its sidecar subtitles and its
	// artwork to play without a connection. They are fetched from the
	// playback routes as a stream is, so the switch changes nothing on the
	// server; GET /api/config reports it as features.downloads and a client
	// offers no download while it is false. DOWNLOADS_ENABLED, true unless
	// it says false ("false", "0", "no", "off").
	DownloadsEnabled bool

	// ExtensionsEnabled says whether the platform serves the apps what its
	// addons add to them: portal-api's routes under
	// /api/portal/contributions/chino (chino, chapter 19, 19.4.1), which a
	// portal-api of the same release serves. GET /api/config reports it as
	// features.extensions, and an app asks nothing of a server where it is
	// false. EXTENSIONS_ENABLED, true unless it says false ("false", "0",
	// "no", "off"), for a portal-api older than chino-api.
	ExtensionsEnabled bool

	// Kafka catalog-event tail for the live-refresh SSE bridge (/api/v1/events).
	// Empty brokers => the bridge is inert (endpoint serves heartbeats only).
	KafkaBrokers         []string
	KafkaCertDir         string
	KafkaTopicPrefix     string // per-tenant topic prefix on a shared cluster (default "stube.")
	OpenProjectProjectID int
	OpenProjectBugTypeID int
}

// DefaultKatalogManagerURL is katalog-manager's address when neither
// KATALOG_MANAGER_URL nor ANALYZER_BASE_URL says one: its Service, in the
// namespace chino-api runs in.
const DefaultKatalogManagerURL = "http://katalog-manager-api"

// DefaultAdminRole is the admin role when ADMIN_ROLE names none.
const DefaultAdminRole = "zaentrum-admin"

// DefaultAddonRole is an addon's role when ADDON_ROLE names none.
const DefaultAddonRole = "zaentrum-addon"

func Load() Config {
	c := Config{
		Addr:               envDefault("ADDR", ":8080"),
		OIDCIssuer:         envDefault("OIDC_ISSUER", "https://sso.example/realms/zaentrum"),
		OIDCAudience:       envDefault("OIDC_AUDIENCE", "chino-web"),
		OIDCEnabled:        envDefault("OIDC_ENABLED", "true") != "false",
		KatalogBaseURL:     envBase("KATALOG_BASE_URL", "http://katalog-api.stube.svc.cluster.local"),
		StreamBaseURL:      envBase("STREAM_BASE_URL", "http://chino-stream.stube.svc.cluster.local"),
		ArtworkBaseURL:     envBase("ARTWORK_BASE_URL", "http://katalog-manager-api.stube.svc.cluster.local"),
		KatalogManagerURL:  envBase("KATALOG_MANAGER_URL", envBase("ANALYZER_BASE_URL", DefaultKatalogManagerURL)),
		PortalBaseURL:      envBase("PORTAL_BASE_URL", "http://portal-api"),
		AdminRole:          envDefault("ADMIN_ROLE", DefaultAdminRole),
		AddonRole:          envDefault("ADDON_ROLE", DefaultAddonRole),
		AdminSubjects:      splitCSV(envDefault("ADMIN_SUBJECTS", "")),
		PgURL:              envDefault("PG_URL", ""),
		PgListenURL:        envDefault("PG_LISTEN_URL", envDefault("PG_URL", "")),
		StreamSigningKey:   envDefault("STREAM_SIGNING_KEY", ""),
		OIDCClientIDTV:     envDefault("OIDC_CLIENT_ID_TV", "chino"),
		OIDCClientIDMobile: envDefault("OIDC_CLIENT_ID_MOBILE", "chino"),
		OIDCClientIDWeb:    envDefault("OIDC_CLIENT_ID_WEB", "chino"),
		OIDCClientIDPortal: envDefault("OIDC_CLIENT_ID_PORTAL", "zaentrum-web"),
		PublicBaseURL:      envDefault("PUBLIC_BASE_URL", ""),

		OIDCRedirectURIsMobile: splitCSV(envDefault("OIDC_REDIRECT_URIS_MOBILE", "")),

		OpenProjectURL:       envBase("OPENPROJECT_URL", "https://openproject.example"),
		OpenProjectToken:     envDefault("OPENPROJECT_TOKEN", ""),
		OpenProjectProjectID: envInt("OPENPROJECT_PROJECT_ID", 36),
		OpenProjectBugTypeID: envInt("OPENPROJECT_BUG_TYPE_ID", 7),
		FeedbackKind:         envDefault("FEEDBACK_KIND", ""),
		FeedbackProject:      envDefault("FEEDBACK_PROJECT", ""),

		DownloadsEnabled:  envSwitch("DOWNLOADS_ENABLED", true),
		ExtensionsEnabled: envSwitch("EXTENSIONS_ENABLED", true),

		KafkaBrokers:     splitCSV(envDefault("KAFKA_BROKERS", "")),
		KafkaCertDir:     envDefault("KAFKA_CERT_DIR", ""),
		KafkaTopicPrefix: envDefault("KAFKA_TOPIC_PREFIX", "stube."),

		AccountDeletionToken: envDefault("ACCOUNT_DELETION_TOKEN", ""),
	}
	if c.FeedbackKind == FeedbackGitLab {
		// The GitLab's address has no default: a Secret of the kind gitlab
		// without its url takes no reports.
		c.OpenProjectURL = envBase("OPENPROJECT_URL", "")
	}
	return c
}

// The kinds of tracker FEEDBACK_KIND names (16.C26).
const (
	FeedbackOpenProject = "openproject"
	FeedbackGitLab      = "gitlab"
)

// envBase is envDefault for an upstream's base address, without the slashes
// it ends in: the routes are joined to it each with a / of its own, and a
// path that begins // is not the upstream's route.
func envBase(key, def string) string {
	return strings.TrimRight(envDefault(key, def), "/")
}

func envDefault(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

// envInt parses an integer env var, falling back to the default when
// unset or malformed — config never aborts boot on a bad number.
func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// envSwitch reads an on/off env var: "true", "1", "yes", "on" turn it on,
// "false", "0", "no", "off" turn it off, in any case; unset, blank or
// anything else leaves the default. Like envInt, a bad value never aborts
// boot.
func envSwitch(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return def
	}
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
