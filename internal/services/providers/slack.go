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
	slackChannel = regexp.MustCompile(`^[CGD][A-Z0-9]+$`)
	slackTS      = regexp.MustCompile(`^p[0-9]{7,}$`)
)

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
	// GYST-260: only /archives/<channel>/p<digits> is a supported permalink; the
	// channel and ts are checked here so a crafted link cannot reach the API
	// query string or any request at all.
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "archives" || !slackChannel.MatchString(parts[1]) || !slackTS.MatchString(parts[2]) {
		return LinkSnapshot{}, fail("slack", "invalid link", 0, ErrInvalidLink)
	}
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
