package google

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(r *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

var from, to = time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC), time.Date(2027, 4, 22, 6, 0, 0, 0, time.UTC)

func reader(f rt) *Calendar { return NewCalendar(&http.Client{Transport: f}) }

// The request is exactly the profile's one operation: GET, the literal primary
// path, only the seven allowed keys, the masked fields and the window.
func TestGoogleCalendarReaderAsksForTheMaskedPrimaryEvents(t *testing.T) {
	var seen *http.Request
	c := reader(func(r *http.Request) (*http.Response, error) {
		seen = r
		return reply(r, 200, `{"items":[{"id":"e1","status":"confirmed","summary":"Fictional lunch","start":{"dateTime":"2026-12-22T12:00:00-06:00"},"end":{"dateTime":"2026-12-22T13:00:00-06:00"}}]}`)
	})
	evs, err := c.Events(context.Background(), from, to)
	if err != nil || len(evs) != 1 || evs[0].Summary != "Fictional lunch" {
		t.Fatalf("%v %v", evs, err)
	}
	if seen.Method != http.MethodGet || seen.URL.Host != "www.googleapis.com" || seen.URL.Path != "/calendar/v3/calendars/primary/events" {
		t.Errorf("request %s %s%s", seen.Method, seen.URL.Host, seen.URL.Path)
	}
	allowed := map[string]bool{"timeMin": true, "timeMax": true, "singleEvents": true, "orderBy": true, "maxResults": true, "pageToken": true, "fields": true}
	for k := range seen.URL.Query() {
		if !allowed[k] {
			t.Errorf("query key %s", k)
		}
	}
	q := seen.URL.Query()
	if q.Get("singleEvents") != "true" || q.Get("timeMin") != "2026-12-08T06:00:00Z" || q.Get("maxResults") != "250" {
		t.Errorf("query %v", q)
	}
	for _, banned := range []string{"description", "location", "attendees", "organizer", "creator", "htmlLink", "hangoutLink"} {
		if strings.Contains(q.Get("fields"), banned) {
			t.Errorf("fields mask asks for %s", banned)
		}
	}
}

func TestGoogleCalendarReaderFollowsPagesAndCapsThem(t *testing.T) {
	calls := 0
	c := reader(func(r *http.Request) (*http.Response, error) {
		calls++
		tok := r.URL.Query().Get("pageToken")
		if calls > 1 && tok != fmt.Sprintf("p%d", calls-1) {
			t.Errorf("call %d carried token %q", calls, tok)
		}
		return reply(r, 200, fmt.Sprintf(`{"items":[{"id":"e%d"}],"nextPageToken":"p%d"}`, calls, calls))
	})
	// Always another page: the tenth page still has a token, so nothing is returned.
	if _, err := c.Events(context.Background(), from, to); !errors.Is(err, ErrBadAnswer) || calls != MaxPages {
		t.Fatalf("calls %d, err %v", calls, err)
	}
	calls = 0
	c = reader(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls < 3 {
			return reply(r, 200, fmt.Sprintf(`{"items":[{"id":"e%d"}],"nextPageToken":"p%d"}`, calls, calls))
		}
		return reply(r, 200, `{"items":[{"id":"e3"}]}`)
	})
	evs, err := c.Events(context.Background(), from, to)
	if err != nil || len(evs) != 3 {
		t.Fatalf("%d events, %v", len(evs), err)
	}
}

func TestGoogleCalendarReaderCaps(t *testing.T) {
	// A page over 1 MiB is refused.
	big := reader(func(r *http.Request) (*http.Response, error) {
		return reply(r, 200, `{"items":[{"id":"e","summary":"`+strings.Repeat("a", PageLimit)+`"}]}`)
	})
	if _, err := big.Events(context.Background(), from, to); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("oversize page: %v", err)
	}
	// A call that never answers ends at the 15 s timeout (the context here is shorter).
	slow := reader(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := slow.Events(ctx, from, to); !errors.Is(err, ErrUnreachable) {
		t.Errorf("timeout: %v", err)
	}
	if CallTimeout != 15*time.Second || PageLimit != 1<<20 || MaxPages != 10 {
		t.Error("caps changed")
	}
	// Bad JSON.
	bad := reader(func(r *http.Request) (*http.Response, error) { return reply(r, 200, `{"items":`) })
	if _, err := bad.Events(context.Background(), from, to); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("bad json: %v", err)
	}
}

// Every status maps to a fixed error whose text holds neither the URL nor the
// provider's body.
func TestGoogleCalendarReaderErrorsAreFixedText(t *testing.T) {
	const planted = "pat@example.com"
	for status, want := range map[int]error{401: ErrUnauthorized, 403: ErrForbidden, 429: ErrRateLimited, 500: ErrServer, 503: ErrServer, 404: ErrBadAnswer} {
		c := reader(func(r *http.Request) (*http.Response, error) {
			return reply(r, status, `{"error":{"message":"`+planted+`","errors":[{"reason":"userRateLimitExceeded"}]}}`)
		})
		_, err := c.Events(context.Background(), from, to)
		if !errors.Is(err, want) {
			t.Errorf("%d: %v", status, err)
		}
		if err != nil && (strings.Contains(err.Error(), planted) || strings.Contains(err.Error(), "googleapis")) {
			t.Errorf("%d: text %q", status, err)
		}
	}
	// A transport error drops the *url.Error (its URL) but keeps the cause for errors.Is.
	cause := errors.New("fixed cause")
	c := reader(func(r *http.Request) (*http.Response, error) { return nil, cause })
	_, err := c.Events(context.Background(), from, to)
	var ue *url.Error
	if errors.As(err, &ue) || !errors.Is(err, ErrUnreachable) || !errors.Is(err, cause) || strings.Contains(err.Error(), "googleapis") {
		t.Errorf("transport error: %v", err)
	}
}
