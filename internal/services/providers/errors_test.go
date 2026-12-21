package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

const marker = "MARKER217"

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "dial " + marker }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func replyWith(code int, status, body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Set("Location", "http://["+marker)
		return &http.Response{StatusCode: code, Status: status, Body: io.NopCloser(strings.NewReader(body)), Header: h, Request: r}, nil
	})}
}

func failWith(err error) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, err })}
}

func TestEveryFailureIsFixedText(t *testing.T) {
	ghMarked := models.ExternalLink{URL: "https://github.com/acme/app/issues/42?" + marker}
	slMarked := models.ExternalLink{URL: "https://x.slack.com/archives/C1/p1700000000000100?thread_ts=" + marker}
	cases := []struct {
		name   string
		client *http.Client
		slack  bool
		link   models.ExternalLink
		want   string
	}{
		{"invalid link", failWith(errors.New(marker)), false, models.ExternalLink{URL: "https://github.com/" + marker + "%25zz/app/issues/1"}, "invalid link"},
		{"invalid link dot", failWith(errors.New(marker)), false, models.ExternalLink{URL: "https://github.com/../app/issues/1"}, "invalid link"},
		{"transport", failWith(errors.New("dial " + marker)), false, ghMarked, "request failed"},
		{"timeout", failWith(timeoutErr{}), false, ghMarked, "timed out"},
		{"3xx", replyWith(302, "302 "+marker, ""), false, ghMarked, "redirect not followed"},
		{"non-200", replyWith(418, "418 "+marker, marker), false, ghMarked, "unexpected status 418"},
		{"decode", replyWith(200, "200 OK", marker+"{"), false, ghMarked, "unreadable answer"},
		{"slack transport", failWith(errors.New("dial " + marker)), true, slMarked, "request failed"},
		{"slack non-200", replyWith(500, "500 "+marker, `{"ok":true}`), true, slMarked, "unexpected status 500"},
		{"github parse failure", failWith(errors.New(marker)), false, models.ExternalLink{URL: "https://github.com/%zz" + marker}, "invalid link"},
		{"slack decode", replyWith(200, "200 OK", marker+"{"), true, slMarked, "unreadable answer"},
		{"slack invalid link", failWith(errors.New(marker)), true, models.ExternalLink{URL: "https://x.slack.com/archives/" + marker}, "invalid link"},
		{"slack invalid timestamp", failWith(errors.New(marker)), true, models.ExternalLink{URL: "https://x.slack.com/archives/C1/p123?" + marker}, "invalid link"},
		{"slack parse failure", failWith(errors.New(marker)), true, models.ExternalLink{URL: "https://x.slack.com/%zz" + marker}, "invalid link"},
		{"slack timeout", failWith(timeoutErr{}), true, slMarked, "timed out"},
		{"slack 3xx", replyWith(302, "302 "+marker, ""), true, slMarked, "redirect not followed"},
		{"slack ok false", replyWith(200, "200 OK", `{"ok":false,"error":"`+marker+`"}`), true, slMarked, "provider refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.slack {
				_, err = (Slack{Client: tc.client, Token: fictionalToken}).Fetch(context.Background(), tc.link)
			} else {
				_, err = (GitHub{Client: tc.client, Token: fictionalToken}).Fetch(context.Background(), tc.link)
			}
			if err == nil {
				t.Fatal("want an error")
			}
			text := err.Error()
			if text != tc.want {
				t.Fatalf("error = %q, want %q", text, tc.want)
			}
			for _, bad := range []string{marker, tc.link.URL, fictionalToken, "github.com", "slack.com"} {
				if strings.Contains(text, bad) {
					t.Errorf("error holds %q", bad)
				}
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				var ue *url.Error
				if errors.As(e, &ue) {
					t.Fatal("chain holds a *url.Error")
				}
			}
		})
	}
}

func TestConfigErrorsReturnedAsIs(t *testing.T) {
	if _, err := (Slack{}).Fetch(context.Background(), slackLink); err != ErrNotConfigured {
		t.Errorf("Slack: err = %v", err)
	}
	if _, err := (Jira{}).Fetch(context.Background(), models.ExternalLink{}); err != ErrNotConfigured {
		t.Errorf("Jira: err = %v", err)
	}
	j := Jira{Email: "dev@example.test", Token: fictionalToken, BaseURL: "https://team.atlassian.net"}
	if _, err := j.Fetch(context.Background(), models.ExternalLink{URL: "https://other.example/browse/X-1", ExternalKey: "X-1"}); err != ErrHostNotAllowed {
		t.Errorf("Jira host: err = %v", err)
	}
}

