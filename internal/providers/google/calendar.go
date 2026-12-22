// Package google reads the user's primary Google Calendar (GYST-270). It is a
// reader on a given *http.Client and never sees a credential: the client is the
// services scoped client, whose profile allows exactly this one GET and adds the
// bearer header itself.
package google

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// The caps of one read: 15 s a call, 1 MiB a page, at most 10 pages of 250.
const (
	CallTimeout = 15 * time.Second
	PageLimit   = 1 << 20
	MaxPages    = 10
	PageSize    = 250
	// maxToken bounds a page token Google hands back before it is sent again.
	maxToken = 2048
)

// eventsURL is a literal: the calendar is "primary", so no calendar id (which can
// be an address) is ever built into a request, a log line or a row.
const eventsURL = "https://www.googleapis.com/calendar/v3/calendars/primary/events"

// The fields mask is the whole list of what is asked for. Description, location,
// attendees, organizer, creator and links are never requested.
const fieldsMask = "items(id,status,summary,start(date,dateTime),end(date,dateTime),transparency),nextPageToken"

// Fixed errors. Their text is the only thing a caller may log: a *url.Error would
// print the request URL, and Google's own error text can echo anything.
var (
	ErrUnauthorized = errors.New("calendar read: refused (401)")
	ErrForbidden    = errors.New("calendar read: refused (403)")
	ErrRateLimited  = errors.New("calendar read: rate limited (429)")
	ErrServer       = errors.New("calendar read: provider error")
	ErrUnreachable  = errors.New("calendar read: not reachable")
	ErrBadAnswer    = errors.New("calendar read: unusable answer")
)

// transportError hides the transport's text but keeps the cause for errors.Is, so
// the caller can tell "the credential could not be renewed" from a network error.
type transportError struct{ cause error }

func (e *transportError) Error() string        { return ErrUnreachable.Error() }
func (e *transportError) Unwrap() error        { return e.cause }
func (e *transportError) Is(target error) bool { return target == ErrUnreachable }

// Time is a start or end as Google writes it: date for an all-day event,
// dateTime (RFC 3339 with an offset) for a timed one.
type Time struct {
	Date     string `json:"date"`
	DateTime string `json:"dateTime"`
}

// Event is the part of an event this package keeps.
type Event struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Summary      string `json:"summary"`
	Start        Time   `json:"start"`
	End          Time   `json:"end"`
	Transparency string `json:"transparency"`
}

// Calendar reads events through an http.Client.
type Calendar struct{ http *http.Client }

// NewCalendar wraps the scoped client.
func NewCalendar(c *http.Client) *Calendar { return &Calendar{http: c} }

// Events returns every event whose time overlaps [from, to), repeats already
// expanded by Google (singleEvents). One failed page fails the whole read, so a
// caller never stores half a window.
func (c *Calendar) Events(ctx context.Context, from, to time.Time) ([]Event, error) {
	var out []Event
	token := ""
	for page := 0; page < MaxPages; page++ {
		q := url.Values{}
		q.Set("timeMin", from.UTC().Format(time.RFC3339))
		q.Set("timeMax", to.UTC().Format(time.RFC3339))
		q.Set("singleEvents", "true")
		q.Set("orderBy", "startTime")
		q.Set("maxResults", strconv.Itoa(PageSize))
		q.Set("fields", fieldsMask)
		if token != "" {
			q.Set("pageToken", token)
		}
		items, next, err := c.page(ctx, eventsURL+"?"+q.Encode())
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if next == "" {
			return out, nil
		}
		if len(next) > maxToken {
			return nil, ErrBadAnswer
		}
		token = next
	}
	return nil, ErrBadAnswer // still more pages after the cap: not a window we will half-store
}

func (c *Calendar) page(ctx context.Context, u string) ([]Event, string, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	// c.http.Do with a plain request: the scoped transport is what allows, gates
	// and signs it, so nothing built here can reach another host or method.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", ErrBadAnswer
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the *url.Error carries the URL
		}
		return nil, "", &transportError{cause: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, "", ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return nil, "", ErrForbidden
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, "", ErrRateLimited
	case resp.StatusCode >= 500:
		return nil, "", ErrServer
	case resp.StatusCode != http.StatusOK:
		return nil, "", ErrBadAnswer
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, PageLimit+1))
	if err != nil {
		return nil, "", ErrUnreachable
	}
	if len(body) > PageLimit {
		return nil, "", ErrBadAnswer
	}
	var ans struct {
		Items         []Event `json:"items"`
		NextPageToken string  `json:"nextPageToken"`
	}
	if json.Unmarshal(body, &ans) != nil {
		return nil, "", ErrBadAnswer
	}
	return ans.Items, ans.NextPageToken, nil
}
