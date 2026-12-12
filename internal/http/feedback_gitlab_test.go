package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"regexp"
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
	// project is the path, in lower case, of the project the call named, by
	// its path or by its id (byID); "" for none there.
	project string
	byID    bool
}

// fakeProject is a project of the fake GitLab: its numeric id, its last
// issue's number, and the issues no longer there.
type fakeProject struct {
	id   int64
	path string
	last int
	gone map[int]bool
}

// fakeGitLab is a GitLab with the project group/reports, and any other
// project added, which takes the token gitLabToken in PRIVATE-TOKEN alone
// (401 otherwise): it answers a project's id, opens issues numbered from a
// project's last+1 (7), uploads files and takes notes on issues, and keeps
// every request it is sent. A project is named by its path or its numeric
// id, which no other project has, also one made again at its path (remake).
// uploadStatus, issueStatus and noteStatus fail an upload, an issue or a
// note with that status.
type fakeGitLab struct {
	srv          *httptest.Server
	mu           sync.Mutex
	calls        []gitLabCall
	uploadStatus int
	issueStatus  int
	noteStatus   int
	projects     map[string]*fakeProject // by path, in lower case as GitLab takes it
	byID         map[int64]*fakeProject  // every project there is, by its id
	lastID       int64
}

func newFakeGitLab(t *testing.T) *fakeGitLab {
	t.Helper()
	g := &fakeGitLab{projects: map[string]*fakeProject{}, byID: map[int64]*fakeProject{}}
	g.project(gitLabProject)
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

// project is the project of that path, added with six issues where it is
// not there yet.
func (g *fakeGitLab) project(path string) *fakeProject {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.projects[strings.ToLower(path)]
	if p == nil {
		p = g.add(path)
	}
	return p
}

// remake deletes the project of that path and makes a new one there, of a
// new id, with six issues of its own.
func (g *fakeGitLab) remake(path string) *fakeProject {
	g.mu.Lock()
	defer g.mu.Unlock()
	if old := g.projects[strings.ToLower(path)]; old != nil {
		delete(g.byID, old.id)
	}
	return g.add(path)
}

// add makes a project at path, with g.mu held.
func (g *fakeGitLab) add(path string) *fakeProject {
	g.lastID++
	p := &fakeProject{id: g.lastID, path: strings.ToLower(path), last: 6, gone: map[int]bool{}}
	g.projects[p.path] = p
	g.byID[p.id] = p
	return p
}

func (g *fakeGitLab) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	defer g.mu.Unlock()
	segment, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/api/v4/projects/"), "/")
	path, _ := url.PathUnescape(segment)
	p := g.projects[strings.ToLower(path)]
	id, err := strconv.ParseInt(segment, 10, 64)
	byID := err == nil
	if byID {
		p = g.byID[id]
	}
	call := gitLabCall{r.Method, r.URL.EscapedPath(), r.URL.RawQuery,
		r.Header.Get("PRIVATE-TOKEN"), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body, "", byID}
	if p != nil {
		call.project = p.path
	}
	g.calls = append(g.calls, call)
	if r.Header.Get("PRIVATE-TOKEN") != gitLabToken {
		http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if p == nil {
		http.Error(w, `{"message":"404 Project Not Found"}`, http.StatusNotFound)
		return
	}
	rest = "/" + rest
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	issue, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rest, "/issues/"), "/notes"))
	switch {
	case r.Method == http.MethodGet && rest == "/":
		answer(http.StatusOK, map[string]any{"id": p.id, "path_with_namespace": p.path})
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
		p.last++
		answer(http.StatusCreated, map[string]any{"id": 1000 + p.last, "iid": p.last, "project_id": p.id,
			"web_url": g.srv.URL + "/" + p.path + "/-/issues/" + strconv.Itoa(p.last)})
	case issue > 0 && (issue > p.last || p.gone[issue]):
		http.Error(w, `{"message":"404 Not found"}`, http.StatusNotFound)
	case r.Method == http.MethodPost && rest == "/issues/"+strconv.Itoa(issue)+"/notes":
		if g.noteStatus != 0 {
			http.Error(w, upstreamText, g.noteStatus)
			return
		}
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

// answered is the JSON a report into GitLab was answered: its url is there,
// as the apps installed need it, and empty, as the apps never see which
// tracker a report went into.
func answered(t *testing.T, w *httptest.ResponseRecorder) (id int, duplicate bool) {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer %q: %v", w.Body, err)
	}
	if u, ok := out["url"].(string); !ok || u != "" {
		t.Errorf("the answer's url %#v, want \"\": %s", out["url"], w.Body)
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

// noteOf is the body of the note a call added.
func noteOf(t *testing.T, c gitLabCall) string {
	t.Helper()
	var in struct{ Body string }
	if err := json.Unmarshal(c.body, &in); err != nil {
		t.Fatalf("the note %q: %v", c.body, err)
	}
	return in.Body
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

// calledAs fails t unless calls are, in order, the methods and paths under
// the API of project that want lists, as "POST /issues": "GET " is the
// project's own; a call that named project by its numeric id is written
// with {id}, as "POST {id}/issues/7/notes"; and a call of another project,
// or of none there, with its path in brackets.
func calledAs(t *testing.T, what string, calls []gitLabCall, project string, want ...string) {
	t.Helper()
	var got []string
	for _, c := range calls {
		_, rest, _ := strings.Cut(strings.TrimPrefix(c.path, "/api/v4/projects/"), "/")
		if rest != "" {
			rest = "/" + rest
		}
		switch {
		case c.project != strings.ToLower(project):
			rest = "[" + c.path + "]"
		case c.byID:
			rest = "{id}" + rest
		}
		got = append(got, c.method+" "+rest)
	}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("%s: GitLab was sent %q, want %q", what, got, want)
	}
}

// 16.C26: with the Secret's kind gitlab, a report is an issue in the
// project, with the work package's subject and text and the labels report,
// the face and the way it came; its screenshot is then uploaded to the
// project and shown in the issue's first note. The answer has the issue's
// number and an empty url. The project's token goes in PRIVATE-TOKEN alone,
// the viewer's bearer to GitLab not at all, and neither is logged.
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
	calledAs(t, "a report", calls, gitLabProject, "POST /issues", "POST {id}/uploads", "POST {id}/issues/7/notes")
	if len(calls) != 3 {
		t.FailNow()
	}
	tokenOnlyInItsHeader(t, calls)

	title, desc, labels := issueOf(t, calls[0])
	if title != "[web][manual] The player froze" {
		t.Errorf("title %q", title)
	}
	want := "**Reported by:** ada via web (manual)\n\n| Context | Value |\n| --- | --- |\n| appVersion | 1.2.3 |\n| route | /title/i1 |\n\n" +
		"> It froze when the credits began.\n"
	if desc != want {
		t.Errorf("description\n%s\nwant\n%s", desc, want)
	}
	if labels != "report,web,manual" {
		t.Errorf("labels %q, want report,web,manual", labels)
	}

	_, params, err := mime.ParseMediaType(calls[1].contentType)
	if err != nil {
		t.Fatal(err)
	}
	part, err := multipart.NewReader(bytes.NewReader(calls[1].body), params["boundary"]).NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(part); part.FormName() != "file" || part.FileName() != "screenshot.png" ||
		part.Header.Get("Content-Type") != "image/png" || string(b) != "\x89PNG-the-picture" {
		t.Errorf("the upload: field %q, file %q, type %q, %q", part.FormName(), part.FileName(), part.Header.Get("Content-Type"), b)
	}
	if note := noteOf(t, calls[2]); note != gitLabMarkdown {
		t.Errorf("the first note %q, want the upload's markdown %q", note, gitLabMarkdown)
	}
	if strings.Contains(logged.String(), gitLabToken) || strings.Contains(logged.String(), "GitLab") {
		t.Errorf("logged %q", logged.String())
	}
}

// 16.C26: a screenshot GitLab does not take is left out: the issue, opened
// first, stays without it and without a note, and the upload's failure is
// logged once at WARN, as OpenProject's attachment's is, without the token.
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
	calledAs(t, "a report", calls, gitLabProject, "POST /issues", "POST {id}/uploads")
	tokenOnlyInItsHeader(t, calls)
	_, desc, labels := issueOf(t, calls[0])
	if strings.Contains(desc, "/uploads/") || strings.Contains(desc, "Screenshot") {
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
// not followed, and the token does not reach its target. Nothing is uploaded
// for an issue that was not opened.
func Test16C26AReportGitLabDoesNotTakeIsLeftToBeSentAgain(t *testing.T) {
	is := newIssuer(t)
	logged := logs(t)
	bearer := is.token(t, "viewer-1", "chino")
	const rep = `{"source":"mobile","kind":"manual","description":"Playback won't start"}`

	g := newFakeGitLab(t)
	g.issueStatus = http.StatusServiceUnavailable
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)
	if w := report(h, bearer, rep, true); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
		t.Errorf("a 503: %d %q, want 502 %q", w.Code, w.Body, errFeedback+"\n")
	}
	loggedOnce(t, "a 503", logged, `POST /api/v1/feedback: GitLab failed: "gitlab: create issue: 503`)
	calledAs(t, "a 503", g.took(), gitLabProject, "POST /issues")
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

// 16.C26: a GitLab that refuses the token (401, 403) or the project (404)
// when an issue is opened takes no report until someone gives it a new one,
// as a project access token expires within a year: the report is 502 as any
// failure, and "the tracker refused the token or the project" is logged at
// ERROR, once a minute at most, without the token. Any other failure is
// logged as before.
func Test16C26AGitLabThatRefusesItsTokenIsLoggedAtError(t *testing.T) {
	is := newIssuer(t)
	logged := levelled(t)
	bearer := is.token(t, "viewer-1", "chino")
	const rep = `{"source":"web","kind":"manual","description":"The player froze."}`
	const refusal = "POST /api/v1/feedback: the tracker (GitLab) refused the token or the project: "
	for _, c := range []struct {
		name string
		cfg  func(*config.Config, *fakeGitLab)
	}{
		{"a token GitLab does not take (401)", func(cfg *config.Config, _ *fakeGitLab) { cfg.OpenProjectToken = "an-expired-token" }},
		{"a token without the right (403)", func(_ *config.Config, g *fakeGitLab) { g.issueStatus = http.StatusForbidden }},
		{"a project not there (404)", func(cfg *config.Config, _ *fakeGitLab) { cfg.FeedbackProject = "group/gone" }},
	} {
		logged.Reset()
		g := newFakeGitLab(t)
		cfg := gitLabConfig(is, g.srv.URL)
		c.cfg(&cfg, g)
		h := gitLabRouter(t, cfg, nil)
		for i := range 3 {
			if w := report(h, bearer, rep, false); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
				t.Errorf("%s, report %d: %d %q, want 502 %q", c.name, i+1, w.Code, w.Body, errFeedback+"\n")
			}
		}
		loggedAt(t, logged, "ERROR", refusal)
		if lines := logged.lines(); len(lines) != 1 {
			t.Errorf("%s: logged %d lines for three reports, want 1: %q", c.name, len(lines), lines)
		}
		if strings.Contains(logged.String(), gitLabToken) || strings.Contains(logged.String(), "an-expired-token") {
			t.Errorf("%s: a token is in the log: %q", c.name, logged.String())
		}
	}
}

