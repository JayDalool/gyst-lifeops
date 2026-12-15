package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/models"
)

// GYST-217: a failed link sync must leave no provider text, link URL or token
// in the log, the response body, its headers or the stored row. Every value is
// fictional.

type syncRoundTripper func(*http.Request) (*http.Response, error)

func (fn syncRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// Four independent fictional markers, so a leak can be traced to its source:
// the link URL, the provider answer, the transport error and the credential.
const (
	urlMarker   = "URLMARK217"
	respMarker  = "RESPMARK217"
	transMarker = "TRANSMARK217"
	syncToken   = "tok-fictional-217"
)

var leakNeedles = []string{urlMarker, respMarker, transMarker, syncToken, "%25zz"}

type syncTimeout struct{}

func (syncTimeout) Error() string   { return "dial " + transMarker }
func (syncTimeout) Timeout() bool   { return true }
func (syncTimeout) Temporary() bool { return true }

// leaks lists every place a marker, link or token is found.
func leaks(texts map[string]string, needles ...string) []string {
	var found []string
	for where, text := range texts {
		for _, n := range needles {
			if strings.Contains(text, n) {
				found = append(found, where+" holds "+n)
			}
		}
	}
	return found
}

// storedSurface renders the whole stored row except the link's own URL, the
// only field allowed to hold the original link.
func storedSurface(l models.ExternalLink) string {
	l.URL = ""
	return fmt.Sprintf("%+v", l)
}

func TestSyncFailuresLeakNothing(t *testing.T) {
	type tc struct {
		name, link, provider string
		code                 int
		status               string
		body                 string
		transport            error
	}
	ghURL := "https://github.com/acme/app/issues/42?" + urlMarker
	slURL := "https://x.slack.com/archives/C1/p1700000000000100?" + urlMarker
	resp := "302 " + respMarker
	cases := []tc{
		{"redirect", ghURL, "github", 302, resp, "", nil},
		{"non-200", ghURL, "github", 418, "418 " + respMarker, respMarker, nil},
		{"decode", ghURL, "github", 200, "200 OK", respMarker + "{", nil},
		{"transport", ghURL, "github", 0, "", "", errors.New("dial " + transMarker)},
		{"timeout", ghURL, "github", 0, "", "", syncTimeout{}},
		{"invalid link", "https://github.com/acme/" + urlMarker + "%25zz/issues/1", "github", 0, "", "", nil},
		{"stored malformed link", "https://github.com/%25zz/app/issues/1?" + urlMarker, "github", 0, "", "", nil},
		{"slack ok false", slURL, "slack", 200, "200 OK", `{"ok":false,"error":"` + respMarker + `"}`, nil},
		{"slack non-200", slURL, "slack", 500, "500 " + respMarker, `{"ok":true}`, nil},
		{"slack decode", slURL, "slack", 200, "200 OK", respMarker + "{", nil},
		{"slack transport", slURL, "slack", 0, "", "", errors.New("dial " + transMarker)},
		{"slack timeout", slURL, "slack", 0, "", "", syncTimeout{}},
		{"slack redirect", slURL, "slack", 302, resp, "", nil},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newLogRig(t)
			rig.h.Service.ProviderCreds = config.Providers{GitHubToken: syncToken, SlackToken: syncToken}
			rig.h.Service.ProviderClient = &http.Client{Transport: syncRoundTripper(func(r *http.Request) (*http.Response, error) {
				if c.transport != nil {
					return nil, c.transport
				}
				h := make(http.Header)
				h.Set("Location", "http://["+respMarker)
				return &http.Response{StatusCode: c.code, Status: c.status, Body: io.NopCloser(strings.NewReader(c.body)), Header: h, Request: r}, nil
			})}
			link := models.ExternalLink{EntityType: "task", EntityID: int64(i + 1), Provider: c.provider, ExternalKey: "k", URL: c.link, Title: "Manual title"}
			if err := rig.h.Service.Repo.CreateExternalLink(&link); err != nil {
				t.Fatal(err)
			}
			before, err := rig.h.Service.Repo.ExternalLinkByID(link.ID)
			if err != nil {
				t.Fatal(err)
			}
			cookie := rig.signIn(t)
			rig.buf.Reset()
			w := rig.do(rig.form(http.MethodPost, fmt.Sprintf("/external-links/%d/sync", link.ID), url.Values{}, cookie))
			if w.Code != http.StatusBadGateway || !strings.HasPrefix(w.Body.String(), "Couldn't refresh this link right now. Reference: ") {
				t.Fatalf("%d %q", w.Code, w.Body.String())
			}
			stored, err := rig.h.Service.Repo.ExternalLinkByID(link.ID)
			if err != nil {
				t.Fatal(err)
			}
			texts := map[string]string{"log": rig.buf.String(), "body": w.Body.String(), "headers": fmt.Sprint(w.Header()), "stored row": storedSurface(stored)}
			if found := leaks(texts, leakNeedles...); len(found) > 0 {
				t.Fatalf("leaks: %v\nlog: %s", found, rig.buf.String())
			}
			if fmt.Sprintf("%+v", stored) != fmt.Sprintf("%+v", before) {
				t.Fatalf("stored row changed:\n%+v\n%+v", before, stored)
			}
			if len(rig.linesWith(t, "event", "provider.failed")) != 1 || len(rig.linesWith(t, "msg", "request failed")) != 1 {
				t.Fatalf("want one provider.failed and one request failed line: %s", rig.buf.String())
			}
		})
	}
}

// Positive control: the scan must flag a planted leak on every surface it
// covers, including the stored row, and must not flag the row's own URL.
func TestLeakScanFlagsPlantedLine(t *testing.T) {
	for _, marker := range leakNeedles {
		planted := `{"error":"Get \"https://api.github.com/x?` + marker + `\""}`
		row := models.ExternalLink{URL: "https://github.com/a/b/issues/1?" + urlMarker, StatusText: planted}
		for where, text := range map[string]string{"log": planted, "body": planted, "headers": planted, "stored row": storedSurface(row)} {
			if found := leaks(map[string]string{where: text}, leakNeedles...); len(found) == 0 {
				t.Errorf("planted %s not flagged on %s", marker, where)
			}
		}
	}
	own := storedSurface(models.ExternalLink{URL: "https://github.com/a/b/issues/1?" + urlMarker})
	if found := leaks(map[string]string{"stored row": own}, leakNeedles...); len(found) != 0 {
		t.Fatalf("own URL flagged: %v", found)
	}
}
