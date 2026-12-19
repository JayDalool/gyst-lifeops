package providers

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/models"
)

// GYST-201 S1 (c2, plan review C9): a provider that echoes the request back
// (its Authorization header, in the body, in the status line, in a header and
// in the JSON error field) must leave no planted value in the error each
// provider returns. Every provider, every failure code.
func TestProviderEchoLeavesNoPlantedValueInTheError(t *testing.T) {
	planted := leakscan.Planted()
	token := planted[3].Value // github_token class, used as the token for all three
	scan := leakscan.New([]leakscan.Class{planted[3]})

	echo := func(code int) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth := r.Header.Get("Authorization")
			b64 := base64.StdEncoding.EncodeToString([]byte("dev@example.test:" + token))
			body := `{"ok":false,"error":"` + auth + `","message":"` + auth + `","echo":"` + b64 + `"}`
			h := make(http.Header)
			h.Set("X-Echo", auth)
			return &http.Response{StatusCode: code, Status: "echo " + auth, Body: io.NopCloser(strings.NewReader(body)), Header: h, Request: r}, nil
		})}
	}
	type call func(c *http.Client) error
	calls := map[string]call{
		"github": func(c *http.Client) error {
			_, err := (GitHub{Client: c, Token: token}).Fetch(context.Background(), models.ExternalLink{URL: "https://github.com/acme/app/issues/42"})
			return err
		},
		"slack": func(c *http.Client) error {
			_, err := (Slack{Client: c, Token: token}).Fetch(context.Background(), models.ExternalLink{URL: "https://x.slack.com/archives/C1/p1700000000000100"})
			return err
		},
		"jira": func(c *http.Client) error {
			_, err := (Jira{Client: c, Email: "dev@example.test", Token: token, BaseURL: "https://team.atlassian.net"}).
				Fetch(context.Background(), models.ExternalLink{URL: "https://team.atlassian.net/browse/ABC-1", ExternalKey: "ABC-1"})
			return err
		},
	}
	for name, do := range calls {
		for _, code := range []int{200, 400, 401, 403, 404, 429, 500, 503} {
			err := do(echo(code))
			if err == nil {
				continue // a 200 with no usable fields can succeed; nothing to scan
			}
			for _, f := range scan.Scan(name, []byte(err.Error())) {
				t.Errorf("code %d: %s", code, f.String())
			}
			for _, f := range leakscan.ShapeFindings(name, []byte(err.Error())) {
				t.Errorf("code %d: %s", code, f.String())
			}
		}
	}
}
