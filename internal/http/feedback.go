package http

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/redact"
	"github.com/zaentrum/chino-api/internal/store"
)

// Limits for POST /api/v1/feedback. The screenshot dominates: 3 MB of
// image + 16 KB of report text fits comfortably under the 6 MB body
// cap even with multipart framing overhead.
const (
	maxFeedbackBody     = 6 << 20  // total multipart body
	maxScreenshotBytes  = 3 << 20  // per the shared API contract
	maxDescriptionBytes = 16 << 10 // crash stacks are truncated, not rejected
	maxSubjectRunes     = 120
	feedbackDedupWindow = 14 * 24 * time.Hour
	feedbackRateLimit   = 5                // reports …
	feedbackRateWindow  = 10 * time.Minute // … per user per window
)

// feedbackReport is the decoded "report" multipart part — the contract
// shared by chino-web, chino-mobile and chino-androidtv. `context` is a
// flat string map (app version, route, item id, user agent, …) so the
// server can render it as a table without knowing the keys.
type feedbackReport struct {
	Source      string            `json:"source"` // web | mobile | tv
	Kind        string            `json:"kind"`   // manual | error | crash | player
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Fingerprint string            `json:"fingerprint"` // sha-256 hex of the normalized error signature; empty for manual
	Context     map[string]string `json:"context"`
}

// feedbackLimiter is a per-user sliding-window rate limiter. In-memory
// is fine here: chino-api runs single-replica (k8s/deployment.yaml) and
// losing the window on a restart only hands users a fresh budget.
type feedbackLimiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

// allow records the attempt and reports whether the user is still under
// the budget. Expired timestamps are pruned on every call so the map
// stays proportional to recently-active reporters.
func (l *feedbackLimiter) allow(userID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-feedbackRateWindow)
	kept := l.seen[userID][:0]
	for _, t := range l.seen[userID] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= feedbackRateLimit {
		l.seen[userID] = kept
		return false
	}
	l.seen[userID] = append(kept, now)
	return true
}

