package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

const fictionalToken = "tok-fictional-217"

var (
	githubLink = models.ExternalLink{URL: "https://github.com/acme/app/issues/42"}
	slackLink  = models.ExternalLink{URL: "https://x.slack.com/archives/C1/p1700000000000100"}
)

// redirectFixture answers the first request with a 3xx and records every
// request. Any later request is a target that was followed.
type redirectFixture struct {
	code     int
	location string
	seen     []*http.Request
}

func (f *redirectFixture) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		f.seen = append(f.seen, r)
		if len(f.seen) == 1 {
			h := make(http.Header)
			h.Set("Location", f.location)
			return &http.Response{StatusCode: f.code, Status: "3xx", Body: http.NoBody, Header: h, Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"ok":true,"title":"t","state":"open"}`)), Header: make(http.Header), Request: r}, nil
	})}
}

func fetchBoth(c *http.Client) (error, error) {
	_, gerr := (GitHub{Client: c, Token: fictionalToken}).Fetch(context.Background(), githubLink)
	_, serr := (Slack{Client: c, Token: fictionalToken}).Fetch(context.Background(), slackLink)
	return gerr, serr
}

func TestLinkProvidersFollowNoRedirect(t *testing.T) {
	targets := []string{
		"https://api.github.com/other", "http://api.github.com/steal",
		"https://slack.com/other", "http://slack.com/steal",
		"https://other.example/steal", "http://other.example/steal",
	}
	for _, code := range []int{301, 302, 303, 307, 308} {
		for _, target := range targets {
			for _, name := range []string{"github", "slack"} {
				t.Run(fmt.Sprintf("%s_%d_%s", name, code, target), func(t *testing.T) {
					f := &redirectFixture{code: code, location: target}
					var err error
					if name == "github" {
						_, err = (GitHub{Client: f.client(), Token: fictionalToken}).Fetch(context.Background(), githubLink)
					} else {
						_, err = (Slack{Client: f.client(), Token: fictionalToken}).Fetch(context.Background(), slackLink)
					}
					if !errors.Is(err, ErrRedirect) {
						t.Fatalf("err = %v, want ErrRedirect", err)
					}
					if len(f.seen) != 1 {
						t.Fatalf("%d requests, want 1 (origin only)", len(f.seen))
					}
				})
			}
		}
	}
}

func TestMalformedOrEmptyLocationIsRefused(t *testing.T) {
	const marker = "MARKER217"
	for _, location := range []string{"http://[" + marker, "", "/relative"} {
		f := &redirectFixture{code: 302, location: location}
		_, gerr := (GitHub{Client: f.client(), Token: fictionalToken}).Fetch(context.Background(), githubLink)
		f2 := &redirectFixture{code: 302, location: location}
		_, serr := (Slack{Client: f2.client(), Token: fictionalToken}).Fetch(context.Background(), slackLink)
		f3 := &redirectFixture{code: 302, location: location}
		_, jerr := (Jira{Client: f3.client(), Email: "dev@example.test", Token: fictionalToken, BaseURL: "https://team.atlassian.net"}).
			Fetch(context.Background(), models.ExternalLink{URL: "https://team.atlassian.net/browse/GYST-1", ExternalKey: "GYST-1"})
		for _, err := range []error{gerr, serr, jerr} {
			if !errors.Is(err, ErrRedirect) {
				t.Errorf("location %q: err = %v", location, err)
			} else if strings.Contains(err.Error(), marker) {
				t.Errorf("location %q leaked into error", location)
			}
		}
		if len(f.seen) != 1 || len(f2.seen) != 1 || len(f3.seen) != 1 {
			t.Errorf("location %q: %d, %d and %d calls, want 1 each", location, len(f.seen), len(f2.seen), len(f3.seen))
		}
	}
}

func TestCallerClientUnchanged(t *testing.T) {
	custom := func(*http.Request, []*http.Request) error { return errors.New("custom") }
	for name, check := range map[string]func(*http.Request, []*http.Request) error{"nil": nil, "custom": custom} {
		f := &redirectFixture{code: 302, location: "https://other.example/x"}
		c := f.client()
		c.CheckRedirect = check
		transport := c.Transport
		before := reflect.ValueOf(c.CheckRedirect).Pointer()
		fetchBoth(c)
		if fmt.Sprintf("%p", c.Transport) != fmt.Sprintf("%p", transport) || fmt.Sprintf("%T", c.Transport) != fmt.Sprintf("%T", transport) {
			t.Errorf("%s: caller Transport changed", name)
		}
		if (c.CheckRedirect == nil) != (check == nil) {
			t.Errorf("%s: caller CheckRedirect changed", name)
		}
		// A replaced function is still non-nil, so compare the function itself.
		if c.CheckRedirect != nil && reflect.ValueOf(c.CheckRedirect).Pointer() != before {
			t.Errorf("%s: caller CheckRedirect replaced", name)
		}
	}
}

// A real loopback server proves the fixture path works end to end: the guard
// refuses a 3xx from a live server and the target is never hit.
func TestLoopbackFixtureSanity(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits++ }))
	defer target.Close()
	originHits := 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits++
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	req, err := newRequest(context.Background(), "github", origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = send(nil, "github", req)
	if !errors.Is(err, ErrRedirect) || originHits != 1 || targetHits != 0 {
		t.Fatalf("err=%v origin=%d target=%d", err, originHits, targetHits)
	}
}

// GYST-217: a client from ClientWith must refuse redirects on its own, so no
// caller can hold an unguarded client even without going through send.
func TestClientWithRefusesRedirectsDirectly(t *testing.T) {
	f := &redirectFixture{code: 302, location: "https://other.example/steal"}
	c := ClientWith(f.client().Transport)
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/x", nil)
	req.Header.Set("Authorization", "Bearer "+fictionalToken)
	if resp, err := c.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("redirect was followed or returned as an answer")
	}
	if len(f.seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(f.seen))
	}
	if ClientWith(nil) != nil {
		t.Fatal("nil transport must give nil")
	}
}