// 16.C26: a Secret of an unknown kind, or of the kind gitlab without its
// url, project or token, or with a url or a project that names no GitLab
// project, takes no reports: /api/config says features.feedback false, POST
// /api/v1/feedback answers 503 as without the Secret, GitLab is asked
// nothing, and chino-api says why once, at WARN, when it starts, by the keys'
// names and without their values. Without the Secret, and with the kind
// openproject or none, nothing is logged, as before.
func Test16C26ASecretThatNamesNoTrackerTakesNoReports(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	logged := levelled(t)
	bearer := is.token(t, "viewer-1", "chino")
	const badURL = "and its url (OPENPROJECT_URL) "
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
		{"a url of plain http", "gitlab", "http://gitlab.example.org", gitLabProject, gitLabToken, false,
			"bug reports are off: the Secret zaentrum-feedback is of the kind gitlab, " + badURL + "is not https (http only on localhost)"},
		{"a url of another scheme", "gitlab", "ftp://gitlab.example.org", gitLabProject, gitLabToken, false, badURL + "is not https"},
		{"no address", "gitlab", "gitlab.example.org/group", gitLabProject, gitLabToken, false, badURL + "is no address"},
		{"a url with a user", "gitlab", "https://someone:secret-word@gitlab.example.org", gitLabProject, gitLabToken, false,
			badURL + "names a user or a password"},
		{"a url with a query", "gitlab", "https://gitlab.example.org?private_token=x", gitLabProject, gitLabToken, false,
			badURL + "has a query or a fragment"},
		{"a url with a fragment", "gitlab", "https://gitlab.example.org#top", gitLabProject, gitLabToken, false,
			badURL + "has a query or a fragment"},
		{"the API's address", "gitlab", "https://gitlab.example.org/API/v4", gitLabProject, gitLabToken, false,
			badURL + "ends in /api/v4, which chino-api adds itself"},
		{"a project begun with /", "gitlab", g.srv.URL, "/" + gitLabProject, gitLabToken, false,
			"and its project (FEEDBACK_PROJECT) begins or ends with /"},
		{"a project ended with /", "gitlab", g.srv.URL, gitLabProject + "/", gitLabToken, false,
			"and its project (FEEDBACK_PROJECT) begins or ends with /"},
		{"no Secret", "", "https://openproject.example", "", "", false, ""},
		{"openproject without its kind", "", g.srv.URL, "", "a-token", true, ""},
		{"openproject", "openproject", g.srv.URL, "", "a-token", true, ""},
		{"gitlab", "gitlab", g.srv.URL, gitLabProject, gitLabToken, true, ""},
		{"gitlab over https, under a path", "gitlab", "https://example.org/gitlab", "42", gitLabToken, true, ""},
		{"gitlab on localhost", "gitlab", "http://localhost:8929", gitLabProject, gitLabToken, true, ""},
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
			for _, secret := range []string{gitLabToken, g.srv.URL, gitLabProject, "example.org", "secret-word", "private_token"} {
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

// actsInGitLab fails t where text, as GitLab would get it as markdown, holds
// what GitLab acts on: a line that begins with / (a quick action), @all not
// broken or an @ written as an HTML entity not escaped (a mention), an image
// of markdown (![) or of HTML (<img) not escaped.
func actsInGitLab(t *testing.T, what, text string) {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), "/") {
			t.Errorf("%s: a line begins with /: %q", what, l)
		}
	}
	mentions(t, what, text)
	if strings.Contains(text, "![") || regexp.MustCompile(`(^|[^\\])<img`).MatchString(text) {
		t.Errorf("%s: shows an image:\n%s", what, text)
	}
}

