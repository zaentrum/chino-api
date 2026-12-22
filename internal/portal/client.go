// Package portal is chino-api's client for portal-api: a thin read client for
// its UI extension registry — chino forwards the user's bearer to GET
// /api/portal/slots/{slot} so addon-contributed buttons can be surfaced
// natively in the SPA, best-effort: an unset base URL or an unreachable portal
// yields an empty slice, so an instance with no addon shows no extension UI
// (and chino never hard-depends on the portal being up) — the notices addons
// leave the signed-in person (/api/portal/me/notices, with their bearer, as
// best effort as the slots), and the two calls account deletion makes, DELETE
// /api/portal/me and GET /api/portal/accounts/{sub}.
package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Extension mirrors the portal-api model — the fields the SPA renders.
type Extension struct {
	Key       string `json:"key"`
	Addon     string `json:"addon"`
	Slot      string `json:"slot"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Icon      string `json:"icon"`
	URL       string `json:"url"`
	Method    string `json:"method"`
	StatusURL string `json:"statusUrl"`
	Order     int    `json:"ord"`
	Enabled   bool   `json:"enabled"`
}

// Client talks to portal-api. A blank BaseURL disables it.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Deletion is the client account deletion calls with: portal-api reads
	// the realm and deletes the account in Keycloak, which takes longer than
	// a slot read may.
	Deletion *http.Client
}

// DeletionHeader carries the account deletion token between chino-api and
// portal-api, both ways: what says a call comes from the service that deletes
// a person's data, and from no client.
const DeletionHeader = "X-Account-Deletion-Token"

// Account deletion's answers.
var (
	// ErrAccountGone: portal-api has no such account (deleted already).
	ErrAccountGone = errors.New("the account is gone already")
	// ErrPortalUnavailable: portal-api did not answer, or not as it does.
	ErrPortalUnavailable = errors.New("portal-api did not say what became of the account")
)

// AccountRefused is portal-api refusing to delete the account: the last
// admin, an administrator of Keycloak itself. Code is the case where it
// names one chino-api knows (LastAdmin, IdentityAdmin), else "", and
// Message then its words for the person.
type AccountRefused struct{ Code, Message string }

// The cases portal-api names of a refused account deletion (change 16.C24),
// as the error of a JSON answer (ADR-0023, part 4).
const (
	LastAdmin     = "last_admin"
	IdentityAdmin = "identity_admin"
)

func (e *AccountRefused) Error() string {
	if e.Code != "" {
		return e.Code
	}
	return e.Message
}

// accountRefused is the refusal body says: a JSON answer by its error, where
// it names a case, else by its message; any other body is the words
// themselves, as a portal-api that names no case writes them. Never the text
// of a JSON answer as words for a person.
func accountRefused(body []byte) *AccountRefused {
	words := strings.TrimSpace(string(body))
	if strings.HasPrefix(words, "{") {
		var answer struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &answer)
		if answer.Error == LastAdmin || answer.Error == IdentityAdmin {
			return &AccountRefused{Code: answer.Error}
		}
		words = strings.TrimSpace(answer.Message)
	}
	if words == "" {
		words = "This account cannot be deleted from here."
	}
	return &AccountRefused{Message: words}
}

// Answered is portal-api answering account deletion with a status it does
// not answer it with otherwise: an ErrPortalUnavailable that came with an
// answer, Status.
type Answered struct{ Status int }

func (e *Answered) Error() string {
	return fmt.Sprintf("%v: it answered %d", ErrPortalUnavailable, e.Status)
}

func (e *Answered) Unwrap() error { return ErrPortalUnavailable }

// DeleteAccount asks portal-api to delete the account of the person whose
// bearer this is (DELETE /api/portal/me), showing the account deletion
// token: nil when it is deleted, ErrAccountGone when there was none,
// *AccountRefused when portal-api will not, ErrPortalUnavailable otherwise:
// a *Answered where it answered with another status.
func (c *Client) DeleteAccount(ctx context.Context, bearer, token string) error {
	if !c.Enabled() || bearer == "" || token == "" {
		return ErrPortalUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/portal/me", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(DeletionHeader, token)
	resp, err := c.Deletion.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPortalUnavailable, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusNoContent:
		// portal-api's only answer for an account it deleted: any other 2xx
		// is of something in front of it.
		return nil
	case http.StatusNotFound:
		// Only in portal-api's own words: a 404 without them may come of a
		// route that is not there, or of whatever stands in front of it.
		var said struct {
			Account string `json:"account"`
		}
		if json.Unmarshal(body, &said) == nil && said.Account == "gone" {
			return ErrAccountGone
		}
	case http.StatusConflict:
		return accountRefused(body)
	}
	return &Answered{Status: resp.StatusCode}
}

// AccountGone asks portal-api whether the account sub is gone at the identity
// provider (GET /api/portal/accounts/{sub}), showing the account deletion
// token and no sign-in: chino-api asks for itself, later, for a person whose
// bearer it does not keep. Only a 200 that names that very account and says
// gone is true, and one that says there is false; every other answer, a
// portal-api without the route among them, is an error, *Answered where it
// came with a status.
func (c *Client) AccountGone(ctx context.Context, sub, token string) (bool, error) {
	if !c.Enabled() || sub == "" || token == "" {
		return false, ErrPortalUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/portal/accounts/"+url.PathEscape(sub), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set(DeletionHeader, token)
	resp, err := c.Deletion.Do(req)
	if err != nil {
		// The cause stays one errors.As finds: its words name the address and
		// the account, and a log may want neither.
		return false, fmt.Errorf("%w: %w", ErrPortalUnavailable, err)
	}
	defer resp.Body.Close()
	var said struct {
		Account string `json:"account"`
		State   string `json:"state"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&said)
	if resp.StatusCode != http.StatusOK || err != nil || said.Account != sub {
		return false, &Answered{Status: resp.StatusCode}
	}
	switch said.State {
	case "gone":
		return true, nil
	case "there":
		return false, nil
	}
	return false, &Answered{Status: resp.StatusCode}
}

