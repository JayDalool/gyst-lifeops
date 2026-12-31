// Package zoho reads the company Zoho Mail box (GYST-308). It is a reader on a
// given *http.Client and never sees a credential: the client is the services
// scoped client, whose profile allows exactly these GETs (accounts, folders,
// the message list) and adds the bearer header itself. It sends nothing. Count
// decodes no field of a message: a list page is only counted. Headers (GYST-323,
// ADR 0017 section 9) decodes exactly four fields and drops every other one at
// decode: sender, subject, received time and read state. No body, snippet,
// recipient, attachment or message id is ever decoded.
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
	"unicode"
	"unicode/utf8"

	"lifeops-tracker/internal/clock"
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
// number leaves this package. The page streams past BodyLimit (up to
// CountStreamLimit), one message's bytes at a time, and no field of a message is
// decoded.
func (m *Mail) Count(ctx context.Context, accountID, folderID, status string, start, limit int) (int, error) {
	if !idPattern.MatchString(accountID) || !idPattern.MatchString(folderID) || start < 1 || limit < 1 || limit > PageSize {
		return 0, ErrBadAnswer
	}
	q := url.Values{}
	q.Set("folderId", folderID)
	q.Set("start", strconv.Itoa(start))
	q.Set("limit", strconv.Itoa(limit))
	q.Set("status", status)
	return m.getCount(ctx, base+"/api/accounts/"+accountID+"/messages/view?"+q.Encode())
}

// Header is the four fields the owner allowed (GYST-323). The field list is
// pending the owner's confirmation; a change is a new decision, not a quiet edit.
type Header struct {
	Sender, Subject string
	Received        time.Time
	Unread          bool
}

// HeaderLimit is the most messages one Headers call returns.
const HeaderLimit = 50

// Rune caps applied while decoding, so nothing longer is ever held in memory.
const (
	SenderCap  = 160
	SubjectCap = 120
)

// Headers returns the latest messages of one folder, newest first (one GET,
// status=all, start 1). The row struct below names the only four provider fields
// that are decoded; encoding/json drops the rest (summary, toAddress, ccAddress,
// messageId, ...) without keeping them. A row whose time is unusable is skipped.
//
// Zoho's list shape, from its List emails page: sender is the display name,
// fromAddress the address, receivedTime milliseconds since the epoch as a
// string, status "0" for unread and "1" for read. The synthetic fixture in
// mail_test.go pins this reading; it has not been checked against a live mailbox.
func (m *Mail) Headers(ctx context.Context, accountID, folderID string, limit int) ([]Header, error) {
	if !idPattern.MatchString(accountID) || !idPattern.MatchString(folderID) || limit < 1 || limit > HeaderLimit {
		return nil, ErrBadAnswer
	}
	q := url.Values{}
	q.Set("folderId", folderID)
	q.Set("start", "1")
	q.Set("limit", strconv.Itoa(limit))
	q.Set("status", "all")
	env, err := m.get(ctx, base+"/api/accounts/"+accountID+"/messages/view?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Sender       string          `json:"sender"`
		FromAddress  string          `json:"fromAddress"`
		Subject      string          `json:"subject"`
		ReceivedTime json.RawMessage `json:"receivedTime"`
		Status       json.RawMessage `json:"status"`
	}
	out := []Header{}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return out, nil
	}
	if json.Unmarshal(env.Data, &rows) != nil {
		return nil, ErrBadAnswer
	}
	for _, r := range rows {
		ms, err := strconv.ParseInt(strings.Trim(string(r.ReceivedTime), `"`), 10, 64)
		if err != nil || ms <= 0 {
			continue
		}
		name, addr := cleanField(r.Sender, SenderCap), cleanField(r.FromAddress, SenderCap)
		sender := name
		switch {
		case name == "":
			sender = addr
		case addr != "" && addr != name:
			sender = cleanField(name+" <"+addr+">", SenderCap)
		}
		out = append(out, Header{
			Sender:   sender,
			Subject:  cleanField(r.Subject, SubjectCap),
			Received: epoch.Add(time.Duration(ms) * time.Millisecond),
			Unread:   strings.Trim(string(r.Status), `"`) == "0",
		})
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// epoch is the zero of Zoho's receivedTime. The clock package bans time.Unix and
// time.UnixMilli outside itself, so the instant is built from it by addition.
var epoch, _ = clock.ParseInstant("1970-01-01T00:00:00.000000000Z")

// cleanField drops invalid UTF-8, control and invisible format characters, turns
// every whitespace run into one space and caps the result at max runes (the last
// is an ellipsis when it cuts). The Secretary cleans again on the way out; this
// keeps the stored copy plain too.
func cleanField(s string, max int) string {
	var b strings.Builder
	space := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == utf8.RuneError && size == 1, unicode.Is(unicode.Cf, r):
			continue
		case unicode.IsSpace(r) || unicode.IsControl(r):
			if !space {
				b.WriteByte(' ')
				space = true
			}
		default:
			b.WriteRune(r)
			space = false
		}
	}
	text := strings.TrimRight(b.String(), " ")
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	return strings.TrimRight(string([]rune(text)[:max-1]), " ") + "…"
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
	var env *envelope
	err := m.fetch(ctx, u, func(r io.Reader) error {
		body, err := io.ReadAll(io.LimitReader(r, BodyLimit+1))
		if err != nil {
			return ErrUnreachable
		}
		if len(body) > BodyLimit {
			return ErrBadAnswer
		}
		var e envelope
		if json.Unmarshal(body, &e) != nil {
			return ErrBadAnswer
		}
		if err := e.check(); err != nil {
			return err
		}
		env = &e
		return nil
	})
	return env, err
}

