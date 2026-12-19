package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"lifeops-tracker/internal/models"
)

var (
	// Length caps keep the ts split safe and the API query small.
	slackPath = regexp.MustCompile(`^/archives/[CGD][A-Z0-9]{1,20}/p[0-9]{7,20}$`)
	slackHost = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.slack\.com$`)
)

// SlackWorkspaceHost reports whether host (as in url.URL.Host, so a port makes
// it fail) is exactly one lowercase label under slack.com, no trailing dot.
func SlackWorkspaceHost(host string) bool { return slackHost.MatchString(host) }

type Slack struct {
	Client *http.Client
	Token  string
}

func (p Slack) Fetch(ctx context.Context, link models.ExternalLink) (LinkSnapshot, error) {
	token := strings.TrimSpace(p.Token)
	if token == "" {
		return LinkSnapshot{}, ErrNotConfigured
	}
	u, err := url.Parse(link.URL)
	if err != nil {
		return LinkSnapshot{}, fail("slack", "invalid link", 0, ErrInvalidLink)
	}
	// GYST-260: only https://<one label>.slack.com/archives/<channel>/p<ts> is a
	// supported permalink. Scheme, userinfo, port and host are checked as well
	// as the path so a lookalike or internal host never reaches a request.
	if u.Scheme != "https" || u.User != nil || !SlackWorkspaceHost(u.Host) || u.Fragment != "" || !slackPath.MatchString(u.Path) {
		return LinkSnapshot{}, fail("slack", "invalid link", 0, ErrInvalidLink)
	}
	for key := range u.Query() {
		if key != "thread_ts" && key != "cid" {
			return LinkSnapshot{}, fail("slack", "invalid link", 0, ErrInvalidLink)
		}
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	tsRaw := strings.TrimPrefix(parts[2], "p")
	ts := tsRaw[:len(tsRaw)-6] + "." + tsRaw[len(tsRaw)-6:]
	endpoint := "https://slack.com/api/conversations.replies?channel=" + url.QueryEscape(parts[1]) + "&ts=" + url.QueryEscape(ts) + "&limit=1"
	req, err := newRequest(ctx, "slack", endpoint)
	if err != nil {
		return LinkSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := send(p.Client, "slack", req)
	if err != nil {
		return LinkSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return LinkSnapshot{}, fail("slack", "unexpected status", resp.StatusCode, nil)
	}
	var result struct {
		OK       bool `json:"ok"`
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return LinkSnapshot{}, fail("slack", "unreadable answer", 0, nil)
	}
	if !result.OK {
		return LinkSnapshot{}, fail("slack", "provider refused", 0, nil)
	}
	title := "Slack message"
	if len(result.Messages) > 0 {
		title = result.Messages[0].Text
	}
	return LinkSnapshot{Title: title, StatusText: "synced"}, nil
}
