package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// GYST-230: with sign-in off the cross-site guard must still run, pages are
// answered only on the recovery listener, and routes with their own credential
// keep their rules in every mode. Synthetic names only.

const testTailnetIP = "100.64.0.7"

// recov sends one request through Authenticated() as if the recovery listener
// had accepted it.
func recov(h *Handler, method, path, host, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req = req.WithContext(WithRecoveryListener(req.Context()))
	rec := httptest.NewRecorder()
	h.Authenticated().ServeHTTP(rec, req)
	return rec
}

// offHandler is a handler with sign-in off and one seeded live session, so a
// refused request can be shown to have revoked nothing.
func offHandler(t *testing.T) (*Handler, *http.Cookie) {
	t.Helper()
	h := authHandler(t)
	cookie := signIn(t, h)
	h.AuthDisabled = true
	h.RecoveryHosts = []string{testTailnetIP}
	return h, cookie
}

func taskCount(t *testing.T, h *Handler) int {
	t.Helper()
	tasks, err := h.Service.Repo.ListTasks(true)
	if err != nil {
		t.Fatal(err)
	}
	return len(tasks)
}

func allAuditCount(t *testing.T, h *Handler) int {
	t.Helper()
	ev, err := h.Service.Repo.RecentAuditEvents(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(ev)
}

func TestRecoveryRefusesCrossSiteMutations(t *testing.T) {
	h, cookie := offHandler(t)
	tasks0, audit0 := taskCount(t, h), allAuditCount(t, h)
	hostHdr := "localhost:18082"
	bad := []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Origin": "https://untrusted.example"},
		{"Origin": "https://" + hostHdr},
		{"Origin": "null"},
		{"Origin": "ftp://" + hostHdr},
	}
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		for _, path := range []string{"/tasks/new", "/settings/sessions/revoke-all", "/no-such-route-fictional", "/login", "/logout"} {
			for _, hdr := range bad {
				rec := recov(h, method, path, hostHdr, "title=x", hdr)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s %v: status %d, want 403", method, path, hdr, rec.Code)
				}
				if len(rec.Result().Cookies()) != 0 {
					t.Errorf("%s %s %v: a cookie was set or cleared", method, path, hdr)
				}
			}
		}
	}
	if got := taskCount(t, h); got != tasks0 {
		t.Errorf("tasks %d -> %d", tasks0, got)
	}
	if got := allAuditCount(t, h); got != audit0 {
		t.Errorf("audit rows %d -> %d", audit0, got)
	}
	if err := h.Service.ValidateSession(cookie.Value); err != nil {
		t.Errorf("seeded session no longer valid: %v", err)
	}
}

