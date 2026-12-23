// Package zoho reads the company Zoho Mail box (GYST-308). It is a reader on a
// given *http.Client and never sees a credential: the client is the services
// scoped client, whose profile allows exactly these GETs (accounts, folders,
// the message list) and adds the bearer header itself. It sends nothing, and it
// decodes no sender, subject, snippet or address: a list page is only counted.
package zoho

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The caps of one read: 15 s a call and 1 MiB an answer. Zoho lists at most 200
// messages a call.
const (
	CallTimeout = 15 * time.Second
	BodyLimit   = 1 << 20
	PageSize    = 200
)

// base is a literal: the region table holds the Canadian data centre only
// (ADR 0017 section 3), and the scoped transport allows no other host.
const base = "https://mail.zohocloud.ca"

// Fixed errors. Their text is the only thing a caller may log: a *url.Error would
// print the request URL, and Zoho's own text can echo anything.
var (
	ErrUnauthorized = errors.New("zoho mail read: refused (401)")
	// ErrScopeRefused: Zoho refused a permission the account did not list (403, or
	// 401 with INVALID_OAUTHSCOPE).
	ErrScopeRefused = errors.New("zoho mail read: permission refused")
	ErrRateLimited  = errors.New("zoho mail read: rate limited")
	ErrServer       = errors.New("zoho mail read: provider error")
	ErrUnreachable  = errors.New("zoho mail read: not reachable")
	ErrBadAnswer    = errors.New("zoho mail read: unusable answer")
)

// transportError hides the transport's text but keeps the cause for errors.Is, so
// the caller can tell "the credential could not be renewed" from a network error.
type transportError struct{ cause error }

func (e *transportError) Error() string        { return ErrUnreachable.Error() }
func (e *transportError) Unwrap() error        { return e.cause }
func (e *transportError) Is(target error) bool { return target == ErrUnreachable }

// idPattern is what an account or folder id may look like before it is built
// into a path: digits only, so nothing from an answer can add a segment.
var idPattern = regexp.MustCompile(`^[0-9]{1,32}$`)

// Mail reads through an http.Client.
type Mail struct{ http *http.Client }

// NewMail wraps the scoped client.
func NewMail(c *http.Client) *Mail { return &Mail{http: c} }

// Folders holds the ids of the two folders the sync needs.
type Folders struct{ Inbox, Sent string }

// envelope is the shape Zoho wraps every answer in. Data stays raw until the
// caller knows which shape it is.
type envelope struct {
	Status struct {
		Code int `json:"code"`
	} `json:"status"`
	Data json.RawMessage `json:"data"`
}

// Account returns the first account id. A caller keeps it in memory only.
func (m *Mail) Account(ctx context.Context) (string, error) {
	env, err := m.get(ctx, base+"/api/accounts")
	if err != nil {
		return "", err
	}
	var rows []struct {
		ID json.RawMessage `json:"accountId"`
	}
	if json.Unmarshal(env.Data, &rows) != nil || len(rows) == 0 {
		return "", ErrBadAnswer
	}
	return idOf(rows[0].ID)
}

// Folders finds the Inbox and the Sent folder by folderType. Either one missing
// is a bad answer: a half-known mailbox is never counted.
func (m *Mail) Folders(ctx context.Context, accountID string) (Folders, error) {
	if !idPattern.MatchString(accountID) {
		return Folders{}, ErrBadAnswer
	}
	env, err := m.get(ctx, base+"/api/accounts/"+accountID+"/folders")
	if err != nil {
		return Folders{}, err
	}
	var rows []struct {
		ID   json.RawMessage `json:"folderId"`
		Type string          `json:"folderType"`
	}
	if json.Unmarshal(env.Data, &rows) != nil {
		return Folders{}, ErrBadAnswer
	}
	var out Folders
	for _, r := range rows {
		id, err := idOf(r.ID)
		if err != nil {
			continue
		}
		switch strings.ToLower(r.Type) {
		case "inbox":
			if out.Inbox == "" {
				out.Inbox = id
			}
		case "sent":
			if out.Sent == "" {
				out.Sent = id
			}
		}
	}
	if out.Inbox == "" || out.Sent == "" {
		return Folders{}, ErrBadAnswer
	}
	return out, nil
}

// Count returns how many messages one list page holds: status is "unread" or
// "all", start is Zoho's 1-based offset, limit is at most PageSize. Only the
// number leaves this package; no field of a message is decoded.
func (m *Mail) Count(ctx context.Context, accountID, folderID, status string, start, limit int) (int, error) {
	if !idPattern.MatchString(accountID) || !idPattern.MatchString(folderID) || start < 1 || limit < 1 || limit > PageSize {
		return 0, ErrBadAnswer
	}
	q := url.Values{}
	q.Set("folderId", folderID)
	q.Set("start", strconv.Itoa(start))
	q.Set("limit", strconv.Itoa(limit))
	q.Set("status", status)
	env, err := m.get(ctx, base+"/api/accounts/"+accountID+"/messages/view?"+q.Encode())
	if err != nil {
		return 0, err
	}
	var rows []json.RawMessage
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if json.Unmarshal(env.Data, &rows) != nil {
			return 0, ErrBadAnswer
		}
	}
	return len(rows), nil
}

// idOf accepts an id written as a string or as a number and refuses anything
// that is not plain digits.
func idOf(raw json.RawMessage) (string, error) {
	s := strings.Trim(string(raw), `"`)
	if !idPattern.MatchString(s) {
		return "", ErrBadAnswer
	}
	return s, nil
}

func (m *Mail) get(ctx context.Context, u string) (*envelope, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	// A plain GET: the scoped transport allows, gates and signs it, so nothing
	// built here can reach another host or method.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, ErrBadAnswer
	}
	resp, err := m.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the *url.Error carries the URL
		}
		return nil, &transportError{cause: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, BodyLimit+1))
	if err != nil {
		return nil, ErrUnreachable
	}
	if len(body) > BodyLimit {
		return nil, ErrBadAnswer
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// Zoho words a missing permission as a 401 with INVALID_OAUTHSCOPE (forum
		// reports only; its docs name no scope error), so look for it.
		if scopeRefused(body) {
			return nil, ErrScopeRefused
		}
		return nil, ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return nil, ErrScopeRefused
	case resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusNotFound:
		return nil, ErrBadAnswer
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 400 && resp.StatusCode < 500:
		// Zoho documents no 429, so any other 4xx counts as a limit: it passes.
		return nil, ErrRateLimited
	case resp.StatusCode >= 500:
		return nil, ErrServer
	case resp.StatusCode != http.StatusOK:
		return nil, ErrBadAnswer
	}
	var env envelope
	if json.Unmarshal(body, &env) != nil {
		return nil, ErrBadAnswer
	}
	// A 200 whose own status says otherwise is not an answer to use.
	if env.Status.Code != http.StatusOK {
		if env.Status.Code >= 500 {
			return nil, ErrServer
		}
		return nil, ErrBadAnswer
	}
	return &env, nil
}

// scopeRefused is true when a 401 body names INVALID_OAUTHSCOPE in
// data.errorCode. Nothing of the body is kept.
func scopeRefused(body []byte) bool {
	var e struct {
		Data struct {
			ErrorCode string `json:"errorCode"`
		} `json:"data"`
	}
	return json.Unmarshal(body, &e) == nil && e.Data.ErrorCode == "INVALID_OAUTHSCOPE"
}
