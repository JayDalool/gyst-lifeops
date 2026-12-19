package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/providers"
)

func externalLinkService(t *testing.T) (*Service, models.ProjectItem) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "links.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	repo := repository.New(database)
	project := models.Project{Name: "Linked quest", Status: "active", ProjectKind: "main"}
	if err := repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	item := models.ProjectItem{ProjectID: project.ID, Title: "Linked mission"}
	if err := repo.CreateProjectItem(&item); err != nil {
		t.Fatal(err)
	}
	return New(repo), item
}

func TestBuildExternalLinkClassifiesProviders(t *testing.T) {
	service, item := externalLinkService(t)
	tests := []struct {
		url, provider, key string
	}{
		{"https://team.atlassian.net/browse/GYST-123", "jira", "GYST-123"},
		{"https://github.com/owner/repo/issues/12", "github", "owner/repo#12"},
		{"https://workspace.slack.com/archives/C0123/p1720000000000000", "slack", "C0123 · 1720000000000000"},
		{"https://slack.com.evil.tld/archives/C0123/p1720000000000000", "other", ""},
		{"https://linear.app/team/issue/ENG-42/fix-it", "linear", "ENG-42"},
		{"https://docs.example.com/work/7", "other", ""},
	}
	for _, tt := range tests {
		link, err := service.BuildExternalLink("project_item", item.ID, tt.url, "Context")
		if err != nil {
			t.Fatalf("build %s: %v", tt.url, err)
		}
		if link.Provider != tt.provider || link.ExternalKey != tt.key {
			t.Errorf("%s classified %s/%s, want %s/%s", tt.url, link.Provider, link.ExternalKey, tt.provider, tt.key)
		}
	}
}

func TestBuildExternalLinkRejectsUnsafeAndMissingTargets(t *testing.T) {
	service, item := externalLinkService(t)
	for _, rawURL := range []string{"/relative", "javascript:alert(1)", "ftp://example.com/file"} {
		if _, err := service.BuildExternalLink("project_item", item.ID, rawURL, ""); err == nil {
			t.Errorf("accepted unsafe URL %q", rawURL)
		}
	}
	if _, err := service.BuildExternalLink("project_item", 999999, "https://example.com", ""); err == nil {
		t.Error("accepted missing target")
	}
}

func TestSyncExternalLinkRefusesForeignJiraHost(t *testing.T) {
	service, item := externalLinkService(t)
	service.ProviderCreds = config.Providers{JiraEmail: "dev@example.test", JiraToken: "fake-token-not-real", JiraBaseURL: "https://team.atlassian.net"}
	link, err := service.BuildExternalLink("project_item", item.ID, "https://team.atlassian.net.evil.example/browse/GYST-9", "Manual title")
	if err != nil {
		t.Fatal(err)
	}
	if link.Provider != "jira" {
		t.Fatalf("provider = %s", link.Provider)
	}
	if err := service.Repo.CreateExternalLink(&link); err != nil {
		t.Fatal(err)
	}
	buf := captureLog(t)
	err = service.SyncExternalLink(context.Background(), link.ID)
	if !errors.Is(err, providers.ErrHostNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, fmt.Sprintf(`"link_id":%d`, link.ID)) || !strings.Contains(out, `"reason":"host not allowed"`) ||
		!strings.Contains(out, "team.atlassian.net.evil.example") || strings.Contains(out, "/browse/") || strings.Contains(out, "fake-token-not-real") {
		t.Fatalf("log = %q", out)
	}
	after, err := service.Repo.ExternalLinkByID(link.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Title != link.Title || after.StatusText != link.StatusText || after.LastSyncedAt != link.LastSyncedAt {
		t.Fatalf("snapshot changed: %+v -> %+v", link, after)
	}
}

func syncRedirectLink(t *testing.T, service *Service, itemID int64, rawURL, provider string) models.ExternalLink {
	t.Helper()
	link, err := service.BuildExternalLink("project_item", itemID, rawURL, "Manual title")
	if err != nil {
		t.Fatal(err)
	}
	if link.Provider != provider {
		t.Fatalf("provider = %s", link.Provider)
	}
	if err := service.Repo.CreateExternalLink(&link); err != nil {
		t.Fatal(err)
	}
	stored, err := service.Repo.ExternalLinkByID(link.ID)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

type syncCase struct {
	name, url, provider, okBody, wantTitle, wantStatus string
}

var syncCases = []syncCase{
	{"github", "https://github.com/acme/app/issues/42", "github", `{"title":"New title","state":"open"}`, "New title", "open"},
	{"slack", "https://workspace.slack.com/archives/C0123/p1720000000000000", "slack", `{"ok":true,"messages":[{"text":"New text"}]}`, "New text", "synced"},
	{"jira", "https://team.atlassian.net/browse/GYST-9", "jira", `{"fields":{"summary":"New summary","status":{"name":"Done"}}}`, "New summary", "Done"},
}

// syncService answers every request with the provider's normal values until
// redirectNow is set; from then on each request is answered with a redirect to
// a target whose answer carries different values. Only a followed redirect
// reaches that target, so targetHits must stay zero.
type syncRig struct {
	service      *Service
	link         models.ExternalLink
	originHits   int
	targetHits   int
	redirectNow  bool
	targetPrefix string
}

func syncService(t *testing.T, tc syncCase) *syncRig {
	t.Helper()
	service, item := externalLinkService(t)
	service.ProviderCreds = config.Providers{GitHubToken: "tok-fictional-217", SlackToken: "tok-fictional-217",
		JiraEmail: "dev@example.test", JiraToken: "tok-fictional-217", JiraBaseURL: "https://team.atlassian.net"}
	rig := &syncRig{service: service, targetPrefix: "target.example"}
	differing := strings.NewReplacer("New", "Other", "Done", "Closed")
	service.ProviderTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == rig.targetPrefix {
			rig.targetHits++
			return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(differing.Replace(tc.okBody))), Header: make(http.Header), Request: r}, nil
		}
		rig.originHits++
		if rig.redirectNow {
			h := make(http.Header)
			h.Set("Location", "https://"+rig.targetPrefix+"/next")
			return &http.Response{StatusCode: 302, Status: "302 Found", Body: http.NoBody, Header: h, Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(tc.okBody)), Header: make(http.Header), Request: r}, nil
	})
	rig.link = syncRedirectLink(t, service, item.ID, tc.url, tc.provider)
	return rig
}

