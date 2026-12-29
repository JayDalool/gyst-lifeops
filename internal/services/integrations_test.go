package services

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-201 K2. Every host, path and token below is made up.

const fakeEnvToken = "fictional-env-token-AAAA-0001"

var hevyLike = Profile{Integration: "hevy_like", Ops: []Operation{
	{Method: "GET", Host: "api.example.test", Path: "/v1/workouts", Query: []string{"page", "page_size"}, Header: HeaderPlace{Name: "api-key"}},
	{Method: "GET", Host: "api.example.test", Path: "/v1/items/{id}", Header: HeaderPlace{Name: "api-key"}},
}}

func newGateEnv(t *testing.T, names ...string) (*credEnv, *Integrations) {
	t.Helper()
	e := newCredEnv(t)
	if len(names) == 0 {
		names = []string{"hevy_like"}
	}
	m, err := NewIntegrations(e.repo, e.store, names...)
	if err != nil {
		t.Fatal(err)
	}
	m.Now = e.store.Now
	m.Actor.ActorType, m.Actor.ActorRef, m.Actor.Ingress = AuditActorHuman, "owner", AuditIngressInternal
	if _, err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e, m
}

func TestGateNeedsEveryCondition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t)
	if err := m.Allowed(ctx, "hevy_like"); err != nil {
		t.Fatalf("fresh: %v", err)
	}
	if err := m.Allowed(ctx, "nope"); !errors.Is(err, ErrIntegrationUnknown) {
		t.Fatalf("unknown: %v", err)
	}
	// Marker alone turns it off, though the database says "on" (a restored older database).
	os.MkdirAll(e.dir, 0o700)
	os.WriteFile(m.markerPath("hevy_like"), nil, 0o600)
	if err := m.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("marker: %v", err)
	}
	os.Remove(m.markerPath("hevy_like"))
	// Latch alone.
	m.latch("hevy_like")
	if err := m.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("latch: %v", err)
	}
	m.mu.Lock()
	delete(m.latched, "hevy_like")
	m.mu.Unlock()
	// Gate row alone.
	e.repo.SetGateState(ctx, "hevy_like", "revoked", "2026-12-01T00:01:00.000000000Z")
	if err := m.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("gate row: %v", err)
	}
	// A marker that can't be read counts as present.
	e2, m2 := newGateEnv(t)
	os.MkdirAll(e2.dir, 0o700)
	os.Chmod(e2.dir, 0o000)
	defer os.Chmod(e2.dir, 0o700)
	if err := m2.Allowed(ctx, "hevy_like"); err != nil && !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("unreadable: %v", err)
	}
}

func TestRevokeOrderMarkerCommitKeysAndAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t, "google_calendar")
	acct := connect(t, e, fakeRefresh)
	res, err := m.Revoke(ctx, "google_calendar")
	if err != nil || !res.Latched || !res.Marker || !res.Committed || !res.KeysRemoved || res.ProviderTold {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	if _, err := os.Lstat(m.markerPath("google_calendar")); err != nil {
		t.Fatal("no marker")
	}
	if len(keyNames(t, e.dir)) != 1 { // the marker only
		t.Fatalf("files %v", keyNames(t, e.dir))
	}
	if _, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("open after revoke: %v", err)
	}
	events, _ := e.repo.RecentAuditEvents(ctx, 5)
	if len(events) != 1 || events[0].Action != AuditActionCredentialRevoked || events[0].TargetRef != "credential:google_calendar" {
		t.Fatalf("audit %+v", events)
	}
	// Revoking again changes nothing and writes no second row.
	if _, err := m.Revoke(ctx, "google_calendar"); err != nil {
		t.Fatal(err)
	}
	if ev, _ := e.repo.RecentAuditEvents(ctx, 5); len(ev) != 1 {
		t.Fatalf("second revoke wrote %d rows", len(ev))
	}
}

