package http

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// The fake GitLab's project, the token it takes, and the markdown it gives
// an upload.
const (
	gitLabToken       = "a-project-access-token"
	gitLabProject     = "group/reports"
	gitLabProjectPath = "/api/v4/projects/group%2Freports"
	gitLabMarkdown    = "![screenshot.png](/uploads/0123456789abcdef/screenshot.png)"
)

// gitLabCall is a request the fake GitLab was sent.
type gitLabCall struct {
	method, path, query  string // the path as sent, escaped
	token, authorization string // PRIVATE-TOKEN, Authorization
	contentType          string
	body                 []byte
}

// fakeGitLab is a GitLab with the project group/reports, which takes the
// token gitLabToken in PRIVATE-TOKEN alone: it uploads files, opens issues
// numbered from last+1 (7), takes notes on them, and keeps every request it
// is sent. uploadStatus and issueStatus fail an upload or an
// issue with that status; an issue in gone is no longer there.
type fakeGitLab struct {
	srv          *httptest.Server
	mu           sync.Mutex
	calls        []gitLabCall
	uploadStatus int
	issueStatus  int
	gone         map[int]bool
	last         int
}

func newFakeGitLab(t *testing.T) *fakeGitLab {
	t.Helper()
	g := &fakeGitLab{gone: map[int]bool{}, last: 6}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitLab) issueURL(iid int) string {
	return g.srv.URL + "/group/reports/-/issues/" + strconv.Itoa(iid)
}

func (g *fakeGitLab) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, gitLabCall{r.Method, r.URL.EscapedPath(), r.URL.RawQuery,
		r.Header.Get("PRIVATE-TOKEN"), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body})
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), gitLabProjectPath)
	if !ok || r.Header.Get("PRIVATE-TOKEN") != gitLabToken {
		http.Error(w, `{"message":"404 Project Not Found"}`, http.StatusNotFound)
		return
	}
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	issue, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rest, "/issues/"), "/notes"))
	switch {
	case r.Method == http.MethodPost && rest == "/uploads":
		if g.uploadStatus != 0 {
			http.Error(w, upstreamText, g.uploadStatus)
			return
		}
		answer(http.StatusCreated, map[string]any{"alt": "screenshot.png", "url": "/uploads/0123456789abcdef/screenshot.png", "markdown": gitLabMarkdown})
	case r.Method == http.MethodPost && rest == "/issues":
		if g.issueStatus != 0 {
			http.Error(w, upstreamText, g.issueStatus)
			return
		}
		g.last++
		answer(http.StatusCreated, map[string]any{"id": 1000 + g.last, "iid": g.last, "web_url": g.issueURL(g.last)})
	case issue > 0 && (issue > g.last || g.gone[issue]):
		http.Error(w, `{"message":"404 Not found"}`, http.StatusNotFound)
	case r.Method == http.MethodPost && rest == "/issues/"+strconv.Itoa(issue)+"/notes":
		answer(http.StatusCreated, map[string]any{"id": 1, "body": "…"})
	default:
		http.Error(w, `{"message":"404 Not found"}`, http.StatusNotFound)
	}
}

// took is what the fake GitLab was sent since it last said, and forgets it.
func (g *fakeGitLab) took() []gitLabCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	calls := g.calls
	g.calls = nil
	return calls
}

// gitLabConfig is chino-api's configuration with the Secret
// zaentrum-feedback of the kind gitlab at url.
func gitLabConfig(is *issuer, url string) config.Config {
	return config.Config{
		OIDCIssuer: is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: "http://katalog-api.invalid", StreamBaseURL: "http://chino-stream.invalid",
		ArtworkBaseURL: "http://katalog-manager.invalid", StreamSigningKey: signingKey,
		FeedbackKind: "gitlab", OpenProjectURL: url, FeedbackProject: gitLabProject, OpenProjectToken: gitLabToken,
	}
}

