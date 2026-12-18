package services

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

// GYST-217: no test in this package may reach a real link provider or resolve
// a name. A hit refuses the request and fails the whole run unless a test
// expects it and resets the counter.
var realProviderHits atomic.Int32

type refuseRealHosts struct{ next http.RoundTripper }

func (r refuseRealHosts) RoundTrip(req *http.Request) (*http.Response, error) {
	h := req.URL.Hostname()
	if h == "api.github.com" || h == "github.com" || h == "slack.com" || h == "api.anthropic.com" || h == "api.openai.com" ||
		strings.HasSuffix(h, ".slack.com") || strings.HasSuffix(h, ".atlassian.net") {
		realProviderHits.Add(1)
		return nil, errors.New("test guard: real provider host")
	}
	return r.next.RoundTrip(req)
}

func TestMain(m *testing.M) {
	http.DefaultTransport = refuseRealHosts{next: http.DefaultTransport}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		realProviderHits.Add(1)
		return nil, errors.New("test guard: no DNS lookups in tests")
	}}
	code := m.Run()
	if n := realProviderHits.Load(); n > 0 && code == 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d attempt(s) to resolve or call a real provider\n", n)
		code = 1
	}
	os.Exit(code)
}