// New is the client of portal-api at baseURL. Neither of its clients follows
// a redirect (answerRedirect).
func New(baseURL string) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		HTTP:     &http.Client{Timeout: 5 * time.Second, CheckRedirect: answerRedirect},
		Deletion: &http.Client{Timeout: 30 * time.Second, CheckRedirect: answerRedirect},
	}
}

// answerRedirect is the CheckRedirect of the clients towards portal-api: its
// redirect is its answer, and is not followed (http.ErrUseLastResponse), so
// that a request, and the bearer and the deletion token it carries, goes to
// portal-api alone. A 3xx is answered as any status the call does not take.
func answerRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Enabled reports whether a portal base URL is configured.
func (c *Client) Enabled() bool { return c != nil && c.BaseURL != "" }

// SlotExtensions returns the enabled contributions for a slot, forwarding the
// user's bearer. Any error (disabled, unreachable, non-200, bad body) returns
// an empty slice with a nil error — the slot simply renders nothing.
func (c *Client) SlotExtensions(ctx context.Context, slot, bearer string) []Extension {
	if !c.Enabled() || slot == "" {
		return nil
	}
	u := c.BaseURL + "/api/portal/slots/" + url.PathEscape(slot)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out []Extension
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	return out
}

// Notice mirrors portal-api's model.Notice: what an addon told the
// signed-in person. Its text is the addon's plain text; link and itemId are
// "" for none, open and readAt null for none and while unread. Times pass
// through as portal-api writes them (RFC 3339).
type Notice struct {
	ID         string      `json:"id"`
	Addon      string      `json:"addon"`
	AddonTitle string      `json:"addonTitle"`
	AddonIcon  string      `json:"addonIcon"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	Link       string      `json:"link"`
	ItemID     string      `json:"itemId"`
	Open       *NoticeOpen `json:"open"`
	CreatedAt  string      `json:"createdAt"`
	ReadAt     *string     `json:"readAt"`
}

// NoticeOpen mirrors portal-api's model.NoticeOpen: the page of the addon's
// own a notice opens, in place of a link (19.C6) — the key of the addon's page
// for one thing, and the values it takes, by name, as text. An app asks
// portal-api for that page's content with them, where the server still
// offers the page to the person.
type NoticeOpen struct {
	Key  string            `json:"key"`
	With map[string]string `json:"with"`
}

// NoticeList is the signed-in person's notices, newest first, and how many
// of theirs are unread.
type NoticeList struct {
	Notices []Notice `json:"notices"`
	Unread  int      `json:"unread"`
}

// Notices' answers to a change.
var (
	// ErrNoNotice: the person has no notice of that id — someone else's is
	// as one there is not.
	ErrNoNotice = errors.New("no such notice")
	// ErrNoticesUnavailable: portal-api did not answer, or not as it does.
	ErrNoticesUnavailable = errors.New("portal-api did not change the notice")
)

// Notices is the signed-in person's notices, read from portal-api with their
// bearer. ok is false — and the list empty — when there is no portal-api to
// ask, or it did not answer as it does: the caller shows none, and never
// fails for it.
func (c *Client) Notices(ctx context.Context, bearer string) (list NoticeList, ok bool) {
	empty := NoticeList{Notices: []Notice{}}
	if !c.Enabled() || bearer == "" {
		return empty, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/portal/me/notices", nil)
	if err != nil {
		return empty, false
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return empty, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return empty, false
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list); err != nil {
		return empty, false
	}
	if list.Notices == nil {
		list.Notices = []Notice{}
	}
	return list, true
}

// ReadNotice marks one of the person's notices read, and answers how many of
// theirs are unread still.
func (c *Client) ReadNotice(ctx context.Context, bearer, id string) (int, error) {
	var out struct {
		Unread int `json:"unread"`
	}
	err := c.changeNotice(ctx, bearer, http.MethodPost, "/api/portal/me/notices/"+url.PathEscape(id)+"/read", &out)
	return out.Unread, err
}

// ReadAllNotices marks every notice of the person read, and answers how
// many it marked.
func (c *Client) ReadAllNotices(ctx context.Context, bearer string) (int, error) {
	var out struct {
		Read int `json:"read"`
	}
	err := c.changeNotice(ctx, bearer, http.MethodPost, "/api/portal/me/notices/read-all", &out)
	return out.Read, err
}

// DeleteNotice deletes one of the person's notices.
func (c *Client) DeleteNotice(ctx context.Context, bearer, id string) error {
	return c.changeNotice(ctx, bearer, http.MethodDelete, "/api/portal/me/notices/"+url.PathEscape(id), nil)
}

// changeNotice sends a change of the person's notices with their bearer and
// reads what portal-api answers into out: ErrNoNotice for a notice they do
// not have, ErrNoticesUnavailable for anything but an answer.
func (c *Client) changeNotice(ctx context.Context, bearer, method, path string, out any) error {
	if !c.Enabled() || bearer == "" {
		return ErrNoticesUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNoticesUnavailable, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNoNotice
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("%w: it answered %d", ErrNoticesUnavailable, resp.StatusCode)
	case out == nil:
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out); err != nil {
		return fmt.Errorf("%w: %v", ErrNoticesUnavailable, err)
	}
	return nil
}