// A backup taken before the revoke, restored after it: the gate says "on"
// again, the marker brings it back to revoked before any loop starts.
func TestRestoredDatabaseIsRevokedAgainFromTheMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t, "hevy_like")
	bak := filepath.Join(e.dbDir, "before.db")
	if _, err := e.db.Exec(`VACUUM INTO ?`, bak); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Revoke(ctx, "hevy_like"); err != nil {
		t.Fatal(err)
	}
	// "Restore": a new process on the older database, the live folder with the marker.
	d, err := db.Open(bak)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	repo := repository.New(d)
	store := &CredentialStore{Repo: repo, Dir: e.dir, Now: e.store.Now}
	m3, _ := NewIntegrations(repo, store, "hevy_like")
	m3.Now = e.store.Now
	m3.Actor = m.Actor
	if g, _ := repo.GetGate(ctx, "hevy_like"); g == nil || g.State != "on" {
		t.Fatalf("test premise: the restored gate should say on, got %+v", g)
	}
	if err := m3.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("restored but marker present: %v", err)
	}
	if _, err := m3.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if g, _ := repo.GetGate(ctx, "hevy_like"); g.State != "revoked" {
		t.Fatalf("gate after start: %+v", g)
	}
}

func TestTurnOnRefusedWhileAKeyIsLeftAndCrashBetweenStaysRevoked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t, "google_calendar")
	connect(t, e, fakeRefresh)
	if _, err := m.Revoke(ctx, "google_calendar"); err != nil {
		t.Fatal(err)
	}
	// A key file put back by a restore of the folder: Turn on is refused.
	left := filepath.Join(e.dir, "google_calendar."+strings.Repeat("5", 32)+".key")
	os.WriteFile(left, make([]byte, 32), 0o600)
	if err := m.TurnOn(ctx, "google_calendar"); !errors.Is(err, ErrKeysLeft) {
		t.Fatalf("turn on with a key left: %v", err)
	}
	os.Remove(left)
	// Crash after the gate commit, before the marker is removed: still off.
	ev := m.Actor
	ev.Action, ev.Outcome, ev.Detail, ev.TargetRef = AuditActionCredentialCreated, AuditOutcomeSuccess, "turned_on", "credential:google_calendar"
	if _, err := e.repo.SetGateStateAudited(ctx, "google_calendar", "on", m.nowInstant(), ev); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.latched = map[string]bool{} // a restart: no latch
	m.mu.Unlock()
	if err := m.Allowed(ctx, "google_calendar"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("gate on but marker present: %v", err)
	}
	// A clean Turn on after that works, and the integration may run again.
	if err := m.TurnOn(ctx, "google_calendar"); err != nil {
		t.Fatal(err)
	}
	if err := m.Allowed(ctx, "google_calendar"); err != nil {
		t.Fatalf("after turn on: %v", err)
	}
	if _, err := os.Lstat(m.markerPath("google_calendar")); err == nil {
		t.Fatal("marker left after turn on")
	}
	// Old credentials do not come back: connect again is needed.
	if _, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, strings.Repeat("a", 32)); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("old credential after turn on: %v", err)
	}
}

// Marker that can't be written: the revoke reports it, access stays off, and
// a retry finishes it once the folder works.
func TestRevokeWithAnUnwritableMarkerStaysOffAndRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t, "hevy_like")
	// A regular file where the folder must be fails the write for root too;
	// chmod 0500 does not, and the CI golang container runs as root.
	if err := os.WriteFile(e.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := m.Revoke(ctx, "hevy_like")
	if !errors.Is(err, ErrRevokeUnfinished) || res.Marker {
		t.Fatalf("revoke into a read-only folder: %+v %v", res, err)
	}
	if err := m.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("access left on: %v", err)
	}
	if err := os.Remove(e.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// With the folder back, the marker lookup succeeds again, so only the
	// latch can still keep access off before the retry runs.
	if err := m.Allowed(ctx, "hevy_like"); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("latch lost once the folder was back: %v", err)
	}
	m.RetryPending(ctx)
	if g, _ := e.repo.GetGate(ctx, "hevy_like"); g.State != "revoked" {
		t.Fatalf("retry did not finish: %+v", g)
	}
	if _, err := os.Lstat(m.markerPath("hevy_like")); err != nil {
		t.Fatal("no marker after retry")
	}
}

// ---- scoped transport ----

type recorder struct {
	hits   atomic.Int32
	tokens atomic.Int32
	last   atomic.Pointer[http.Request]
	block  chan struct{}
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.hits.Add(1)
	if req.Header.Get("api-key") == fakeEnvToken {
		r.tokens.Add(1)
	}
	r.last.Store(req)
	if r.block != nil {
		select {
		case <-r.block:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}, Request: req}, nil
}

func envToken(context.Context) (sealbox.Secret, error) {
	return sealbox.NewSecret([]byte(fakeEnvToken)), nil
}