// c2/c5: after a successful sync, a redirect changes nothing, even when the
// redirect target would have answered with different values.
func TestSyncExternalLinkRedirectKeepsSnapshot(t *testing.T) {
	for _, tc := range syncCases {
		t.Run(tc.name, func(t *testing.T) {
			rig := syncService(t, tc)
			if err := rig.service.SyncExternalLink(context.Background(), rig.link.ID); err != nil || rig.originHits != 1 {
				t.Fatalf("seed sync: err=%v hits=%d", err, rig.originHits)
			}
			seeded, err := rig.service.Repo.ExternalLinkByID(rig.link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if seeded.Title != tc.wantTitle || seeded.StatusText != tc.wantStatus || seeded.SyncSource != "api" ||
				seeded.SyncVersion != rig.link.SyncVersion+1 || seeded.LastSyncedAt == "" {
				t.Fatalf("seeded %+v", seeded)
			}
			rig.redirectNow = true
			err = rig.service.SyncExternalLink(context.Background(), rig.link.ID)
			var fe *providers.FetchError
			if !errors.Is(err, providers.ErrRedirect) || !errors.As(err, &fe) || err.Error() != "redirect not followed" {
				t.Fatalf("err = %v", err)
			}
			if rig.originHits != 2 || rig.targetHits != 0 {
				t.Fatalf("origin=%d target=%d, want 2 and 0", rig.originHits, rig.targetHits)
			}
			after, err := rig.service.Repo.ExternalLinkByID(rig.link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprintf("%+v", after) != fmt.Sprintf("%+v", seeded) {
				t.Fatalf("snapshot changed:\n%+v\n%+v", seeded, after)
			}
		})
	}
}

// A normal sync stores exactly the provider's title and status, as before.
func TestNormalSyncStoresSnapshot(t *testing.T) {
	for _, tc := range syncCases {
		t.Run(tc.name, func(t *testing.T) {
			rig := syncService(t, tc)
			link := rig.link
			if err := rig.service.SyncExternalLink(context.Background(), link.ID); err != nil || rig.originHits != 1 {
				t.Fatalf("err=%v hits=%d", err, rig.originHits)
			}
			after, err := rig.service.Repo.ExternalLinkByID(link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.Title != tc.wantTitle || after.StatusText != tc.wantStatus || after.SyncSource != "api" ||
				after.SyncVersion != link.SyncVersion+1 || after.LastSyncedAt == "" {
				t.Fatalf("stored %+v", after)
			}
		})
	}
}

// A Service built without ProviderTransport (the production shape) must not reach
// the network in a test: the TestMain guard refuses and the sync fails closed.
func TestLostInjectionFailsClosed(t *testing.T) {
	service, item := externalLinkService(t)
	link := syncRedirectLink(t, service, item.ID, "https://github.com/acme/app/issues/42", "github")
	before := realProviderHits.Load()
	err := service.SyncExternalLink(context.Background(), link.ID)
	if err == nil || err.Error() != "request failed" {
		t.Fatalf("err = %v", err)
	}
	if got := realProviderHits.Load(); got != before+1 {
		t.Fatalf("guard hits = %d, want %d", got, before+1)
	}
	realProviderHits.Store(before) // expected hit: do not fail the run
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }
