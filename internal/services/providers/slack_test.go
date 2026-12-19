package providers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-260: only archive permalinks with a well-formed channel and ts may
// produce a request; everything else is refused before any request exists.
func TestSlackPermalinkValidation(t *testing.T) {
	cases := []struct {
		name, url string
		valid     bool
	}{
		{"valid", "https://x.slack.com/archives/C1ABC/p1700000000000100", true},
		{"valid with query", "https://x.slack.com/archives/C1ABC/p1700000000000100?thread_ts=1.2", true},
		{"valid group", "https://x.slack.com/archives/G1ABC/p1700000000000100", true},
		{"not archives", "https://x.slack.com/messages/C1ABC/p1700000000000100", false},
		{"extra segment", "https://x.slack.com/archives/C1ABC/p1700000000000100/x", false},
		{"missing ts", "https://x.slack.com/archives/C1ABC", false},
		{"lowercase channel", "https://x.slack.com/archives/c1abc/p1700000000000100", false},
		{"channel with punctuation", "https://x.slack.com/archives/C1&x=1/p1700000000000100", false},
		{"escaped separator channel", "https://x.slack.com/archives/C1%2FC2/p1700000000000100", false},
		{"channel injects query", "https://x.slack.com/archives/C1%26limit=9/p1700000000000100", false},
		{"ts without p", "https://x.slack.com/archives/C1ABC/1700000000000100", false},
		{"ts non-digit", "https://x.slack.com/archives/C1ABC/p17000000000001ab", false},
		{"ts too short", "https://x.slack.com/archives/C1ABC/p123", false},
		{"http scheme", "http://x.slack.com/archives/C1ABC/p1700000000000100", false},
		{"ftp scheme", "ftp://x.slack.com/archives/C1ABC/p1700000000000100", false},
		{"lookalike suffix", "https://slack.com.evil.tld/archives/C1ABC/p1700000000000100", false},
		{"other host", "https://evil.tld/archives/C1ABC/p1700000000000100", false},
		{"userinfo", "https://user:pw@x.slack.com/archives/C1ABC/p1700000000000100", false},
		{"port", "https://x.slack.com:8443/archives/C1ABC/p1700000000000100", false},
		{"trailing dot", "https://x.slack.com./archives/C1ABC/p1700000000000100", false},
		{"two labels", "https://a.b.slack.com/archives/C1ABC/p1700000000000100", false},
		{"punycode lookalike", "https://xn--slack-9ua.com/archives/C1ABC/p1700000000000100", false},
		{"uppercase host", "https://X.Slack.com/archives/C1ABC/p1700000000000100", false},
		{"bare slack.com", "https://slack.com/archives/C1ABC/p1700000000000100", false},
		{"loopback ip", "https://127.0.0.1/archives/C1ABC/p1700000000000100", false},
		{"relative path", "/archives/C1ABC/p1700000000000100", false},
		{"double slash", "https://x.slack.com//archives/C1ABC/p1700000000000100", false},
		{"trailing slash", "https://x.slack.com/archives/C1ABC/p1700000000000100/", false},
		{"trailing double slash", "https://x.slack.com/archives/C1ABC/p1700000000000100//", false},
		{"unknown query key", "https://x.slack.com/archives/C1ABC/p1700000000000100?limit=9", false},
		{"fragment", "https://x.slack.com/archives/C1ABC/p1700000000000100#x", false},
		{"channel too long", "https://x.slack.com/archives/C" + "1234567890123456789012/p1700000000000100", false},
		{"ts too long", "https://x.slack.com/archives/C1ABC/p" + "1234567890123456789012", false},
		{"valid cid and thread_ts", "https://x.slack.com/archives/C1ABC/p1700000000000100?thread_ts=1.2&cid=C1ABC", true},
		{"ts empty", "https://x.slack.com/archives/C1ABC/p", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hits++
				return &http.Response{StatusCode: 200, Status: "200 OK", Header: make(http.Header),
					Body: http.NoBody}, nil
			})}
			_, err := (Slack{Client: client, Token: "tok-fictional"}).Fetch(context.Background(), models.ExternalLink{URL: tc.url})
			if tc.valid {
				if errors.Is(err, ErrInvalidLink) || hits != 1 {
					t.Fatalf("err=%v hits=%d, want one request", err, hits)
				}
				return
			}
			if !errors.Is(err, ErrInvalidLink) || hits != 0 {
				t.Fatalf("err=%v hits=%d, want ErrInvalidLink and zero requests", err, hits)
			}
		})
	}
}