func TestRecoverySameOriginWorks(t *testing.T) {
	h, _ := offHandler(t)
	host := "localhost:18082"
	for i, hdr := range []map[string]string{
		{"Origin": "http://" + host, "Sec-Fetch-Site": "same-origin"},
		nil,
	} {
		rec := recov(h, "POST", "/tasks/new", host, url.Values{"title": {"Fictional task"}, "due_date": {"2026-09-01"}}.Encode(), hdr)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("case %d: status %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	if got := taskCount(t, h); got != 2 {
		t.Errorf("tasks = %d, want 2", got)
	}
	if rec := recov(h, "GET", "/today", host, "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /today %d", rec.Code)
	}
	if rec := recov(h, "GET", "/login", host, "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /login %d", rec.Code)
	}
	rec := recov(h, "POST", "/logout", host, "", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("POST /logout %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// Routes with their own credential answer the same in all three setups and
// never get the address refusal.
func TestCredentialRoutesKeepTheirRulesInBothModes(t *testing.T) {
	type call struct{ method, path, body, auth string }
	calls := []call{
		{"POST", "/api/health/sync", "{}", ""},
		{"POST", "/api/health/sync", "{}", "Bearer fictional-bearer"},
		{"POST", "/api/automation/events", "{}", ""},
		{"POST", "/api/automation/events", "{}", "Bearer wrong-fictional"},
		{"GET", "/calendar/feed/bad-token-fictional", "", ""},
	}
	run := func(mode string) []int {
		h := authHandler(t)
		h.HealthSyncToken = "fictional-sync-token-0123456789abcdef"
		h.N8NEventToken = "fictional-n8n-token-0123456789abcdef"
		var codes []int
		for _, c := range calls {
			hdr := map[string]string{"Content-Type": "application/json"}
			if c.auth != "" {
				hdr["Authorization"] = c.auth
			}
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			req.Host = "public.example"
			switch mode {
			case "off-normal":
				h.AuthDisabled = true
			case "off-recovery":
				h.AuthDisabled = true
				req = req.WithContext(WithRecoveryListener(req.Context()))
			}
			rec := httptest.NewRecorder()
			h.Authenticated().ServeHTTP(rec, req)
			if strings.Contains(rec.Body.String(), "Sign-in is off on this address.") {
				t.Errorf("%s %s %s: got the address refusal", mode, c.method, c.path)
			}
			codes = append(codes, rec.Code)
		}
		return codes
	}
	on, offN, offR := run("on"), run("off-normal"), run("off-recovery")
	for i := range on {
		if on[i] != offN[i] || on[i] != offR[i] {
			t.Errorf("%s %s: on %d, off-normal %d, off-recovery %d", calls[i].method, calls[i].path, on[i], offN[i], offR[i])
		}
	}
}

func TestRecoveryRefusesForeignHost(t *testing.T) {
	h, _ := offHandler(t)
	before := taskCount(t, h)
	for _, host := range []string{"rebind.evil.example:18082", "gyst-test.example.ts.net", "100.64.0.8", "", "[::1]"} {
		for _, c := range []struct{ m, p, b string }{{"GET", "/today", ""}, {"POST", "/tasks/new", "title=x"}, {"GET", "/login", ""}} {
			if rec := recov(h, c.m, c.p, host, c.b, nil); rec.Code != http.StatusForbidden {
				t.Errorf("Host %q %s %s: %d, want 403", host, c.m, c.p, rec.Code)
			}
		}
	}
	// X-Forwarded-Host never grants anything.
	if rec := recov(h, "GET", "/today", "evil.example", "", map[string]string{"X-Forwarded-Host": "localhost"}); rec.Code != http.StatusForbidden {
		t.Errorf("X-Forwarded-Host: %d, want 403", rec.Code)
	}
	if taskCount(t, h) != before {
		t.Error("a refused request wrote a task")
	}
	for _, host := range []string{"localhost:5555", "127.0.0.1:18082", "[::1]:18082", testTailnetIP + ":3444"} {
		if rec := recov(h, "GET", "/today", host, "", nil); rec.Code != http.StatusOK {
			t.Errorf("Host %q: %d, want 200", host, rec.Code)
		}
	}
	h.RecoveryHosts = nil
	if rec := recov(h, "GET", "/today", testTailnetIP+":3444", "", nil); rec.Code != http.StatusForbidden {
		t.Errorf("tailnet off: %d, want 403", rec.Code)
	}
}

func TestSignInOnUnchanged(t *testing.T) {
	h := authHandler(t)
	rec := recov(h, "GET", "/today", "localhost", "", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2Ftoday" {
		t.Errorf("GET /today: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := recov(h, "GET", "/api/no-such", "localhost", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("/api/no-such: %d", rec.Code)
	}
}

// Sign-in off, the normal listener answers no page and no login or logout.
func TestNormalListenerRefusesPagesWithSignInOff(t *testing.T) {
	h, _ := offHandler(t)
	for _, c := range []struct{ m, p string }{{"GET", "/today"}, {"GET", "/login"}, {"POST", "/logout"}, {"POST", "/tasks/new"}} {
		req := httptest.NewRequest(c.m, c.p, nil)
		req.Host = "localhost"
		req.Header.Set("X-Forwarded-For", testTailnetIP)
		rec := httptest.NewRecorder()
		h.Authenticated().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: %d %q", c.m, c.p, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
}