// check: a 200 whose own status says otherwise is not an answer to use.
func (e *envelope) check() error {
	if e.Status.Code != http.StatusOK {
		if e.Status.Code >= 500 {
			return ErrServer
		}
		return ErrBadAnswer
	}
	return nil
}

// fetch sends one plain GET and maps every non-200 status. The body of a 200 is
// handed to read, which owns its size limit; any other body is read up to
// BodyLimit, only to look for a refused scope.
func (m *Mail) fetch(ctx context.Context, u string, read func(io.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	// A plain GET: the scoped transport allows, gates and signs it, so nothing
	// built here can reach another host or method.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return ErrBadAnswer
	}
	resp, err := m.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the *url.Error carries the URL
		}
		return &transportError{cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return read(resp.Body)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, BodyLimit+1))
	if err != nil {
		return ErrUnreachable
	}
	if len(body) > BodyLimit {
		return ErrBadAnswer
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// Zoho words a missing permission as a 401 with INVALID_OAUTHSCOPE (forum
		// reports only; its docs name no scope error), so look for it.
		if scopeRefused(body) {
			return ErrScopeRefused
		}
		return ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return ErrScopeRefused
	case resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusNotFound:
		return ErrBadAnswer
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 400 && resp.StatusCode < 500:
		// Zoho documents no 429, so any other 4xx counts as a limit: it passes.
		return ErrRateLimited
	case resp.StatusCode >= 500:
		return ErrServer
	}
	return ErrBadAnswer
}

// CountStreamLimit is the fixed ceiling of one unread list page that Count
// streams (a page of 200 full rows runs past BodyLimit); a longer stream is
// ErrBadAnswer.
const CountStreamLimit = 16 << 20

var errOverCeiling = errors.New("over ceiling")

// ceilingReader passes bytes through and remembers why it stopped: a read error
// of the body (the link broke) or the ceiling.
type ceilingReader struct {
	r     io.Reader
	left  int64
	ioErr error
	over  bool
}

func (c *ceilingReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		// One more byte decides between "exactly at the ceiling" and "over".
		var one [1]byte
		n, err := c.r.Read(one[:])
		if n > 0 {
			c.over = true
			return 0, errOverCeiling
		}
		if err != nil && err != io.EOF {
			c.ioErr = err
		}
		return 0, err
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if err != nil && err != io.EOF {
		c.ioErr = err
	}
	return n, err
}

// getCount streams one list answer and returns only the number of elements of
// its data array. Memory holds one message's JSON at a time and none of it is
// decoded into a field. The error mapping is get's: a read error is
// ErrUnreachable, bad or trailing JSON ErrBadAnswer, a status in the body is
// applied after the whole stream parsed.
func (m *Mail) getCount(ctx context.Context, u string) (int, error) {
	n := 0
	err := m.fetch(ctx, u, func(r io.Reader) error {
		cr := &ceilingReader{r: r, left: CountStreamLimit}
		var st envelope
		var perr error
		n, st, perr = countStream(json.NewDecoder(cr))
		switch {
		case cr.ioErr != nil:
			return ErrUnreachable
		case cr.over || perr != nil:
			return ErrBadAnswer
		}
		return st.check()
	})
	return n, err
}

// countStream walks the top-level object: status is decoded, data is counted one
// raw element at a time and dropped, any other key is skipped.
func countStream(dec *json.Decoder) (int, envelope, error) {
	var env envelope
	n := 0
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0, env, ErrBadAnswer
	}
	for dec.More() {
		kt, err := dec.Token()
		key, isStr := kt.(string)
		if err != nil || !isStr {
			return 0, env, ErrBadAnswer
		}
		switch key {
		case "status":
			if dec.Decode(&env.Status) != nil {
				return 0, env, ErrBadAnswer
			}
		case "data":
			n = 0
			t, err := dec.Token()
			if err != nil {
				return 0, env, ErrBadAnswer
			}
			switch t {
			case nil: // data: null
			case json.Delim('['):
				for dec.More() {
					var skip json.RawMessage
					if dec.Decode(&skip) != nil {
						return 0, env, ErrBadAnswer
					}
					n++
				}
				if t, err := dec.Token(); err != nil || t != json.Delim(']') {
					return 0, env, ErrBadAnswer
				}
			default:
				return 0, env, ErrBadAnswer
			}
		default:
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return 0, env, ErrBadAnswer
			}
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return 0, env, ErrBadAnswer
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, env, ErrBadAnswer // trailing bytes after the JSON
	}
	return n, env, nil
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
