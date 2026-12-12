// Package gitlab is a minimal client over GitLab's REST API v4, enough for
// the feedback endpoint to file reports into one project as issues
// (16.C26): open an issue, upload a screenshot to the project, add a note to
// an issue, and read the project's numeric id. It authenticates with a project access token in the
// PRIVATE-TOKEN header, never in an address.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound is returned by AddNote when the issue is no longer there
// (deleted in GitLab, a 404). The feedback handler then opens a new one.
var ErrNotFound = errors.New("gitlab: issue not found")

// ErrRefused is returned by CreateIssue when GitLab answers 401, 403 or 404,
// and by AddNote when it answers 401 or 403: the token is not taken (expired,
// revoked) or the project is not there for it. Nothing is filed until it is
// given a new token or project.
var ErrRefused = errors.New("the token or the project was refused")

type Client struct {
	// BaseURL is the GitLab's address, e.g. https://gitlab.example.org
	// (no trailing slash; New normalizes). The API is at /api/v4 under it.
	BaseURL string
	// Project is the project's path (group/reports) or its numeric id.
	Project string
	// Token is a project access token of Project, sent as PRIVATE-TOKEN.
	Token string

	HTTP *http.Client
}

// New wires the client, with OpenProject's client's limits: 15 s in all for
// a call, and no redirect followed (answerRedirect).
func New(baseURL, project, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Project: project,
		Token:   token,
		HTTP:    &http.Client{Timeout: 15 * time.Second, CheckRedirect: answerRedirect},
	}
}

// answerRedirect is the CheckRedirect of the client: GitLab's redirect is
// its answer, and is not followed, so that a request, and the token in its
// header, goes to GitLab alone. A 3xx fails the call, as any status it does
// not take.
func answerRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Issue is an issue of the project: its number in the project, its address
// and the project's numeric id, which no other project of the GitLab ever
// has, also one made again at the same path.
type Issue struct {
	IID       int    `json:"iid"`
	WebURL    string `json:"web_url"`
	ProjectID int64  `json:"project_id"`
}

// In is the client for the project of the numeric id projectID, with the
// same GitLab and token: its calls name the project by that id, so they
// reach that project and no other made at its path since.
func (c *Client) In(projectID int64) *Client {
	in := *c
	in.Project = strconv.FormatInt(projectID, 10)
	return &in
}

// ProjectID is the numeric id of the project now at the client's path (or of
// its id). GitLab's 401, 403 and 404 are ErrRefused: the token is not taken,
// or the project is not there for it.
func (c *Client) ProjectID(ctx context.Context) (int64, error) {
	resp, err := c.do(ctx, http.MethodGet, "", "", nil)
	if err != nil {
		return 0, fmt.Errorf("gitlab: get project: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return 0, fmt.Errorf("gitlab: get project: %w: %s", ErrRefused, respError(resp))
	default:
		return 0, fmt.Errorf("gitlab: get project: %s", respError(resp))
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return 0, fmt.Errorf("gitlab: decode project response: %w", err)
	}
	if out.ID <= 0 {
		return 0, errors.New("gitlab: project response without id")
	}
	return out.ID, nil
}

// UploadFile uploads a file to the project and returns the markdown GitLab
// gives for it, which shows the file in an issue's description.
func (c *Client) UploadFile(ctx context.Context, fileName, contentType string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fh := textproto.MIMEHeader{}
	fh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
	fh.Set("Content-Type", contentType)
	part, err := mw.CreatePart(fh)
	if err != nil {
		return "", fmt.Errorf("gitlab: build upload: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return "", fmt.Errorf("gitlab: write upload: %w", err)
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("gitlab: finalize upload: %w", err)
	}
	resp, err := c.do(ctx, http.MethodPost, "/uploads", mw.FormDataContentType(), &buf)
	if err != nil {
		return "", fmt.Errorf("gitlab: upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab: upload: %s", respError(resp))
	}
	var out struct {
		Markdown string `json:"markdown"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("gitlab: decode upload response: %w", err)
	}
	if strings.TrimSpace(out.Markdown) == "" {
		return "", errors.New("gitlab: upload response without markdown")
	}
	return out.Markdown, nil
}

// CreateIssue opens an issue in the project with title, a markdown
// description and labels, and returns it.
func (c *Client) CreateIssue(ctx context.Context, title, description string, labels []string) (Issue, error) {
	body, err := json.Marshal(map[string]string{
		"title":       title,
		"description": description,
		"labels":      strings.Join(labels, ","),
	})
	if err != nil {
		return Issue{}, fmt.Errorf("gitlab: encode issue: %w", err)
	}
	resp, err := c.do(ctx, http.MethodPost, "/issues", "application/json", bytes.NewReader(body))
	if err != nil {
		return Issue{}, fmt.Errorf("gitlab: create issue: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return Issue{}, fmt.Errorf("gitlab: create issue: %w: %s", ErrRefused, respError(resp))
	default:
		return Issue{}, fmt.Errorf("gitlab: create issue: %s", respError(resp))
	}
	var out Issue
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Issue{}, fmt.Errorf("gitlab: decode issue response: %w", err)
	}
	if out.IID <= 0 {
		return Issue{}, errors.New("gitlab: issue response without iid")
	}
	return out, nil
}

// AddNote adds a markdown note to issue iid; a 404 is ErrNotFound.
func (c *Client) AddNote(ctx context.Context, iid int, body string) error {
	b, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return fmt.Errorf("gitlab: encode note: %w", err)
	}
	resp, err := c.do(ctx, http.MethodPost, "/issues/"+strconv.Itoa(iid)+"/notes", "application/json", bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("gitlab: add note: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return fmt.Errorf("gitlab: add note to #%d: %w", iid, ErrNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("gitlab: add note: %w: %s", ErrRefused, respError(resp))
	}
	return fmt.Errorf("gitlab: add note: %s", respError(resp))
}

// do sends a request to path under the project's API, /api/v4/projects/<the
// project, escaped as one segment>, with the token in its header.
func (c *Client) do(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method,
		c.BaseURL+"/api/v4/projects/"+url.PathEscape(c.Project)+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("PRIVATE-TOKEN", c.Token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.HTTP.Do(req)
}

// respError condenses a non-2xx response into one error string: its status
// line and the first few hundred bytes of its body (GitLab answers a JSON
// document with a "message").
func respError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(b))
	if msg == "" {
		return resp.Status
	}
	return resp.Status + ": " + msg
}
