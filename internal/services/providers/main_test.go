package providers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// GYST-217: no test here may reach a real provider or resolve a name. A hit
// refuses the request and fails the whole run.
var realHits atomic.Int32

func isRealProviderHost(host string) bool {
	switch host {
	case "api.github.com", "github.com", "slack.com", "api.anthropic.com", "api.openai.com":
		return true
	}
	return strings.HasSuffix(host, ".slack.com") || strings.HasSuffix(host, ".atlassian.net")
}

type refuseReal struct{ next http.RoundTripper }

func (r refuseReal) RoundTrip(req *http.Request) (*http.Response, error) {
	if isRealProviderHost(req.URL.Hostname()) {
		realHits.Add(1)
		return nil, errors.New("test guard: real provider host")
	}
	return r.next.RoundTrip(req)
}

func TestMain(m *testing.M) {
	http.DefaultTransport = refuseReal{next: http.DefaultTransport}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		realHits.Add(1)
		return nil, errors.New("test guard: no DNS lookups in tests")
	}}
	code := m.Run()
	if n := realHits.Load(); n > 0 && code == 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d attempt(s) to resolve or call a real provider\n", n)
		code = 1
	}
	os.Exit(code)
}