// postFeedback turns a client bug report into a ticket of tr, an OpenProject
// Bug work package or a GitLab issue (tracker). Auto reports (kind
// error/crash/player) carry a fingerprint
// and are deduplicated: a recurrence within feedbackDedupWindow only
// appends a comment to the existing ticket. Clients silently drop auto
// reports on any non-2xx, so error responses here never reach a user —
// only the manual-report dialog surfaces them.
func postFeedback(st *store.Store, tr tracker) http.HandlerFunc {
	limiter := &feedbackLimiter{seen: map[string][]time.Time{}}
	refusals := &oncePer{period: time.Minute}
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		// Nothing is filed for an account whose deletion has begun: 401
		// account_deleted, as its writes, or 503 where the check waited too
		// long for that deletion to end. Where the check itself fails with
		// the caller still there, it is logged and the report taken, as a
		// report whose fingerprint cannot be kept is filed all the same;
		// where the caller went, it is answered as a failed request.
		if err := st.CheckAccount(r.Context(), userID); err != nil {
			if accountRefused(w, r, err, "a bug report") {
				return
			}
			if r.Context().Err() != nil {
				storeFailed(w, r, err)
				return
			}
			logFailure(r, "the database", "the account's check, the report taken all the same", err)
		}
		if tr == nil {
			// No tracker (feedbackSetting) — feature off (local dev,
			// self-host installs). Clients treat 503 as "don't report".
			writeJSON(w, http.StatusServiceUnavailable, codeAnswer{Error: "feedback_off",
				Detail: "feedback not configured"})
			return
		}
		if !limiter.allow(userID) {
			http.Error(w, "too many reports", http.StatusTooManyRequests)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxFeedbackBody)
		if err := r.ParseMultipartForm(maxFeedbackBody); err != nil {
			status := http.StatusBadRequest
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "bad multipart: "+err.Error(), status)
			return
		}
		defer func() { _ = r.MultipartForm.RemoveAll() }()

		rep, err := decodeFeedbackReport(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		shot, shotType, err := readScreenshot(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		username := reporterName(r, userID)
		name, noun := tr.names()

		// Dedup path — only when the client computed a fingerprint and
		// the report isn't hand-written. A nil store (no PG_URL) skips
		// dedup entirely and every report opens a fresh ticket.
		if rep.Fingerprint != "" && rep.Kind != "manual" {
			row, err := st.GetFeedbackReport(ctx, rep.Fingerprint)
			if err != nil {
				storeFailed(w, r, err)
				return
			}
			// A row of another tracker (a switch of the Secret's kind) is
			// as none: its number is no ticket of this one's.
			if row != nil && row.Tracker == tr.identity() && time.Since(row.LastSeen) <= feedbackDedupWindow {
				count, err := st.BumpFeedbackReport(ctx, rep.Fingerprint)
				if err != nil {
					storeFailed(w, r, err)
					return
				}
				url, err := tr.recur(ctx, row.WorkPackageID, row.ProjectID, username, rep, count)
				switch {
				case err == nil:
					writeJSON(w, http.StatusOK, feedbackAnswer(row.WorkPackageID, url, true))
					return
				case errors.Is(err, errTicketGone):
					// Ticket was deleted in the tracker, or its GitLab
					// project is no longer the one at the path — fall
					// through to open a fresh one; UpsertFeedbackReport
					// below re-points the row and resets the count.
				default:
					feedbackFailed(w, r, name, refusals, err)
					return
				}
			}
			// Row absent, aged out of the window, of another tracker, or its
			// ticket deleted or in a project no longer at the path: create a
			// new ticket below and (re-)point the row.
		}

		f, err := tr.file(ctx, username, rep, screenshot{data: shot, contentType: shotType})
		if err != nil {
			feedbackFailed(w, r, name, refusals, err)
			return
		}
		if f.shotErr != nil {
			// Non-fatal: the ticket exists, just without the image.
			logFailureAt(slog.LevelWarn, r, name, fmt.Sprintf("the screenshot of %s %d, filed without it", noun, f.id), f.shotErr)
		}
		if rep.Fingerprint != "" && rep.Kind != "manual" {
			if err := st.UpsertFeedbackReport(ctx, rep.Fingerprint, tr.identity(), f.id, f.project); err != nil {
				// Non-fatal: worst case the next recurrence opens a dup.
				logFailureAt(slog.LevelWarn, r, "the database", fmt.Sprintf("the fingerprint of %s %d, filed all the same", noun, f.id), err)
			}
		}
		writeJSON(w, http.StatusCreated, feedbackAnswer(f.id, f.url, false))
	}
}

// feedbackAnswer is the answer of a report filed as ticket id: its number,
// whether it joined a ticket filed before, and the ticket's address where the
// tracker gives one the apps may see (OpenProject's), else "": the apps
// installed read url as a string they must have.
func feedbackAnswer(id int, url string, duplicate bool) map[string]any {
	return map[string]any{"id": id, "url": url, "duplicate": duplicate}
}

// errFeedback is the answer of a bug report the tracker did not take, with
// 502: a fixed line, whatever the error was.
const errFeedback = "bug reports unavailable"

// feedbackFailed answers r, a bug report the tracker named did not take
// with err: the caller gets errFeedback and 502, and the failure is logged
// (logFailure). A tracker that refused its token or its project (refused,
// 16.C26) is logged at ERROR, at most as often as refusals lets it: it
// takes no report until someone gives it a new token or project.
func feedbackFailed(w http.ResponseWriter, r *http.Request, named string, refusals *oncePer, err error) {
	var rf refused
	switch {
	case !errors.As(err, &rf):
		logFailure(r, named, "", err)
	case refusals.allow(time.Now()):
		logErrorAt(slog.LevelError, r, "the tracker ("+named+") refused the token or the project", err)
	}
	http.Error(w, errFeedback, http.StatusBadGateway)
}