// mentions fails t where text mentions someone: @all not broken, or an @
// written as an HTML entity (&#64;, &#x40;, &commat;) as it is.
func mentions(t *testing.T, what, text string) {
	t.Helper()
	if strings.Contains(text, "@all") || strings.Contains(text, "@root") {
		t.Errorf("%s: mentions someone: %q", what, text)
	}
	if m := regexp.MustCompile(`(?i)(^|[^\\])&(#0*64;|#x0*40;|commat;)`).FindString(text); m != "" {
		t.Errorf("%s: an @ as an entity, %q: %q", what, m, text)
	}
}

// 16.C26: nothing the app sends acts in GitLab, in the title, the description
// or a recurrence's note: the person's words are quoted line by line, so no
// line begins with / and no quick action runs with the token's rights; an
// automatic report's text is fenced longer than any run of backticks in it,
// and quoted, so it cannot close the fence; a mention, of @all or of an @
// written as an HTML entity, is broken; an image, of markdown or of HTML, is
// escaped; a value of the context and the username are one line. The title,
// which GitLab does not read as markdown, is one line with its mentions
// broken, and shows no escape. What the person wrote is all there, and a
// credential in it is blanked as in OpenProject's.
func Test16C26WhatTheAppSendsDoesNotActInGitLab(t *testing.T) {
	is := newIssuer(t)
	g := newFakeGitLab(t)
	_ = logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), nil)
	bearer := is.tokenWith(t, "viewer-1", "chino", map[string]any{"preferred_username": "ada &#64;root\n/close"})
	const entities = "&#64;root &#x40;root &commat;root"

	manual, _ := json.Marshal(map[string]any{
		"source": "web", "kind": "manual", "title": "/close @all ![x](https://example.com/a.png) " + entities + "\n/label ~bug",
		"description": "It froze.\r\n/close\n@all please\n![x](https://example.com/a.png)\n<img src=https://example.com/b.png>\r/assign @someone\n" +
			entities,
		"context": map[string]string{"appVersion": "1.0\n/close @all", "@all": "![y](https://example.com/c.png)", "who": entities,
			"url": "/api/v1/items/i1/play/master.m3u8?stream=" + urlStreamToken + "&q=high"},
	})
	if w := report(h, bearer, string(manual), false); w.Code != http.StatusCreated {
		t.Fatalf("a manual report: %d %q", w.Code, w.Body)
	}
	calls := g.took()
	calledAs(t, "a manual report", calls, gitLabProject, "POST /issues")
	title, desc, _ := issueOf(t, calls[0])
	if want := "[web][manual] /close @\u200ball ![x](https://example.com/a.png) &\u200b#64;root &\u200b#x40;root &\u200bcommat;root /label ~bug"; title != want {
		t.Errorf("the title\n%q\nwant\n%q", title, want)
	}
	mentions(t, "the title", title)
	actsInGitLab(t, "the description", desc)
	noSecret(t, "the description", desc)
	for _, want := range []string{
		"**Reported by:** ada \\&#64;root /close via web (manual)\n",
		"| @\u200ball | \\!\\[y\\](https://example.com/c.png) |\n",
		"| appVersion | 1.0 /close @\u200ball |\n",
		"| url | /api/v1/items/i1/play/master.m3u8?stream=REDACTED\\&q=high |\n",
		"| who | \\&#64;root \\&#x40;root \\&commat;root |\n",
		"> It froze.\n> /close\n> @\u200ball please\n> \\!\\[x\\](https://example.com/a.png)\n> \\<img src=https://example.com/b.png>\n> /assign @\u200bsomeone\n" +
			"> \\&#64;root \\&#x40;root \\&commat;root\n",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description lacks %q:\n%s", want, desc)
		}
	}

	automatic, _ := json.Marshal(map[string]any{
		"source": "mobile", "kind": "crash", "title": "/close",
		"description": "TypeError\n```\n/close\n@all\n```\n![z](https://example.com/d.png)",
	})
	if w := report(h, bearer, string(automatic), false); w.Code != http.StatusCreated {
		t.Fatalf("an automatic report: %d %q", w.Code, w.Body)
	}
	calls = g.took()
	title, desc, _ = issueOf(t, calls[0])
	if title != "[mobile][crash] /close" {
		t.Errorf("the title %q", title)
	}
	// The fenced text shows an image only as code, which GitLab does not show.
	if want := "> ````\n> TypeError\n> ```\n> /close\n> @\u200ball\n> ```\n> ![z](https://example.com/d.png)\n> ````\n"; !strings.Contains(desc, want) {
		t.Errorf("the fenced text, want\n%s\nin\n%s", want, desc)
	}
	for _, l := range strings.Split(desc, "\n") {
		if strings.HasPrefix(l, "/") || strings.HasPrefix(l, "```") {
			t.Errorf("the description has a line %q outside the quote", l)
		}
	}

	note := gitLabWriting.comment("ada &#x40;root\n/close", &feedbackReport{Source: "web", Kind: "player",
		Context: map[string]string{"appVersion": "2.0\r\n/close @all ![x](https://example.com/a.png) &commat;root"}}, 2)
	actsInGitLab(t, "the note", note)
	if want := "**Recurred** — reported by ada \\&#x40;root /close via web (player), app version 2.0 /close @\u200ball \\!\\[x\\](https://example.com/a.png) \\&commat;root. Seen 2 times total."; note != want {
		t.Errorf("the note\n%q\nwant\n%q", note, want)
	}
}

