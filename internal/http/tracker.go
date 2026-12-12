package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/gitlab"
	"github.com/zaentrum/chino-api/internal/openproject"
)

// tracker is where POST /api/v1/feedback files a report (16.C26): a work
// package in an OpenProject project, or an issue in a GitLab project, as the
// kind of the Secret zaentrum-feedback says. The handler, its limits and the
// window in which a recurrence joins its ticket are the same for both.
type tracker interface {
	// identity is which tracker it is, as the dedup row keeps it: a
	// recurrence joins only a ticket filed in the same one.
	// config.FeedbackOpenProject for OpenProject, as every row of before
	// 16.C26 says; for GitLab, its address and project (gitLabIdentity).
	identity() string
	// names are the tracker's and its ticket's, as the log says them.
	names() (tracker, ticket string)
	// file opens a ticket for the report rep of username, with its screenshot
	// where there is one. An address of "" is one the apps are not told: the
	// report's answer then has no url.
	file(ctx context.Context, username string, rep *feedbackReport, shot screenshot) (opened, error)
	// recur adds a note that the report rep of username recurred, seen count
	// times, to ticket id, filed in the GitLab project of the numeric id
	// project (0 for OpenProject's, which has none), and answers its
	// address, "" as file does; errTicketGone where the ticket is no longer
	// there, or no longer in the project the tracker names.
	recur(ctx context.Context, id int, project int64, username string, rep *feedbackReport, count int) (string, error)
}

// screenshot is a report's screenshot: nil data without one.
type screenshot struct {
	data        []byte
	contentType string // image/png or image/jpeg
}

// ext is the screenshot's file extension.
func (s screenshot) ext() string {
	if s.contentType == "image/png" {
		return "png"
	}
	return "jpg"
}

// opened is a ticket a tracker opened: its number, its address, the numeric
// id of the GitLab project it is in (0 for OpenProject), and shotErr, the
// screenshot the tracker did not take, the ticket filed without it.
type opened struct {
	id      int
	url     string
	project int64
	shotErr error
}

// errTicketGone is a recurrence's ticket that is no longer there (deleted in
// the tracker), or is not in the project the tracker names now (one made
// again at its path): the handler opens a new one.
var errTicketGone = errors.New("the ticket is no longer there")

// refused is a tracker's refusal of its token or its project, err its
// answer: the handler logs it at ERROR, at most once a minute.
type refused struct{ err error }

func (e refused) Error() string { return e.err.Error() }
func (e refused) Unwrap() error { return e.err }

// feedbackSetting says whether bug reports can be filed, and, where the
// Secret zaentrum-feedback names a tracker they cannot be filed into, why,
// in its keys' names and never their values. The kind openproject, or none,
// takes them with a token, as before 16.C26; the kind gitlab with url,
// project and token; any other kind takes none.
func feedbackSetting(cfg config.Config) (on bool, why string) {
	switch cfg.FeedbackKind {
	case "", config.FeedbackOpenProject:
		return strings.TrimSpace(cfg.OpenProjectToken) != "", ""
	case config.FeedbackGitLab:
		var missing []string
		if cfg.OpenProjectURL == "" {
			missing = append(missing, "no url (OPENPROJECT_URL)")
		}
		if strings.TrimSpace(cfg.FeedbackProject) == "" {
			missing = append(missing, "no project (FEEDBACK_PROJECT)")
		}
		if strings.TrimSpace(cfg.OpenProjectToken) == "" {
			missing = append(missing, "no token (OPENPROJECT_TOKEN)")
		}
		if len(missing) > 0 {
			return false, "the Secret zaentrum-feedback is of the kind gitlab, which needs url, project and token, and has " +
				strings.Join(missing, ", ")
		}
		if fault := gitLabAddressFault(cfg.OpenProjectURL); fault != "" {
			return false, "the Secret zaentrum-feedback is of the kind gitlab, and its url (OPENPROJECT_URL) " + fault
		}
		if p := strings.TrimSpace(cfg.FeedbackProject); strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
			return false, "the Secret zaentrum-feedback is of the kind gitlab, and its project (FEEDBACK_PROJECT) begins or ends with /"
		}
		return true, ""
	default:
		return false, "the kind of the Secret zaentrum-feedback (FEEDBACK_KIND) is neither openproject nor gitlab"
	}
}

