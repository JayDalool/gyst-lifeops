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

const syncMarker = "MARKER217"
const syncToken = "tok-fictional-217"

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

func TestSyncFailuresLeakNothing(t *testing.T) {
	type tc struct {
		name, link string
		code       int
		status     string
		body       string
		transport  error
	}
	cases := []tc{
		{"redirect", "https://github.com/acme/app/issues/42?" + syncMarker, 302, "302 " + syncMarker, "", nil},
		{"non-200", "https://github.com/acme/app/issues/42?" + syncMarker, 418, "418 " + syncMarker, syncMarker, nil},
		{"decode", "https://github.com/acme/app/issues/42?" + syncMarker, 200, "200 OK", syncMarker + "{", nil},
		{"transport", "https://github.com/acme/app/issues/42?" + syncMarker, 0, "", "", errors.New("dial " + syncMarker)},
		{"invalid link", "https://github.com/acme/" + syncMarker + "%25zz/issues/1", 0, "", "", nil},
		{"stored malformed link", "https://github.com/%25zz/app/issues/1?" + syncMarker, 0, "", "", nil},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newLogRig(t)
			rig.h.Service.ProviderCreds = config.Providers{GitHubToken: syncToken}
			rig.h.Service.ProviderClient = &http.Client{Transport: syncRoundTripper(func(r *http.Request) (*http.Response, error) {
				if c.transport != nil {
					return nil, c.transport
				}
				h := make(http.Header)
				h.Set("Location", "http://["+syncMarker)
				return &http.Response{StatusCode: c.code, Status: c.status, Body: io.NopCloser(strings.NewReader(c.body)), Header: h, Request: r}, nil
			})}
			link := models.ExternalLink{EntityType: "task", EntityID: int64(i + 1), Provider: "github", ExternalKey: "k", URL: c.link, Title: "Manual title"}
			if err := rig.h.Service.Repo.CreateExternalLink(&link); err != nil {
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
			row := fmt.Sprintf("%+v", stored)
			headers := fmt.Sprint(w.Header())
			texts := map[string]string{"log": rig.buf.String(), "body": w.Body.String(), "headers": headers}
			needles := []string{syncMarker, syncToken, "%25zz"}
			if found := leaks(texts, needles...); len(found) > 0 {
				t.Fatalf("leaks: %v\nlog: %s", found, rig.buf.String())
			}
			if strings.Contains(row, syncToken) || stored.Title != "Manual title" || stored.SyncSource != "manual" {
				t.Fatalf("row changed: %s", row)
			}
			if !strings.Contains(rig.buf.String(), `"event":"provider.failed"`) {
				t.Fatalf("no provider.failed line: %s", rig.buf.String())
			}
		})
	}
}

func TestLeakScanFlagsPlantedLine(t *testing.T) {
	found := leaks(map[string]string{"log": `{"error":"Get \"https://api.github.com/x?` + syncMarker + `\""}`}, syncMarker)
	if len(found) != 1 {
		t.Fatalf("planted leak not flagged: %v", found)
	}
}