// 16.C26, against Postgres: an automatic report of a failure seen within the
// window joins its issue as a note, "Recurred" with the count, written as
// the description is, and is answered 200 with the issue's number, as it
// joins its work package; where the issue is no longer there, a new one is
// opened and the fingerprint points at it.
func Test16C26ARecurrenceJoinsItsGitLabIssue(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	g := newFakeGitLab(t)
	_ = logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), st)
	bearer := is.tokenWith(t, "viewer-1", "chino", map[string]any{"preferred_username": "ada"})
	rep := `{"source":"mobile","kind":"error","title":"TypeError","description":"TypeError: x is undefined\n  at play","fingerprint":"` +
		strings.Repeat("ab", 32) + `","context":{"appVersion":"2.0.0\n/close @all &#64;root"}}`

	w := report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 7 || dup {
		t.Fatalf("first: %d #%d duplicate %v, want 201 #7", w.Code, id, dup)
	}
	calls := g.took()
	calledAs(t, "first", calls, gitLabProject, "POST /issues")
	title, desc, labels := issueOf(t, calls[0])
	if title != "[mobile][error] TypeError" || labels != "report,mobile,error" || !strings.Contains(desc, "> ```\n> TypeError: x is undefined\n>   at play\n> ```\n") {
		t.Errorf("first: title %q, labels %q, description\n%s", title, labels, desc)
	}

	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 7 || !dup {
		t.Errorf("again: %d #%d duplicate %v, want 200 #7, a duplicate", w.Code, id, dup)
	}
	calls = g.took()
	calledAs(t, "again", calls, gitLabProject, "GET ", "POST {id}/issues/7/notes")
	tokenOnlyInItsHeader(t, calls)
	note := noteOf(t, calls[len(calls)-1])
	actsInGitLab(t, "the note", note)
	if want := "**Recurred** — reported by ada via mobile (error), app version 2.0.0 /close @\u200ball \\&#64;root. Seen 2 times total."; note != want {
		t.Errorf("again: the note %q, want %q", note, want)
	}

	g.project(gitLabProject).gone[7] = true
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
	g.project(gitLabProject).last = 7 // GitLab's #7 is there, and is another report
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), st)
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 8 || dup {
		t.Errorf("after the switch: %d #%d duplicate %v, want 201 #8, a new issue", w.Code, id, dup)
	}
	calledAs(t, "after the switch", g.took(), gitLabProject, "POST /issues")
	if n := comments.Load(); n != 0 {
		t.Errorf("OpenProject was sent %d comments", n)
	}

	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 8 || !dup {
		t.Errorf("again: %d #%d duplicate %v, want 200 #8, a duplicate", w.Code, id, dup)
	}
	calledAs(t, "again", g.took(), gitLabProject, "GET ", "POST {id}/issues/8/notes")
}