// gitLabAddressFault says what keeps raw from being a GitLab's address, in
// words that never quote it: "" for an https address (http only on
// localhost, for a test) without a user, a query or a fragment, which does
// not end in /api/v4, as chino-api adds that itself.
func gitLabAddressFault(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "":
		return "is no address"
	case u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")):
		return "is not https (http only on localhost)"
	case u.User != nil:
		return "names a user or a password"
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#"):
		return "has a query or a fragment"
	case strings.HasSuffix(strings.ToLower(strings.TrimRight(u.Path, "/")), "/api/v4"):
		return "ends in /api/v4, which chino-api adds itself"
	}
	return ""
}

// gitLabIdentity is a GitLab project's identity in a dedup row: "gitlab:"
// and a SHA-256 of its address (scheme and host in lower case, without the
// slashes it ends in) and its path or id in lower case, as GitLab's paths
// are, so that a row filed in one project never joins an issue of another,
// and no row names an address.
func gitLabIdentity(address, project string) string {
	u, err := url.Parse(address)
	if err == nil {
		address = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
	}
	sum := sha256.Sum256([]byte(address + "\n" + strings.ToLower(strings.TrimSpace(project))))
	return config.FeedbackGitLab + ":" + hex.EncodeToString(sum[:])
}

// newTracker is the tracker cfg names, where feedbackSetting says reports
// can be filed.
func newTracker(cfg config.Config) tracker {
	if cfg.FeedbackKind == config.FeedbackGitLab {
		project := strings.TrimSpace(cfg.FeedbackProject)
		return gitLabTracker{gitlab.New(cfg.OpenProjectURL, project, cfg.OpenProjectToken), gitLabIdentity(cfg.OpenProjectURL, project)}
	}
	return openProjectTracker{openproject.New(cfg.OpenProjectURL, cfg.OpenProjectToken, cfg.OpenProjectProjectID, cfg.OpenProjectBugTypeID)}
}

// openProjectTracker files a report as a work package, its screenshot
// attached after it, as before 16.C26.
type openProjectTracker struct{ c *openproject.Client }

func (openProjectTracker) identity() string { return config.FeedbackOpenProject }

func (openProjectTracker) names() (string, string) { return "OpenProject", "work package" }

func (o openProjectTracker) file(ctx context.Context, username string, rep *feedbackReport, shot screenshot) (opened, error) {
	id, err := o.c.CreateWorkPackage(ctx, feedbackSubject(rep), feedbackDescription(username, rep, shot.data != nil))
	if err != nil {
		return opened{}, err
	}
	f := opened{id: id, url: o.c.WorkPackageURL(id)}
	if shot.data != nil {
		f.shotErr = o.c.AddAttachment(ctx, id, fmt.Sprintf("screenshot-%d.%s", id, shot.ext()), shot.contentType, shot.data)
	}
	return f, nil
}

func (o openProjectTracker) recur(ctx context.Context, id int, _ int64, username string, rep *feedbackReport, count int) (string, error) {
	if err := o.c.AddComment(ctx, id, recurredComment(username, rep, count)); err != nil {
		if errors.Is(err, openproject.ErrNotFound) {
			return "", errTicketGone
		}
		return "", err
	}
	return o.c.WorkPackageURL(id), nil
}

// gitLabTracker files a report as an issue in a GitLab project, the work
// package's title and text written so that GitLab acts on nothing the app
// sent (gitLabWriting), with the labels report, the face and the way it
// came; then uploads its screenshot to the project and shows it in the
// issue's first note. It answers no address: the apps never see which
// tracker a report went into. id is its identity (gitLabIdentity), which
// names the project by its path; the row also keeps the project's numeric
// id, which GitLab gives no other project, also none made again at the same
// path, and a recurrence joins its issue only in the project of that id.
// Every call after the issue is opened names the project by that id.
type gitLabTracker struct {
	c  *gitlab.Client
	id string
}

func (g gitLabTracker) identity() string { return g.id }

func (gitLabTracker) names() (string, string) { return "GitLab", "issue" }