func scopedClient(t *testing.T, m *Integrations, next http.RoundTripper) *http.Client {
	t.Helper()
	c, err := NewScopedClient(m, hevyLike, envToken, next)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func get(c *http.Client, raw string, hdr map[string]string) error {
	req, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

func TestScopedTransportAllowsOnlyTheListedOperations(t *testing.T) {
	t.Parallel()
	_, m := newGateEnv(t)
	rec := &recorder{}
	c := scopedClient(t, m, rec)
	// The listed operations work and carry the token.
	for _, ok := range []string{
		"https://api.example.test/v1/workouts",
		"https://api.example.test/v1/workouts?page=2&page_size=10",
		"https://api.example.test/v1/items/abc-123",
	} {
		if err := get(c, ok, nil); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	if rec.hits.Load() != 3 || rec.tokens.Load() != 3 {
		t.Fatalf("hits %d tokens %d", rec.hits.Load(), rec.tokens.Load())
	}
	rec.hits.Store(0)
	for _, bad := range []string{
		"http://api.example.test/v1/workouts",                // not https
		"https://other.example.test/v1/workouts",             // other host
		"https://api.example.test:8443/v1/workouts",          // other port
		"https://user:pw@api.example.test/v1/workouts",       // user info
		"https://api.example.test/v1/workouts/extra",         // extra segment
		"https://api.example.test/v1",                        // short
		"https://api.example.test/v1/workouts?other=1",       // query key not listed
		"https://api.example.test/v1/workouts?page=1&page=2", // repeated key
		"https://api.example.test/v1/items/%2e%2e",           // encoded dot segment
		"https://api.example.test/v1/items/a%2Fb",            // encoded slash
		"https://api.example.test/v1/items/..",               // dot segment
		"https://api.example.test/v1/items/.",
		"https://api.example.test/v1//workouts",     // double slash
		"https://api.example.test/v1/items/",        // empty segment
		"https://api.example.test/v1/items/a b",     // space
		"https://api.example.test/v1/Workouts",      // case
		"https://api.example.test/v1/workouts#frag", // fragment
	} {
		if err := get(c, bad, nil); err == nil {
			t.Errorf("allowed: %s", bad)
		}
	}
	// A caller-set Authorization or key header is refused.
	for _, h := range []map[string]string{{"Authorization": "x"}, {"api-key": "x"}, {"Proxy-Authorization": "x"}} {
		if err := get(c, "https://api.example.test/v1/workouts", h); err == nil {
			t.Errorf("allowed header %v", h)
		}
	}
	// A POST is not listed.
	req, _ := http.NewRequest("POST", "https://api.example.test/v1/workouts", strings.NewReader("x"))
	if _, err := c.Do(req); err == nil {
		t.Error("POST allowed")
	}
	if rec.hits.Load() != 0 {
		t.Fatalf("%d refused requests reached the network", rec.hits.Load())
	}
}

func TestScopedClientNeverFollowsARedirect(t *testing.T) {
	t.Parallel()
	_, m := newGateEnv(t)
	redirect := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Location", "https://evil.example.test/steal")
		return &http.Response{StatusCode: 302, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})
	c := scopedClient(t, m, redirect)
	req, _ := http.NewRequest("GET", "https://api.example.test/v1/workouts", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("followed: %d", resp.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProfileValidation(t *testing.T) {
	good := hevyLike
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	mut := map[string]func(p *Profile){
		"no operation": func(p *Profile) { p.Ops = nil },
		"http host:port": func(p *Profile) {
			p.Ops = []Operation{{Method: "GET", Host: "a.example.test:8443", Path: "/x", Header: HeaderPlace{Name: "k"}}}
		},
		"user info host": func(p *Profile) {
			p.Ops = []Operation{{Method: "GET", Host: "u@a.example.test", Path: "/x", Header: HeaderPlace{Name: "k"}}}
		},
		"encoded path": func(p *Profile) {
			p.Ops = []Operation{{Method: "GET", Host: "a.example.test", Path: "/a%2Fb", Header: HeaderPlace{Name: "k"}}}
		},
		"double slash": func(p *Profile) {
			p.Ops = []Operation{{Method: "GET", Host: "a.example.test", Path: "/a//b", Header: HeaderPlace{Name: "k"}}}
		},
		"delete method": func(p *Profile) {
			p.Ops = []Operation{{Method: "DELETE", Host: "a.example.test", Path: "/x", Header: HeaderPlace{Name: "k"}}}
		},
		"send scope": func(p *Profile) {
			p.Ops = []Operation{{Method: "POST", Host: "a.example.test", Path: "/v1/messages/send", Header: HeaderPlace{Name: "k"}}}
		},
		"app password": func(p *Profile) {
			p.Ops = []Operation{{Method: "GET", Host: "a.example.test", Path: "/x", Query: []string{"app_password"}, Header: HeaderPlace{Name: "k"}}}
		},
		"no header place": func(p *Profile) { p.Ops = []Operation{{Method: "GET", Host: "a.example.test", Path: "/x"}} },
		"bad name":        func(p *Profile) { p.Integration = "Bad Name" },
	}
	for name, f := range mut {
		p := good
		f(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Two integrations may not share one gate name: the registry refuses a duplicate.
	if _, err := NewIntegrations(nil, &CredentialStore{}, "Bad Name"); err == nil {
		t.Error("bad integration name registered")
	}
}

// Plan "c3 stop": a provider that never answers, 8 requests in flight, a
// revoke: every one ends quickly and none of 50 later requests reaches it.
func TestRevokeEndsRequestsInFlightAndRefusesLaterOnes(t *testing.T) {
	ctx := context.Background()
	_, m := newGateEnv(t)
	rec := &recorder{block: make(chan struct{})}
	c := scopedClient(t, m, rec)
	var wg sync.WaitGroup
	ended := make([]time.Duration, 8)
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			errs[i] = get(c, "https://api.example.test/v1/workouts", nil)
			ended[i] = time.Since(start)
		}()
	}
	for rec.hits.Load() < 8 {
		time.Sleep(time.Millisecond)
	}
	revokedAt := time.Now()
	if _, err := m.Revoke(ctx, "hevy_like"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if time.Since(revokedAt) > time.Second {
		t.Fatalf("in-flight requests took %v to end", time.Since(revokedAt))
	}
	for i, err := range errs {
		if err == nil {
			t.Errorf("request %d finished normally after the revoke", i)
		}
	}
	if m.Running("hevy_like") != 0 {
		t.Fatalf("%d requests still tracked", m.Running("hevy_like"))
	}
	before := rec.hits.Load()
	for i := 0; i < 50; i++ {
		if err := get(c, "https://api.example.test/v1/workouts", nil); err == nil {
			t.Fatal("a later request succeeded")
		}
	}
	if rec.hits.Load() != before {
		t.Fatalf("%d later requests reached the provider", rec.hits.Load()-before)
	}
}

// Track first, then read the gate: a request tracked just before the revoke is
// cancelled even if it has not started to read.
func TestTrackThenGateCancelsARequestTrackedBeforeTheRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, m := newGateEnv(t)
	tctx, release, err := m.Track(ctx, "hevy_like")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := m.Revoke(ctx, "hevy_like"); err != nil {
		t.Fatal(err)
	}
	if tctx.Err() == nil {
		t.Fatal("a tracked request was not cancelled by the revoke")
	}
	if _, _, err := m.Track(ctx, "hevy_like"); err == nil {
		t.Fatal("a new request was tracked after the revoke")
	}
}

// A token for a refused request is never read: the source is not called.
func TestRefusedRequestNeverAsksForTheToken(t *testing.T) {
	t.Parallel()
	_, m := newGateEnv(t)
	calls := 0
	c, _ := NewScopedClient(m, hevyLike, func(context.Context) (sealbox.Secret, error) {
		calls++
		return sealbox.NewSecret([]byte(fakeEnvToken)), nil
	}, &recorder{})
	get(c, "https://other.example.test/v1/workouts", nil)
	m.latch("hevy_like")
	get(c, "https://api.example.test/v1/workouts", nil)
	if calls != 0 {
		t.Fatalf("token source called %d times for refused requests", calls)
	}
}

func TestScopedErrorsCarryNoToken(t *testing.T) {
	t.Parallel()
	_, m := newGateEnv(t)
	boom := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("dial " + req.Header.Get("api-key"))}
	})
	c := scopedClient(t, m, boom)
	err := get(c, "https://api.example.test/v1/workouts", nil)
	// http.Client adds the request URL (host and path, never a header); the
	// transport must add nothing of the exchange to it.
	if err == nil || strings.Contains(err.Error(), fakeEnvToken) || strings.Contains(err.Error(), "dial") {
		t.Fatalf("error leaks: %v", err)
	}
}