// 16.C26, against Postgres: a failure filed as issue 7 of one GitLab project,
// then the same failure after the Secret named another project, which has a
// #7 of its own, is a new issue in the other project, not a note on its #7;
// the row then points at the new issue, and the next recurrence joins it. A
// project named in other case is the same project.
func Test16C26AfterASwitchOfGitLabProjectTheSameFailureIsANewIssue(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	_ = logs(t)
	bearer := is.token(t, "viewer-1", "chino")
	rep := `{"source":"tv","kind":"error","title":"Decoder","description":"MediaCodec failed","fingerprint":"` +
		strings.Repeat("ef", 32) + `"}`
	g := newFakeGitLab(t)
	other := g.project("group/other")
	other.last = 7 // the other project's #7 is another report

	w := report(gitLabRouter(t, gitLabConfig(is, g.srv.URL), st), bearer, rep, false)
	if id, _ := answered(t, w); w.Code != http.StatusCreated || id != 7 {
		t.Fatalf("into group/reports: %d #%d, want 201 #7", w.Code, id)
	}
	calledAs(t, "into group/reports", g.took(), gitLabProject, "POST /issues")

	cfg := gitLabConfig(is, g.srv.URL)
	cfg.FeedbackProject = "group/other"
	h := gitLabRouter(t, cfg, st)
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 8 || dup {
		t.Errorf("into group/other: %d #%d duplicate %v, want 201 #8, a new issue", w.Code, id, dup)
	}
	calledAs(t, "into group/other", g.took(), "group/other", "POST /issues")

	cfg.FeedbackProject = "Group/Other"
	w = report(gitLabRouter(t, cfg, st), bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 8 || !dup {
		t.Errorf("again, the project in other case: %d #%d duplicate %v, want 200 #8, a duplicate", w.Code, id, dup)
	}
	calledAs(t, "again", g.took(), "Group/Other", "GET ", "POST {id}/issues/8/notes")
}

// 16.C26, against Postgres: a GitLab that refuses the token on a
// recurrence's note (401, an expired token; 403, a token without the right)
// is logged at ERROR, once a minute at most, as on a new issue, and the
// report is 502; a 404 there is still an issue no longer there, and opens a
// new one.
func Test16C26ATokenRefusedOnARecurrenceIsLoggedAtError(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	logged := levelled(t)
	bearer := is.token(t, "viewer-1", "chino")
	for i, c := range []struct {
		name  string
		cfg   func(*config.Config, *fakeGitLab)
		calls []string
	}{
		// The expired token is refused at the first call, the project's id.
		{"an expired token (401)", func(cfg *config.Config, _ *fakeGitLab) { cfg.OpenProjectToken = "an-expired-token" },
			[]string{"GET ", "GET "}},
		{"a token without the right (403)", func(_ *config.Config, g *fakeGitLab) { g.noteStatus = http.StatusForbidden },
			[]string{"GET ", "POST {id}/issues/7/notes", "GET ", "POST {id}/issues/7/notes"}},
	} {
		rep := `{"source":"web","kind":"error","title":"TypeError","description":"TypeError","fingerprint":"` +
			strings.Repeat(strconv.Itoa(i), 64) + `"}`
		g := newFakeGitLab(t)
		if w := report(gitLabRouter(t, gitLabConfig(is, g.srv.URL), st), bearer, rep, false); w.Code != http.StatusCreated {
			t.Fatalf("%s: the first report %d %q", c.name, w.Code, w.Body)
		}
		g.took()
		logged.Reset()
		cfg := gitLabConfig(is, g.srv.URL)
		c.cfg(&cfg, g)
		h := gitLabRouter(t, cfg, st)
		for range 2 {
			if w := report(h, bearer, rep, false); w.Code != http.StatusBadGateway || w.Body.String() != errFeedback+"\n" {
				t.Errorf("%s: a recurrence %d %q, want 502", c.name, w.Code, w.Body)
			}
		}
		calledAs(t, c.name, g.took(), gitLabProject, c.calls...)
		loggedAt(t, logged, "ERROR", "POST /api/v1/feedback: the tracker (GitLab) refused the token or the project: ")
		if lines := logged.lines(); len(lines) != 1 {
			t.Errorf("%s: logged %d lines for two recurrences, want 1: %q", c.name, len(lines), lines)
		}
		if strings.Contains(logged.String(), gitLabToken) || strings.Contains(logged.String(), "an-expired-token") {
			t.Errorf("%s: a token is in the log: %q", c.name, logged.String())
		}
	}
}

// Against Postgres: a project deleted and made again at the same path starts
// its issue numbers again, and its #7 is another report. A recurrence of a
// failure filed as #7 of the project before is a new issue in the project
// now, not a note on its #7: the row keeps the numeric id of the project the
// issue was filed in, and joins only an issue of the project of that id. The
// row then points at the new issue, and the next recurrence joins it, its
// note sent to the project by its id. A row that keeps no id, filed before
// the id was kept, opens a new issue too.
func TestARecurrenceJoinsItsIssueOnlyInTheProjectItWasFiledIn(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	g := newFakeGitLab(t)
	_ = logs(t)
	h := gitLabRouter(t, gitLabConfig(is, g.srv.URL), st)
	bearer := is.token(t, "viewer-1", "chino")
	fingerprint := strings.Repeat("9a", 32)
	rep := `{"source":"web","kind":"error","title":"TypeError","description":"TypeError","fingerprint":"` + fingerprint + `"}`

	if id, dup := answered(t, report(h, bearer, rep, false)); id != 7 || dup {
		t.Fatalf("first: #%d duplicate %v, want #7", id, dup)
	}
	g.took()
	before := g.project(gitLabProject)
	again := g.remake(gitLabProject)
	again.last = 7 // the new project's #7 is another report
	w := report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 8 || dup {
		t.Errorf("after the project was made again: %d #%d duplicate %v, want 201 #8, a new issue", w.Code, id, dup)
	}
	calledAs(t, "after the project was made again", g.took(), gitLabProject, "GET ", "POST /issues")

	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusOK || id != 8 || !dup {
		t.Errorf("again: %d #%d duplicate %v, want 200 #8, a duplicate", w.Code, id, dup)
	}
	calls := g.took()
	calledAs(t, "again", calls, gitLabProject, "GET ", "POST {id}/issues/8/notes")
	if last := calls[len(calls)-1]; last.path != "/api/v4/projects/"+strconv.FormatInt(again.id, 10)+"/issues/8/notes" || again.id == before.id {
		t.Errorf("the note went to %s, want the project of id %d (the one before was %d)", last.path, again.id, before.id)
	}

	// A row that keeps no project's id, as one filed before it was kept.
	if err := st.UpsertFeedbackReport(context.Background(), fingerprint, gitLabIdentity(g.srv.URL, gitLabProject), 8, 0); err != nil {
		t.Fatal(err)
	}
	w = report(h, bearer, rep, false)
	if id, dup := answered(t, w); w.Code != http.StatusCreated || id != 9 || dup {
		t.Errorf("a row without the project's id: %d #%d duplicate %v, want 201 #9, a new issue", w.Code, id, dup)
	}
	calledAs(t, "a row without the project's id", g.took(), gitLabProject, "GET ", "POST /issues")
}
