package providers

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-259: synthetic bodies only. countingBody serves filler forever (or up
// to max bytes) and counts what the provider actually pulled.
type countingBody struct {
	prefix string
	max    int // 0 = endless
	read   int
	pos    int
	suffix string
}

func (b *countingBody) Read(p []byte) (int, error) {
	if b.max > 0 && b.read >= b.max {
		return 0, io.EOF
	}
	n := len(p)
	if b.max > 0 && n > b.max-b.read {
		n = b.max - b.read
	}
	for i := 0; i < n; i++ {
		switch {
		case b.read+i < len(b.prefix):
			p[i] = b.prefix[b.read+i]
		case b.max > 0 && b.read+i >= b.max-len(b.suffix):
			p[i] = b.suffix[b.read+i-(b.max-len(b.suffix))]
		default:
			p[i] = ' '
		}
	}
	b.read += n
	return n, nil
}
func (b *countingBody) Close() error { return nil }

type fetchCase struct {
	name   string
	prefix string
	suffix string
	fetch  func(*http.Client) error
}

func fetchCases(t *testing.T) []fetchCase {
	jiraEnv(t, "https://team.atlassian.net")
	return []fetchCase{
		{"github", `{"title":"t","state":"open"`, `}`, func(c *http.Client) error {
			_, err := (GitHub{Client: c}).Fetch(context.Background(), models.ExternalLink{URL: "https://github.com/acme/app/issues/42"})
			return err
		}},
		{"slack", `{"ok":true,"messages":[{"text":"hi"}]`, `}`, func(c *http.Client) error {
			_, err := (Slack{Client: c, Token: "tok-fictional"}).Fetch(context.Background(), models.ExternalLink{URL: "https://x.slack.com/archives/C1ABC/p1700000000000100"})
			return err
		}},
		{"jira", `{"fields":{"summary":"s","status":{"name":"n"}}`, `}`, func(c *http.Client) error {
			_, err := jiraWith(c).Fetch(context.Background(), models.ExternalLink{URL: "https://team.atlassian.net/browse/GYST-1", ExternalKey: "GYST-1"})
			return err
		}},
	}
}

func clientFor(body *countingBody) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: body, Header: make(http.Header)}, nil
	})}
}

func TestEndlessBodyIsCapped(t *testing.T) {
	for _, tc := range fetchCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{prefix: tc.prefix}
			err := tc.fetch(clientFor(body))
			if err == nil || err.Error() != "unreadable answer" {
				t.Fatalf("err = %v, want unreadable answer", err)
			}
			if body.read > answerLimit+1 {
				t.Fatalf("read %d bytes, limit+1 = %d", body.read, answerLimit+1)
			}
		})
	}
}

func TestAnswerBoundary(t *testing.T) {
	for _, tc := range fetchCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			ok := &countingBody{prefix: tc.prefix, suffix: tc.suffix, max: answerLimit}
			if err := tc.fetch(clientFor(ok)); err != nil {
				t.Fatalf("exactly 1 MiB should pass: %v", err)
			}
			big := &countingBody{prefix: tc.prefix, suffix: tc.suffix, max: answerLimit + 1}
			err := tc.fetch(clientFor(big))
			if err == nil || err.Error() != "unreadable answer" {
				t.Fatalf("1 MiB+1 err = %v, want unreadable answer", err)
			}
		})
	}
}

func TestOversizeErrorHasNoBodyText(t *testing.T) {
	const marker = "SECRET-BODY-MARKER-259"
	for _, tc := range fetchCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{prefix: tc.prefix[:len(tc.prefix)-1] + `,"x":"` + marker + `"`}
			err := tc.fetch(clientFor(body))
			if err == nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "too large") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// Secondary check only: the byte counts above are the deterministic proof.
func TestHeapStaysUnderBudget(t *testing.T) {
	const budget = 16 << 20
	cases := fetchCases(t)
	runtime.GC()
	for _, tc := range cases {
		_ = tc.fetch(clientFor(&countingBody{prefix: tc.prefix, max: 4 << 20}))
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if m.HeapInuse > budget {
		t.Fatalf("HeapInuse = %d MiB, budget 16 MiB", m.HeapInuse>>20)
	}
}

// oversizeRefused serves a syntactically valid JSON answer of size bytes (the
// closing brace is the last byte), so only the size cap can refuse it: with
// the cap removed the decoder would accept it. GYST-259 c1.
func oversizeRefused(t *testing.T, name string, size int) {
	t.Helper()
	for _, tc := range fetchCases(t) {
		if tc.name != name {
			continue
		}
		body := &countingBody{prefix: tc.prefix, suffix: tc.suffix, max: size}
		err := tc.fetch(clientFor(body))
		if err == nil || err.Error() != "unreadable answer" {
			t.Fatalf("%s: %d byte answer err = %v, want unreadable answer", name, size, err)
		}
		if body.read > answerLimit+1 {
			t.Fatalf("%s: read %d bytes, limit+1 = %d", name, body.read, answerLimit+1)
		}
	}
}

// Exercises the cap check in providers.go send() (cappedBody, providers.go:173)
// as reached by the answer reader at github.go:78.
func TestOversizeBodyIsRefusedGitHub(t *testing.T) { oversizeRefused(t, "github", 2*answerLimit) }

// Same cap, reached by the answer reader at slack.go:72.
func TestOversizeBodyIsRefusedSlack(t *testing.T) { oversizeRefused(t, "slack", 2*answerLimit) }

// Same cap, reached by the answer reader at jira.go:77.
func TestOversizeBodyIsRefusedJira(t *testing.T) { oversizeRefused(t, "jira", 2*answerLimit) }

// GYST-259 c3: the 16 MiB heap budget test above passes even with no cap
// (a 4 MiB body is small). This one fails without the cap: a 4 MiB valid
// answer, 4x the 1 MiB answerLimit, must be refused after at most limit+1
// bytes are read.
func TestOverBudgetBodyIsRefused(t *testing.T) {
	for _, name := range []string{"github", "slack", "jira"} {
		t.Run(name, func(t *testing.T) { oversizeRefused(t, name, 4<<20) })
	}
}