func (g gitLabTracker) file(ctx context.Context, username string, rep *feedbackReport, shot screenshot) (opened, error) {
	issue, err := g.c.CreateIssue(ctx, gitLabWriting.subject(rep), gitLabWriting.description(username, rep, false),
		[]string{"report", rep.Source, rep.Kind})
	if errors.Is(err, gitlab.ErrRefused) {
		return opened{}, refused{err}
	}
	if err != nil {
		return opened{}, err
	}
	f := opened{id: issue.IID, project: max(issue.ProjectID, 0)}
	if shot.data != nil {
		c := g.c
		if f.project > 0 {
			c = c.In(f.project)
		}
		md, err := c.UploadFile(ctx, "screenshot."+shot.ext(), shot.contentType, shot.data)
		if err == nil {
			err = c.AddNote(ctx, issue.IID, md)
		}
		f.shotErr = err
	}
	return f, nil
}

// recur asks GitLab for the numeric id of the project now at the path, and
// adds the note to issue id in the project of that id only where it is the
// id the issue was filed in: a project made again at the path, or a row
// that keeps no id (filed before it was kept), is errTicketGone, and the
// handler opens a new issue there.
func (g gitLabTracker) recur(ctx context.Context, id int, project int64, username string, rep *feedbackReport, count int) (string, error) {
	now, err := g.c.ProjectID(ctx)
	if errors.Is(err, gitlab.ErrRefused) {
		return "", refused{err}
	}
	if err != nil {
		return "", err
	}
	if project <= 0 || project != now {
		return "", errTicketGone
	}
	if err := g.c.In(now).AddNote(ctx, id, gitLabWriting.comment(username, rep, count)); err != nil {
		switch {
		case errors.Is(err, gitlab.ErrNotFound):
			return "", errTicketGone
		case errors.Is(err, gitlab.ErrRefused):
			return "", refused{err}
		}
		return "", err
	}
	return "", nil
}

// gitLabWriting writes what the app sends so that GitLab acts on none of
// it: no quick action (a line that begins with /), no mention (@ is followed
// by a zero-width space, and & escaped, as &#64; is an @), no image or link
// from it (\, !, [, ] and < are escaped). A value within a line of ours is
// one line. The person's words are a quote, each line begun with "> "; an
// automatic report's text is fenced, the fence longer than any run of
// backticks in it, and quoted too, as GitLab finds a fence's end by its first
// line of three backticks. A title is no markdown, and an escape would show
// in it: it is one line, with a zero-width space after @ and after &.
var gitLabWriting = reportWriting{
	title:  func(s string) string { return gitLabTitle.Replace(oneLine(s)) },
	inline: func(s string) string { return gitLabEscape.Replace(oneLine(s)) },
	words: func(s string) string {
		var b strings.Builder
		for _, l := range lines(s) {
			b.WriteString(quoted(gitLabEscape.Replace(l)))
		}
		return b.String()
	},
	block: func(s string) string {
		fence := strings.Repeat("`", max(3, longestRun(s, '`')+1))
		var b strings.Builder
		b.WriteString(quoted(fence))
		for _, l := range lines(s) {
			b.WriteString(quoted(gitLabMention.Replace(l)))
		}
		b.WriteString(quoted(fence))
		return b.String()
	},
}

var (
	gitLabMention = strings.NewReplacer("@", "@\u200b")
	gitLabTitle   = strings.NewReplacer("@", "@\u200b", "&", "&\u200b")
	gitLabEscape  = strings.NewReplacer(`\`, `\\`, "!", `\!`, "[", `\[`, "]", `\]`, "<", `\<`, "&", `\&`, "@", "@\u200b")
)

// lines are s's lines, whichever line ending it has.
func lines(s string) []string {
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"), "\n")
}

// oneLine is s with its line endings made spaces.
func oneLine(s string) string { return strings.Join(lines(s), " ") }

// quoted is line as a line of a quote.
func quoted(line string) string {
	if line == "" {
		return ">\n"
	}
	return "> " + line + "\n"
}

// longestRun is the length of the longest run of c in s.
func longestRun(s string, c byte) int {
	longest, run := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] != c {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}