// oncePer lets a log line through at most once in every period.
type oncePer struct {
	mu     sync.Mutex
	period time.Duration
	last   time.Time
}

func (o *oncePer) allow(now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.last.IsZero() && now.Sub(o.last) < o.period {
		return false
	}
	o.last = now
	return true
}

// decodeFeedbackReport pulls the "report" JSON part out of the parsed
// multipart form and validates it against the shared contract. The part
// usually arrives as a plain form value; some multipart writers attach
// a filename to the JSON part, which lands it under File instead — we
// accept both.
func decodeFeedbackReport(r *http.Request) (*feedbackReport, error) {
	raw := r.FormValue("report")
	if raw == "" && r.MultipartForm != nil {
		if fhs := r.MultipartForm.File["report"]; len(fhs) > 0 {
			f, err := fhs[0].Open()
			if err != nil {
				return nil, fmt.Errorf("open report part: %w", err)
			}
			defer f.Close()
			b, err := io.ReadAll(io.LimitReader(f, maxDescriptionBytes+(64<<10)))
			if err != nil {
				return nil, fmt.Errorf("read report part: %w", err)
			}
			raw = string(b)
		}
	}
	if raw == "" {
		return nil, errors.New("missing report part")
	}
	var rep feedbackReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return nil, fmt.Errorf("bad report JSON: %w", err)
	}
	switch rep.Source {
	case "web", "mobile", "tv":
	default:
		return nil, errors.New("invalid source")
	}
	switch rep.Kind {
	case "manual", "error", "crash", "player":
	default:
		return nil, errors.New("invalid kind")
	}
	rep.Description = strings.TrimSpace(rep.Description)
	if rep.Description == "" {
		return nil, errors.New("empty description")
	}
	if len(rep.Description) > maxDescriptionBytes {
		rep.Description = truncateUTF8(rep.Description, maxDescriptionBytes)
	}
	rep.Fingerprint = strings.ToLower(strings.TrimSpace(rep.Fingerprint))
	return &rep, nil
}

// readScreenshot returns the optional screenshot bytes + content type,
// or (nil, "", nil) when none was sent. Enforces the contract's type
// whitelist (png/jpeg) and 3 MB cap.
func readScreenshot(r *http.Request) ([]byte, string, error) {
	if r.MultipartForm == nil {
		return nil, "", nil
	}
	fhs := r.MultipartForm.File["screenshot"]
	if len(fhs) == 0 {
		return nil, "", nil
	}
	fh := fhs[0]
	ct := fh.Header.Get("Content-Type")
	if ct != "image/png" && ct != "image/jpeg" {
		return nil, "", errors.New("screenshot must be image/png or image/jpeg")
	}
	if fh.Size > maxScreenshotBytes {
		return nil, "", errors.New("screenshot too large (max 3 MB)")
	}
	f, err := fh.Open()
	if err != nil {
		return nil, "", fmt.Errorf("open screenshot: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxScreenshotBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read screenshot: %w", err)
	}
	if len(data) > maxScreenshotBytes {
		return nil, "", errors.New("screenshot too large (max 3 MB)")
	}
	return data, ct, nil
}

// reportWriting is how what the app sends goes into a tracker's markdown:
// title, the report's title in the ticket's, which is no markdown; inline, a
// value within a line of ours (the username, a context cell, the app
// version); words, a manual report's text, the person's own;
// block, an automatic report's text, fenced so that a stack trace keeps its
// form. asSent writes them as they came, as before 16.C26, for OpenProject;
// gitLabWriting (16.C26) so that GitLab does not act on them.
type reportWriting struct {
	title  func(string) string
	inline func(string) string
	words  func(string) string
	block  func(string) string
}

// asSent writes what the app sends as it came.
var asSent = reportWriting{
	title:  func(s string) string { return s },
	inline: func(s string) string { return s },
	words:  func(s string) string { return s + "\n" },
	block:  func(s string) string { return "```\n" + s + "\n```\n" },
}

