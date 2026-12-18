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

// GitHub sends Authorization only when Token is set.
type GitHub struct {
	Client *http.Client
	Token  string
}

var (
	githubName   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	githubNumber = regexp.MustCompile(`^[0-9]{1,10}$`)
)

func validGitHubName(s string) bool { return githubName.MatchString(s) && s != "." && s != ".." }

// GYST-217: only /issues/N and /pull/N (plus the PR pages files, commits and
// checks) sync. Any other third segment, extra tail or number 0 would store an
// unrelated issue, so it is refused before a request exists. Query and fragment
// are not part of the path and are ignored, as before.
func supportedGitHubPath(parts []string) bool {
	if len(parts) < 4 || (parts[2] != "issues" && parts[2] != "pull") {
		return false
	}
	switch len(parts) {
	case 4:
		return true
	case 5:
		return parts[2] == "pull" && (parts[4] == "files" || parts[4] == "commits" || parts[4] == "checks")
	}
	return false
}

func (p GitHub) Fetch(ctx context.Context, link models.ExternalLink) (LinkSnapshot, error) {
	u, err := url.Parse(link.URL)
	if err != nil {
		return LinkSnapshot{}, fail("github", "invalid link", 0, ErrInvalidLink)
	}
	// Split the escaped path: a decoded %2F would otherwise add a separator after
	// validation. The name pattern has no %, so any escape is refused.
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if !supportedGitHubPath(parts) || !validGitHubName(parts[0]) || !validGitHubName(parts[1]) ||
		!githubNumber.MatchString(parts[3]) || strings.Trim(parts[3], "0") == "" {
		return LinkSnapshot{}, fail("github", "invalid link", 0, ErrInvalidLink)
	}
	endpoint := (&url.URL{Scheme: "https", Host: "api.github.com", Path: "/repos/" + parts[0] + "/" + parts[1] + "/issues/" + parts[3]}).String()
	req, err := newRequest(ctx, "github", endpoint)
	if err != nil {
		return LinkSnapshot{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token := strings.TrimSpace(p.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := send(p.Client, "github", req)
	if err != nil {
		return LinkSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return LinkSnapshot{}, fail("github", "unexpected status", resp.StatusCode, nil)
	}
	var result struct {
		Title, State string
		PullRequest  json.RawMessage `json:"pull_request"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return LinkSnapshot{}, fail("github", "unreadable answer", 0, nil)
	}
	status := result.State
	if len(result.PullRequest) > 0 {
		status = "pull request · " + status
	}
	return LinkSnapshot{Title: result.Title, StatusText: status}, nil
}
