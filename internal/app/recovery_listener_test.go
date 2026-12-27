package app

import (
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-230: with sign-in off, only the recovery listener answers pages. Real
// TCP, two 127.0.0.1:0 sockets; the kernel's choice of socket is the boundary.
func TestOnlyTheRecoveryListenerAnswersPages(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "rec.db"), "")
	cfg.AuthDisabled = true
	cfg.RecoveryAddr = "127.0.0.1:0"
	cfg.Addr = "127.0.0.1:0"
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	main, recovery := newServers(cfg, a.Handler)
	if recovery == nil {
		t.Fatal("no recovery server with sign-in off")
	}
	serve := func(s *http.Server) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go s.Serve(l)
		t.Cleanup(func() { s.Close() })
		return l.Addr().String()
	}
	mainAddr, recAddr := serve(main), serve(recovery)

	do := func(addr, method, path, host string, hdr map[string]string) (int, string, string) {
		req, _ := http.NewRequest(method, "http://"+addr+path, nil)
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Cache-Control"), string(b)
	}
	for _, host := range []string{"public.example", "gyst-test.example.ts.net", "localhost"} {
		for _, hdr := range []map[string]string{nil, {"X-Forwarded-For": "100.64.0.7"}, {"CF-Connecting-IP": "192.0.2.5"}} {
			for _, c := range []struct{ m, p string }{{"GET", "/today"}, {"GET", "/login"}, {"POST", "/logout"}, {"POST", "/tasks/new"}} {
				code, cache, body := do(mainAddr, c.m, c.p, host, hdr)
				if code != http.StatusForbidden || cache != "no-store" || !strings.Contains(body, "Sign-in is off on this address.") {
					t.Errorf("normal %s %s Host %s %v: %d %q", c.m, c.p, host, hdr, code, cache)
				}
			}
		}
	}
	if code, _, _ := do(recAddr, "GET", "/today", "localhost", nil); code != http.StatusOK {
		t.Errorf("recovery GET /today: %d", code)
	}
}

func TestRecoveryListenerOnlyWhenAuthOff(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "rec2.db"), "")
	cfg.RecoveryAddr = "127.0.0.1:0"
	if _, recovery := newServers(cfg, http.NotFoundHandler()); recovery != nil {
		t.Fatal("recovery server exists with sign-in on")
	}
}
