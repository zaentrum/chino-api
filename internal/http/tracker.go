package http

import (
	"context"
	"errors"
	"fmt"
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
	// names are the tracker's and its ticket's, as the log says them.
	names() (tracker, ticket string)
	// file opens a ticket for the report rep of username, with its screenshot
	// where there is one.
	file(ctx context.Context, username string, rep *feedbackReport, shot screenshot) (opened, error)
	// recur adds text to ticket id and answers its address; errTicketGone
	// where the ticket is no longer there.
	recur(ctx context.Context, id int, text string) (string, error)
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

// opened is a ticket a tracker opened: its number, its address, and
// shotErr, the screenshot the tracker did not take, the ticket filed
// without it.
type opened struct {
	id      int
	url     string
	shotErr error
}

// errTicketGone is a recurrence's ticket that is no longer there (deleted in
// the tracker): the handler opens a new one.
var errTicketGone = errors.New("the ticket is no longer there")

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
		return true, ""
	default:
		return false, "the kind of the Secret zaentrum-feedback (FEEDBACK_KIND) is neither openproject nor gitlab"
	}
}

// newTracker is the tracker cfg names, where feedbackSetting says reports
// can be filed.
func newTracker(cfg config.Config) tracker {
	if cfg.FeedbackKind == config.FeedbackGitLab {
		return gitLabTracker{gitlab.New(cfg.OpenProjectURL, strings.TrimSpace(cfg.FeedbackProject), cfg.OpenProjectToken)}
	}
	return openProjectTracker{openproject.New(cfg.OpenProjectURL, cfg.OpenProjectToken, cfg.OpenProjectProjectID, cfg.OpenProjectBugTypeID)}
}

// openProjectTracker files a report as a work package, its screenshot
// attached after it, as before 16.C26.
type openProjectTracker struct{ c *openproject.Client }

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

func (o openProjectTracker) recur(ctx context.Context, id int, text string) (string, error) {
	if err := o.c.AddComment(ctx, id, text); err != nil {
		if errors.Is(err, openproject.ErrNotFound) {
			return "", errTicketGone
		}
		return "", err
	}
	return o.c.WorkPackageURL(id), nil
}

// gitLabTracker files a report as an issue with the work package's title and
// text, its screenshot uploaded to the project first and shown in the text,
// and the labels report, the face and the way it came.
type gitLabTracker struct{ c *gitlab.Client }

func (gitLabTracker) names() (string, string) { return "GitLab", "issue" }

func (g gitLabTracker) file(ctx context.Context, username string, rep *feedbackReport, shot screenshot) (opened, error) {
	text := feedbackDescription(username, rep, false)
	var shotErr error
	if shot.data != nil {
		md, err := g.c.UploadFile(ctx, "screenshot."+shot.ext(), shot.contentType, shot.data)
		if err == nil {
			text += "\n" + md + "\n"
		}
		shotErr = err
	}
	issue, err := g.c.CreateIssue(ctx, feedbackSubject(rep), text, []string{"report", rep.Source, rep.Kind})
	if err != nil {
		return opened{}, err
	}
	return opened{id: issue.IID, url: issue.WebURL, shotErr: shotErr}, nil
}

// recur reads the issue first, for its address, which GitLab alone knows
// where the project is named by its id.
func (g gitLabTracker) recur(ctx context.Context, id int, text string) (string, error) {
	issue, err := g.c.Issue(ctx, id)
	if err == nil {
		err = g.c.AddNote(ctx, id, text)
	}
	if errors.Is(err, gitlab.ErrNotFound) {
		return "", errTicketGone
	}
	if err != nil {
		return "", err
	}
	return issue.WebURL, nil
}