func gitLabRouter(t *testing.T, cfg config.Config, st *store.Store) http.Handler {
	t.Helper()
	h, err := NewRouter(cfg, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// report posts the report JSON to POST /api/v1/feedback with bearer, and a
// PNG screenshot where withShot.
func report(h http.Handler, bearer, rep string, withShot bool) *httptest.ResponseRecorder {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("report", rep)
	if withShot {
		part, _ := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="screenshot"; filename="s.png"`},
			"Content-Type": {"image/png"}})
		_, _ = io.WriteString(part, "\x89PNG-the-picture")
	}
	_ = form.Close()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/feedback", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// answered is the JSON a report into GitLab was answered, which has no url:
// the apps never see which tracker a report went into.
func answered(t *testing.T, w *httptest.ResponseRecorder) (id int, duplicate bool) {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer %q: %v", w.Body, err)
	}
	if u, ok := out["url"]; ok {
		t.Errorf("the answer names the issue's address %v: %s", u, w.Body)
	}
	n, _ := out["id"].(float64)
	dup, _ := out["duplicate"].(bool)
	return int(n), dup
}

// issueOf is the issue a call opened: its title, description and labels.
func issueOf(t *testing.T, c gitLabCall) (title, description, labels string) {
	t.Helper()
	var in struct{ Title, Description, Labels string }
	if err := json.Unmarshal(c.body, &in); err != nil {
		t.Fatalf("the issue %q: %v", c.body, err)
	}
	return in.Title, in.Description, in.Labels
}

// tokenOnlyInItsHeader fails t unless every call carried the project's token
// in PRIVATE-TOKEN and nowhere else: not in its path or query, not as an
// Authorization, which carries no viewer's bearer either.
func tokenOnlyInItsHeader(t *testing.T, calls []gitLabCall) {
	t.Helper()
	for _, c := range calls {
		if c.token != gitLabToken {
			t.Errorf("%s %s: PRIVATE-TOKEN %q", c.method, c.path, c.token)
		}
		if c.authorization != "" {
			t.Errorf("%s %s: an Authorization went with it", c.method, c.path)
		}
		if strings.Contains(c.path+"?"+c.query, gitLabToken) || strings.Contains(c.query, "token") {
			t.Errorf("%s %s?%s: the token in the address", c.method, c.path, c.query)
		}
	}
}

// 16.C26: with the Secret's kind gitlab, a report is an issue in the
// project: the screenshot uploaded to the project first, then the issue,
// with the work package's subject and text, the upload's markdown shown in
// the text in place of "Screenshot attached.", and the labels report, the
// face and the way it came. The answer has the issue's number and no url.
// The project's token goes in PRIVATE-TOKEN alone, the viewer's bearer to
// GitLab not at all, and neither is logged.
func Test16C26AReportBecomesAnIssueInTheGitLabProject(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	logged := logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)
	bearer := is.tokenWith(t, "viewer-1", "chino", map[string]any{"preferred_username": "ada"})

	w := report(h, bearer, `{"source":"web","kind":"manual","title":"The player froze","description":"It froze when the credits began.","context":{"appVersion":"1.2.3","route":"/title/i1"}}`, true)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %q, want 201", w.Code, w.Body)
	}
	if id, dup := answered(t, w); id != 7 || dup {
		t.Errorf("answered #%d duplicate %v, want #7, not a duplicate", id, dup)
	}
	calls := g.took()
	if len(calls) != 2 || calls[0].method != http.MethodPost || calls[0].path != gitLabProjectPath+"/uploads" ||
		calls[1].method != http.MethodPost || calls[1].path != gitLabProjectPath+"/issues" {
		t.Fatalf("GitLab was sent %d calls, want the upload, then the issue: %+v", len(calls), calls)
	}
	tokenOnlyInItsHeader(t, calls)

	_, params, err := mime.ParseMediaType(calls[0].contentType)
	if err != nil {
		t.Fatal(err)
	}
	part, err := multipart.NewReader(bytes.NewReader(calls[0].body), params["boundary"]).NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(part); part.FormName() != "file" || part.FileName() != "screenshot.png" ||
		part.Header.Get("Content-Type") != "image/png" || string(b) != "\x89PNG-the-picture" {
		t.Errorf("the upload: field %q, file %q, type %q, %q", part.FormName(), part.FileName(), part.Header.Get("Content-Type"), b)
	}

	title, desc, labels := issueOf(t, calls[1])
	if title != "[web][manual] The player froze" {
		t.Errorf("title %q", title)
	}
	rep := &feedbackReport{Source: "web", Kind: "manual", Title: "The player froze", Description: "It froze when the credits began.",
		Context: map[string]string{"appVersion": "1.2.3", "route": "/title/i1"}}
	if want := feedbackDescription("ada", rep, false) + "\n" + gitLabMarkdown + "\n"; desc != want {
		t.Errorf("description\n%s\nwant\n%s", desc, want)
	}
	for _, want := range []string{"**Reported by:** ada via web (manual)", "| appVersion | 1.2.3 |", "It froze when the credits began."} {
		if !strings.Contains(desc, want) {
			t.Errorf("description lacks %q:\n%s", want, desc)
		}
	}
	if strings.Contains(desc, "Screenshot attached.") {
		t.Errorf("description says the screenshot is attached:\n%s", desc)
	}
	if labels != "report,web,manual" {
		t.Errorf("labels %q, want report,web,manual", labels)
	}
	if strings.Contains(logged.String(), gitLabToken) || strings.Contains(logged.String(), "GitLab") {
		t.Errorf("logged %q", logged.String())
	}
}

// 16.C26: a screenshot GitLab does not take is left out: the issue is opened
// all the same, without the screenshot and without saying one is there, and
// the upload's failure is logged once at WARN, as OpenProject's attachment's
// is, without the token.
func Test16C26AScreenshotGitLabDoesNotTakeIsLeftOut(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	g.uploadStatus = http.StatusInternalServerError
	logged := levelled(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)

	w := report(h, is.token(t, "viewer-1", "chino"), `{"source":"tv","kind":"manual","description":"The app is slow"}`, true)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %q, want 201", w.Code, w.Body)
	}
	if id, _ := answered(t, w); id != 7 {
		t.Errorf("answered #%d, want #7", id)
	}
	calls := g.took()
	if len(calls) != 2 || calls[1].path != gitLabProjectPath+"/issues" {
		t.Fatalf("GitLab was sent %+v, want the upload, then the issue", calls)
	}
	tokenOnlyInItsHeader(t, calls)
	_, desc, labels := issueOf(t, calls[1])
	if strings.Contains(desc, "![") || strings.Contains(desc, "/uploads/") || strings.Contains(desc, "Screenshot") {
		t.Errorf("description names a screenshot:\n%s", desc)
	}
	if labels != "report,tv,manual" {
		t.Errorf("labels %q", labels)
	}
	loggedAt(t, logged, "WARN", "POST /api/v1/feedback: GitLab failed (the screenshot of issue 7, filed without it): ")
	if strings.Contains(logged.String(), gitLabToken) {
		t.Errorf("the token is in the log: %q", logged.String())
	}
}

// 16.C26: a GitLab that fails a report, answers none, or redirects it, is
// answered as OpenProject is: 502 "bug reports unavailable", the failure
// logged once without the token, and nothing kept, so that the app sends the
// report again; sent again once GitLab answers, it is filed. A redirect is
// not followed, and the token does not reach its target.
func Test16C26AReportGitLabDoesNotTakeIsLeftToBeSentAgain(t *testing.T) {
	is := newIssuer(t)
	logged := logs(t)
	bearer := is.token(t, "viewer-1", "chino")
	const rep = `{"source":"mobile","kind":"manual","description":"Playback won't start"}`

	g := newFakeGitLab(t)
	g.issueStatus = http.StatusServiceUnavailable
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)
	if w := report(h, bearer, rep, false); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
		t.Errorf("a 503: %d %q, want 502 %q", w.Code, w.Body, errFeedback+"\n")
	}
	loggedOnce(t, "a 503", logged, `POST /api/v1/feedback: GitLab failed: "gitlab: create issue: 503`)
	g.issueStatus = 0
	logged.Reset()
	if w := report(h, bearer, rep, false); w.Code != http.StatusCreated {
		t.Errorf("sent again: %d %q, want 201", w.Code, w.Body)
	}
	if lines := logged.lines(); len(lines) != 0 {
		t.Errorf("sent again: logged %q", lines)
	}
	tokenOnlyInItsHeader(t, g.took())

	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(silent.Close)
	logged.Reset()
	h = gitLabRouter(t, gitLabConfig(is, silent.URL), nil)
	if w := report(h, bearer, rep, false); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
		t.Errorf("no answer: %d %q, want 502 %q", w.Code, w.Body, errFeedback+"\n")
	}
	loggedOnce(t, "no answer", logged, `POST /api/v1/feedback: GitLab failed: "gitlab: create issue: `)

	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"iid":1,"web_url":"x"}`)
	}))
	t.Cleanup(target.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)
	logged.Reset()
	h = gitLabRouter(t, gitLabConfig(is, redirecting.URL), nil)
	if w := report(h, bearer, rep, false); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
		t.Errorf("a redirect: %d %q, want 502 %q", w.Code, w.Body, errFeedback+"\n")
	}
	loggedOnce(t, "a redirect", logged, `POST /api/v1/feedback: GitLab failed: "gitlab: create issue: 307`)
	if n := reached.Load(); n != 0 {
		t.Errorf("the redirect's target was asked %d times", n)
	}
	if strings.Contains(logged.String(), gitLabToken) {
		t.Errorf("the token is in the log: %q", logged.String())
	}
}

// 16.C26: a Secret of an unknown kind, or of the kind gitlab without its
// url, project or token, takes no reports: /api/config says
// features.feedback false, POST /api/v1/feedback answers 503 as without the
// Secret, GitLab is asked nothing, and chino-api says why once, at WARN, when
// it starts, by the keys' names and without their values. Without the Secret,
// and with the kind openproject or none, nothing is logged, as before.
func Test16C26ASecretThatNamesNoTrackerTakesNoReports(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	logged := levelled(t)
	bearer := is.token(t, "viewer-1", "chino")
	for _, c := range []struct {
		name                      string
		kind, url, project, token string
		on                        bool
		why                       string
	}{
		{"an unknown kind", "jira", g.srv.URL, gitLabProject, gitLabToken, false,
			"bug reports are off: the kind of the Secret zaentrum-feedback (FEEDBACK_KIND) is neither openproject nor gitlab"},
		{"a kind in capitals", "GitLab", g.srv.URL, gitLabProject, gitLabToken, false, "is neither openproject nor gitlab"},
		{"gitlab without its url", "gitlab", "", gitLabProject, gitLabToken, false,
			"bug reports are off: the Secret zaentrum-feedback is of the kind gitlab, which needs url, project and token, and has no url (OPENPROJECT_URL)"},
		{"gitlab without its project", "gitlab", g.srv.URL, " ", gitLabToken, false, "and has no project (FEEDBACK_PROJECT)"},
		{"gitlab without its token", "gitlab", g.srv.URL, gitLabProject, "", false, "and has no token (OPENPROJECT_TOKEN)"},
		{"gitlab without any key", "gitlab", "", "", "", false,
			"and has no url (OPENPROJECT_URL), no project (FEEDBACK_PROJECT), no token (OPENPROJECT_TOKEN)"},
		{"no Secret", "", "https://openproject.example", "", "", false, ""},
		{"openproject without its kind", "", g.srv.URL, "", "a-token", true, ""},
		{"openproject", "openproject", g.srv.URL, "", "a-token", true, ""},
		{"gitlab", "gitlab", g.srv.URL, gitLabProject, gitLabToken, true, ""},
	} {
		logged.Reset()
		cfg := gitLabConfig(is, c.url)
		cfg.FeedbackKind, cfg.FeedbackProject, cfg.OpenProjectToken = c.kind, c.project, c.token
		h := gitLabRouter(t, cfg, nil)
		for range 2 {
			w := do(h, http.MethodGet, "/api/config", nil)
			var doc struct {
				Features map[string]bool `json:"features"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if got, ok := doc.Features["feedback"]; !ok || got != c.on {
				t.Errorf("%s: features.feedback %v (present %v), want %v", c.name, got, ok, c.on)
			}
		}
		lines := logged.lines()
		if c.why == "" {
			if len(lines) != 0 {
				t.Errorf("%s: logged %q, want nothing", c.name, lines)
			}
		} else {
			loggedAt(t, logged, "WARN", c.why)
			if len(lines) != 1 {
				t.Errorf("%s: logged %d lines, want 1: %q", c.name, len(lines), lines)
			}
			for _, secret := range []string{gitLabToken, g.srv.URL, gitLabProject} {
				if strings.Contains(logged.String(), secret) {
					t.Errorf("%s: the log carries the value %q: %q", c.name, secret, logged.String())
				}
			}
		}
		if c.on {
			continue
		}
		if w := report(h, bearer, `{"source":"web","kind":"manual","description":"The player froze."}`, false); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: a report %d %q, want 503", c.name, w.Code, w.Body)
		}
		if calls := g.took(); len(calls) != 0 {
			t.Errorf("%s: GitLab was asked %+v", c.name, calls)
		}
	}
}

// 16.C26: the limit on reports holds for the kind gitlab as for OpenProject:
// a person's sixth report in ten minutes is 429, and GitLab is not asked.
func Test16C26TheRateLimitHoldsForGitLab(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	_ = logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)
	bearer := is.token(t, "viewer-1", "chino")
	for i := 1; i <= feedbackRateLimit; i++ {
		if w := report(h, bearer, `{"source":"web","kind":"manual","description":"The player froze."}`, false); w.Code != http.StatusCreated {
			t.Fatalf("report %d: %d %q, want 201", i, w.Code, w.Body)
		}
	}
	g.took()
	if w := report(h, bearer, `{"source":"web","kind":"manual","description":"The player froze."}`, false); w.Code != http.StatusTooManyRequests {
		t.Errorf("report %d: %d %q, want 429", feedbackRateLimit+1, w.Code, w.Body)
	}
	if calls := g.took(); len(calls) != 0 {
		t.Errorf("GitLab was asked %+v", calls)
	}
	if w := report(h, is.token(t, "viewer-2", "chino"), `{"source":"web","kind":"manual","description":"The player froze."}`, false); w.Code != http.StatusCreated {
		t.Errorf("another person's report: %d %q, want 201", w.Code, w.Body)
	}
}

// 16.C26, against Postgres: an automatic report of a failure seen within the
// window joins its issue as a note, "Recurred" with the count, and is
// answered 200 with the issue's number, as it joins its work package; where
// the issue is no longer there, a new one is opened and the fingerprint
// points at it.
func Test16C26ARecurrenceJoinsItsGitLabIssue(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	g := newFakeGitLab(t)
	_ = logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), st)
	bearer := is.tokenWith(t, "viewer-1", "chino", map[string]any{"preferred_username": "ada"})
	rep := `{"source":"mobile","kind":"error","title":"TypeError","description":"TypeError: x is undefined\n  at play","fingerprint":"` +
		strings.Repeat("ab", 32) + `","context":{"appVersion":"2.0.0"}}`

	w := report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 7 || dup {
		t.Fatalf("first: %d #%d duplicate %v, want 201 #7", w.Code, id, dup)
	}
	calls := g.took()
	if len(calls) != 1 {
		t.Fatalf("first: GitLab was sent %+v", calls)
	}
	title, desc, labels := issueOf(t, calls[0])
	if title != "[mobile][error] TypeError" || labels != "report,mobile,error" || !strings.Contains(desc, "```\nTypeError: x is undefined\n  at play\n```") {
		t.Errorf("first: title %q, labels %q, description\n%s", title, labels, desc)
	}

	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 7 || !dup {
		t.Errorf("again: %d #%d duplicate %v, want 200 #7, a duplicate", w.Code, id, dup)
	}
	calls = g.took()
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != gitLabProjectPath+"/issues/7/notes" {
		t.Fatalf("again: GitLab was sent %+v, want a note on #7", calls)
	}
	tokenOnlyInItsHeader(t, calls)
	var note struct{ Body string }
	_ = json.Unmarshal(calls[0].body, &note)
	if !strings.HasPrefix(note.Body, "**Recurred** — reported by ada via mobile (error), app version 2.0.0") ||
		!strings.Contains(note.Body, "Seen 2 times total.") {
		t.Errorf("again: the note %q", note.Body)
	}

	g.mu.Lock()
	g.gone[7] = true
	g.mu.Unlock()
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 8 || dup {
		t.Errorf("its issue gone: %d #%d duplicate %v, want 201 #8", w.Code, id, dup)
	}
	g.took()
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 8 || !dup {
		t.Errorf("after: %d #%d duplicate %v, want 200 #8, a duplicate", w.Code, id, dup)
	}
}

// 16.C26, against Postgres: a failure filed in OpenProject as work package 7,
// then the same failure after the Secret's kind went to gitlab, is a new
// GitLab issue, not a note on GitLab's #7, which is another report; the row
// then points at the new issue, and the next recurrence joins it. The answer
// from OpenProject still names the work package's address, GitLab's none.
func Test16C26AfterASwitchToGitLabTheSameFailureIsANewIssue(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	_ = logs(t)
	bearer := is.token(t, "viewer-1", "chino")
	rep := `{"source":"web","kind":"player","title":"fragLoadError","description":"fragLoadError on segment 3","fingerprint":"` +
		strings.Repeat("cd", 32) + `"}`

	var comments atomic.Int32
	op := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activities") {
			comments.Add(1)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
	}))
	t.Cleanup(op.Close)
	opCfg := gitLabConfig(is, op.URL)
	opCfg.FeedbackKind, opCfg.FeedbackProject, opCfg.OpenProjectToken = "", "", "a-token"
	opCfg.OpenProjectProjectID, opCfg.OpenProjectBugTypeID = 1, 1
	w := report(gitLabRouter(t, opCfg, st), bearer, rep, false)
	var out struct {
		ID  int    `json:"id"`
		URL string `json:"url"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != http.StatusCreated || out.ID != 7 || out.URL != op.URL+"/work_packages/7" {
		t.Fatalf("into OpenProject: %d %s, want 201 work package 7 with its address", w.Code, w.Body)
	}

	g := newFakeGitLab(t)
	g.last = 7 // GitLab's #7 is there, and is another report
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), st)
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 8 || dup {
		t.Errorf("after the switch: %d #%d duplicate %v, want 201 #8, a new issue", w.Code, id, dup)
	}
	if calls := g.took(); len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != gitLabProjectPath+"/issues" {
		t.Errorf("after the switch: GitLab was sent %+v, want one new issue and no note", calls)
	}
	if n := comments.Load(); n != 0 {
		t.Errorf("OpenProject was sent %d comments", n)
	}

	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 8 || !dup {
		t.Errorf("again: %d #%d duplicate %v, want 200 #8, a duplicate", w.Code, id, dup)
	}
	if calls := g.took(); len(calls) != 1 || calls[0].path != gitLabProjectPath+"/issues/8/notes" {
		t.Errorf("again: GitLab was sent %+v, want a note on #8", calls)
	}
}