func TestGitHubOddLinksSendNothing(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/./app/issues/1", "https://github.com/acme/../issues/1", "https://github.com/../../issues/1",
		"https://github.com/acme/app/issues/12345678901", "https://github.com/acme/app/issues/x",
		"https://github.com/acme/app/commits/42", "https://github.com/acme/app/issues/1/extra", "https://github.com/acme/app/issues/1/files",
		"https://github.com/acme/app/pull/1/unknown", "https://github.com/acme/app/pull/1/files/x", "https://github.com/acme/app/pulls/1",
		"https://github.com/acme/app/issues", "https://github.com/acme/app/pull//1", "https://github.com/acme/app/issues/0", "https://github.com/acme/app/pull/000",
		"https://github.com/ac%2Fme/app/issues/1", "https://github.com/acme/app/issues/1%0a",
	} {
		calls := 0
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("x") })}
		_, err := (GitHub{Client: c, Token: fictionalToken}).Fetch(context.Background(), models.ExternalLink{URL: raw})
		if !errors.Is(err, ErrInvalidLink) || calls != 0 {
			t.Errorf("%q: err=%v calls=%d", raw, err, calls)
		}
	}
}

func TestNormalRequestsUnchanged(t *testing.T) {
	type got struct {
		method, url string
		header      http.Header
	}
	capture := func(body string, code int, out *got) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			*out = got{r.Method, r.URL.String(), r.Header.Clone()}
			return &http.Response{StatusCode: code, Status: "x", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
	}
	var g got
	snap, err := (GitHub{Client: capture(`{"title":"T","state":"open"}`, 200, &g), Token: fictionalToken}).Fetch(context.Background(), githubLink)
	if err != nil || snap.Title != "T" || snap.StatusText != "open" {
		t.Fatalf("snap=%+v err=%v", snap, err)
	}
	want := http.Header{"Accept": {"application/vnd.github+json"}, "X-Github-Api-Version": {"2022-11-28"}, "Authorization": {"Bearer " + fictionalToken}}
	if g.method != "GET" || g.url != "https://api.github.com/repos/acme/app/issues/42" || !sameHeader(g.header, want) {
		t.Fatalf("github with token: %+v", g)
	}
	g = got{}
	if _, err := (GitHub{Client: capture(`{}`, 200, &g)}).Fetch(context.Background(), githubLink); err != nil {
		t.Fatalf("github without token: err=%v", err)
	}
	delete(want, "Authorization")
	if g.method != "GET" || g.url != "https://api.github.com/repos/acme/app/issues/42" || !sameHeader(g.header, want) {
		t.Fatalf("github without token: %+v", g.header)
	}
	snap, err = (Slack{Client: capture(`{"ok":true,"messages":[{"text":"hi"}]}`, 200, &g), Token: fictionalToken}).Fetch(context.Background(), slackLink)
	if err != nil || snap.Title != "hi" || snap.StatusText != "synced" {
		t.Fatalf("slack snap=%+v err=%v", snap, err)
	}
	if g.method != "GET" || g.url != "https://slack.com/api/conversations.replies?channel=C1&ts=1700000000.000100&limit=1" ||
		!sameHeader(g.header, http.Header{"Authorization": {"Bearer " + fictionalToken}}) {
		t.Fatalf("slack: %+v", g)
	}
	if _, err = (Slack{Client: capture(`{"ok":true}`, 503, &g), Token: fictionalToken}).Fetch(context.Background(), slackLink); err == nil {
		t.Fatal("Slack non-200 with ok:true must fail")
	}
}

func sameHeader(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if len(a[k]) != len(v) || (len(v) == 1 && a[k][0] != v[0]) {
			return false
		}
	}
	return true
}

// newRequest is the last line of defence when a link slips past the provider's
// own checks: it must fail with fixed text before any header or token exists.
func TestNewRequestFailureIsInvalidLink(t *testing.T) {
	req, err := newRequest(context.Background(), "github", "https://api.github.com/"+marker+"\x7f bad")
	if req != nil || !errors.Is(err, ErrInvalidLink) || err.Error() != "invalid link" || strings.Contains(err.Error(), marker) {
		t.Fatalf("req=%v err=%v", req, err)
	}
}

// A normal pull request link with a trailing part syncs exactly as before.
func TestGitHubSupportedLinksSync(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/acme/app/pull/12/files":                 "https://api.github.com/repos/acme/app/issues/12",
		"https://github.com/acme/app/pull/12/commits":               "https://api.github.com/repos/acme/app/issues/12",
		"https://github.com/acme/app/pull/12/checks/":               "https://api.github.com/repos/acme/app/issues/12",
		"https://github.com/acme/app/pull/12?diff=split#discussion": "https://api.github.com/repos/acme/app/issues/12",
		"https://github.com/acme/app/issues/7#issuecomment-1":       "https://api.github.com/repos/acme/app/issues/7",
		"https://github.com/acme/app/issues/7/":                     "https://api.github.com/repos/acme/app/issues/7",
	} {
		calls, got := 0, ""
		c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			got = r.URL.String()
			return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"title":"T","state":"open"}`)), Header: make(http.Header)}, nil
		})}
		snap, err := (GitHub{Client: c}).Fetch(context.Background(), models.ExternalLink{URL: raw})
		if err != nil || calls != 1 || got != want || snap.Title != "T" {
			t.Errorf("%q: snap=%+v err=%v calls=%d url=%s", raw, snap, err, calls, got)
		}
	}
}
