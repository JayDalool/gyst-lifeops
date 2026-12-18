package providers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"lifeops-tracker/internal/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestGitHubBuildsIssueRequest(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://api.github.com/repos/acme/app/issues/42" {
			t.Fatalf("URL = %s", request.URL)
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	_, err := (GitHub{Client: client}).Fetch(context.Background(), models.ExternalLink{URL: "https://github.com/acme/app/issues/42"})
	if err == nil {
		t.Fatal("empty response body should fail decoding")
	}
}

// GYST-217: an escaped separator in a name segment must be refused before any
// request exists; decoding after the split would turn it into a path separator.
func TestGitHubRefusesEscapedSeparators(t *testing.T) {
	for _, link := range []string{
		"https://github.com/acme%2Fapp/issues/1", "https://github.com/acme/app%2Fx/issues/1",
		"https://github.com/acme/app/issues%2F1", "https://github.com/acme%2fapp/issues/1",
		"https://github.com/acme/app/issues/1%2F2", "https://github.com/%2e%2e/app/issues/1",
	} {
		hits := 0
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			hits++
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header)}, nil
		})}
		_, err := (GitHub{Client: client, Token: "tok-fictional"}).Fetch(context.Background(), models.ExternalLink{URL: link})
		if !errors.Is(err, ErrInvalidLink) || hits != 0 {
			t.Fatalf("%s: err=%v hits=%d", link, err, hits)
		}
	}
}