// feedbackSubject is the work package's subject (asSent.subject).
func feedbackSubject(rep *feedbackReport) string { return asSent.subject(rep) }

// feedbackDescription is the work package's text (asSent.description).
func feedbackDescription(username string, rep *feedbackReport, hasScreenshot bool) string {
	return asSent.description(username, rep, hasScreenshot)
}

// recurredComment is the work package's recurrence comment (asSent.comment).
func recurredComment(username string, rep *feedbackReport, count int) string {
	return asSent.comment(username, rep, count)
}

// subject builds "[source][kind] <title or first description
// line>", truncated to maxSubjectRunes so OpenProject's subject column
// stays scannable. Reports quote the URLs that failed, credentials
// included, so the subject, the description and the recurrence comment all
// go through redact.Text before they are filed.
func (w reportWriting) subject(rep *feedbackReport) string {
	head := strings.TrimSpace(rep.Title)
	if head == "" {
		head = strings.TrimSpace(strings.SplitN(rep.Description, "\n", 2)[0])
	}
	s := "[" + rep.Source + "][" + rep.Kind + "] " + w.title(redact.Text(head))
	if utf8.RuneCountInString(s) > maxSubjectRunes {
		runes := []rune(s)
		s = string(runes[:maxSubjectRunes-1]) + "…"
	}
	return s
}

// description renders the ticket's body: reporter line,
// sorted context table, then the description — fenced for machine
// reports (stack traces keep their formatting) and plain prose for
// manual ones.
func (w reportWriting) description(username string, rep *feedbackReport, hasScreenshot bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Reported by:** %s via %s (%s)\n\n", w.inline(username), rep.Source, rep.Kind)
	if len(rep.Context) > 0 {
		keys := make([]string, 0, len(rep.Context))
		for k := range rep.Context {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("| Context | Value |\n| --- | --- |\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "| %s | %s |\n", mdCell(w.inline(k)), mdCell(w.inline(rep.Context[k])))
		}
		b.WriteString("\n")
	}
	if rep.Kind == "manual" {
		b.WriteString(w.words(rep.Description))
	} else {
		b.WriteString(w.block(rep.Description))
	}
	if hasScreenshot {
		b.WriteString("\nScreenshot attached.\n")
	}
	return redact.Text(b.String())
}

// comment is the note appended to an existing ticket when its
// fingerprint recurs inside the dedup window.
func (w reportWriting) comment(username string, rep *feedbackReport, count int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Recurred** — reported by %s via %s (%s)", w.inline(username), rep.Source, rep.Kind)
	if v := appVersionFrom(rep.Context); v != "" {
		fmt.Fprintf(&b, ", app version %s", w.inline(v))
	}
	fmt.Fprintf(&b, ". Seen %d times total.", count)
	return redact.Text(b.String())
}

// appVersionFrom digs the app version out of the free-form context map.
// The clients aren't pinned to one key name, so try the likely ones.
func appVersionFrom(ctx map[string]string) string {
	for _, k := range []string{"appVersion", "app_version", "version"} {
		if v := ctx[k]; v != "" {
			return v
		}
	}
	return ""
}

// reporterName extracts preferred_username from the already-verified
// bearer so tickets read with a human name instead of a Keycloak sub
// UUID. This is a payload decode, NOT a verification — the auth
// middleware verified the token before the handler ran. Falls back to
// the subject when the claim is missing (e.g. stream-token auth paths
// or client-credential tokens).
func reporterName(r *http.Request, sub string) string {
	raw := bearerFrom(r)
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return sub
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return sub
	}
	var claims struct {
		PreferredUsername string `json:"preferred_username"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.PreferredUsername == "" {
		return sub
	}
	return claims.PreferredUsername
}

// mdCell makes a context key/value safe inside a markdown table cell —
// pipes would split the cell, newlines would break the row.
func mdCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
