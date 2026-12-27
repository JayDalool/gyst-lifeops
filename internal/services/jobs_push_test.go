package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-200 J4: the web push adapter on a loopback push server. Made-up
// subscriptions and made-up VAPID keys; no real push service is contacted.

type jobPushServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	hits    map[string]int
	headers http.Header
}

func newJobPushServer(t *testing.T) *jobPushServer {
	t.Helper()
	p := &jobPushServer{hits: map[string]int{}}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.hits[r.URL.Path]++
		if p.headers == nil {
			p.headers = r.Header.Clone()
		}
		p.mu.Unlock()
		code := strings.TrimPrefix(r.URL.Path, "/s/")
		switch code {
		case "redirect":
			http.Redirect(w, r, p.srv.URL+"/landed", http.StatusFound)
		case "slow":
			time.Sleep(400 * time.Millisecond)
			w.WriteHeader(201)
		case "reset":
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			c.Close()
		default:
			n := 0
			for _, ch := range code {
				n = n*10 + int(ch-'0')
			}
			if n == 0 {
				n = 201
			}
			w.WriteHeader(n)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *jobPushServer) count(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits[path]
}

func jobPushKeys(t *testing.T) (p256dh, auth string) {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := make([]byte, 16)
	rand.Read(a)
	return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(a)
}

type jobPushFixture struct {
	*engineFixture
	S *jobPushServer
	A *PushAdapter
}

func newJobPushFixture(t *testing.T) *jobPushFixture {
	t.Helper()
	f := &jobPushFixture{engineFixture: newEngineFixture(t), S: newJobPushServer(t)}
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	f.A = &PushAdapter{Store: f.Repo, Config: PushConfig{Subscriber: "mailto:test@example.invalid", PublicKey: pub, PrivateKey: priv}, Timeout: 150 * time.Millisecond}
	if err := RegisterPushKind(f.E, f.A); err != nil {
		t.Fatal(err)
	}
	return f
}

// device adds a subscription whose endpoint is the given URL.
func (f *jobPushFixture) device(t *testing.T, endpoint string) int64 {
	t.Helper()
	k, a := jobPushKeys(t)
	if err := f.Repo.UpsertPushSubscription(models.PushSubscription{Endpoint: endpoint, P256DH: k, Auth: a, UserAgent: "test"}); err != nil {
		t.Fatal(err)
	}
	subs, _ := f.Repo.PushSubscriptions()
	for _, s := range subs {
		if s.Endpoint == endpoint {
			return s.ID
		}
	}
	t.Fatal("subscription not stored")
	return 0
}

func (f *jobPushFixture) job(t *testing.T, subID int64, n int) int64 {
	t.Helper()
	id, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: PushKind, Lane: repository.LaneCritical, Class: repository.ClassEffect,
		DedupeKey: "push.test:" + token(), Origin: "service", Due: f.At, Now: f.At, Expires: f.At.Add(10 * time.Minute),
		Effects: []repository.EffectSpec{{Key: PushEffectKey(subID, "2026-12-01", "Fajr"), Adapter: PushAdapterName, ClientKey: token()}}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *jobPushFixture) runCritical(t *testing.T, times int) {
	t.Helper()
	for i := 0; i < times; i++ {
		if _, err := f.E.ClaimAndRun(f.ctx, repository.LaneCritical); err != nil {
			t.Fatal(err)
		}
		f.At = f.At.Add(31 * time.Second)
	}
}

func jobDeadEndpoint(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there now
	return "http://" + addr + "/s/201"
}

// c4 for web push, one row per outcome. Every non-2xx, timeout and reset is
// unknown and reaches the server exactly once, however often the job runs.
func TestPushAdapterOutcomes(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	cases := []struct {
		name, path, effect, job string
	}{
		{"2xx", "/s/201", "sent", "done"},
		{"3xx_not_followed", "/s/302", "unknown", "unknown"},
		{"redirect_location_not_followed", "/s/redirect", "unknown", "unknown"},
		{"400", "/s/400", "unknown", "unknown"},
		{"401", "/s/401", "unknown", "unknown"},
		{"413", "/s/413", "unknown", "unknown"},
		{"429", "/s/429", "unknown", "unknown"},
		{"500", "/s/500", "unknown", "unknown"},
		{"503", "/s/503", "unknown", "unknown"},
		{"timeout", "/s/slow", "unknown", "unknown"},
		{"reset", "/s/reset", "unknown", "unknown"},
		{"404_rejected", "/s/404", "not_sent", "failed"},
		{"410_rejected", "/s/410", "not_sent", "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newJobPushFixture(t)
			sub := f.device(t, f.S.srv.URL+tc.path)
			id := f.job(t, sub, 0)
			f.runCritical(t, 6)
			js, _ := f.jobState(id)
			if st := effectStateOf(f.DB, id); st != tc.effect || js != tc.job {
				t.Fatalf("effect %s job %s, want %s %s", st, js, tc.effect, tc.job)
			}
			if n := f.S.count(tc.path); n != 1 {
				t.Fatalf("the push server saw %d requests, want 1 (never re-sent)", n)
			}
			if f.S.count("/landed") != 0 {
				t.Fatal("a redirect was followed")
			}
			if strings.HasSuffix(tc.name, "_rejected") {
				var code string
				f.DB.QueryRow(`SELECT coalesce(code,'') FROM job_effects WHERE job_id=?`, id).Scan(&code)
				if code != "rejected" {
					t.Fatalf("code %q, want rejected", code)
				}
				if subs, _ := f.Repo.PushSubscriptions(); len(subs) != 0 {
					t.Fatal("the dead subscription was not removed")
				}
			}
		})
	}
}

// The request itself: TTL 120, VAPID authorization, an encrypted body, and no
// idempotency header (the push contract names none).
func TestPushAdapterRequestShape(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	sub := f.device(t, f.S.srv.URL+"/s/201")
	f.job(t, sub, 0)
	f.runCritical(t, 1)
	h := f.S.headers
	if h.Get("TTL") != "120" || !strings.HasPrefix(h.Get("Authorization"), "vapid ") || h.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("headers: TTL=%q enc=%q auth set=%v", h.Get("TTL"), h.Get("Content-Encoding"), h.Get("Authorization") != "")
	}
	for k := range h {
		if strings.Contains(strings.ToLower(k), "idempot") {
			t.Fatalf("an idempotency header was sent: %s", k)
		}
	}
}

// Dial failure: no connection was ever made, so it is "not connected": nothing
// went out, and the engine plans one new attempt with the same client key.
func TestPushAdapterDialFailureIsNotConnected(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	sub := f.device(t, jobDeadEndpoint(t))
	id := f.job(t, sub, 0)
	var client string
	f.DB.QueryRow(`SELECT client_key FROM job_effects WHERE job_id=?`, id).Scan(&client)
	f.runCritical(t, 1)
	if n := n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=? AND state='unknown'`, id); n != 0 {
		t.Fatal("a dial failure ended unknown")
	}
	if n := n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=? AND attempt=2 AND client_key=? AND state='planned'`, id, client); n != 1 {
		t.Fatal("no second attempt with the same client key after not_connected")
	}
}

// No trace hook at all (the body cannot even be built: made-up bad keys) is
// unknown, not "not connected".
func TestPushAdapterNoHookIsUnknown(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	if err := f.Repo.UpsertPushSubscription(models.PushSubscription{Endpoint: f.S.srv.URL + "/s/201", P256DH: "bad", Auth: "bad", UserAgent: "t"}); err != nil {
		t.Fatal(err)
	}
	subs, _ := f.Repo.PushSubscriptions()
	id := f.job(t, subs[0].ID, 0)
	f.runCritical(t, 3)
	if st := effectStateOf(f.DB, id); st != "unknown" {
		t.Fatalf("effect %s, want unknown", st)
	}
	if n := f.S.count("/s/201"); n != 0 {
		t.Fatalf("%d requests for a body that could not be built", n)
	}
}

// A device that is gone, and a key that is not ours: nothing is sent.
func TestPushAdapterGoneAndBadKey(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	sub := f.device(t, f.S.srv.URL+"/s/201")
	gone := f.job(t, sub, 0)
	f.Repo.DeletePushSubscription(f.S.srv.URL + "/s/201")
	f.runCritical(t, 2)
	if st := effectStateOf(f.DB, gone); st != "not_sent" {
		t.Fatalf("gone device: effect %s", st)
	}
	if f.S.count("/s/201") != 0 {
		t.Fatal("a push went to a device that was removed")
	}
	if got := f.A.Send(f.ctx, nil, repository.Effect{Key: "nonsense"}); got.State != repository.EffectNotSent || got.Code != "rejected" {
		t.Fatalf("bad key: %+v", got)
	}
}

// A key the adapter cannot parse, through the engine: the effect settles as
// not_sent "rejected" (not left in sending, which recovery would call a crash),
// nothing is sent, and the job ends.
func TestPushAdapterBadKeyEndToEnd(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	id, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: PushKind, Lane: repository.LaneCritical, Class: repository.ClassEffect,
		DedupeKey: "push.test:bad", Origin: "service", Due: f.At, Now: f.At, Expires: f.At.Add(10 * time.Minute),
		Effects: []repository.EffectSpec{{Key: "push:nonsense", Adapter: PushAdapterName, ClientKey: token()}}})
	if err != nil {
		t.Fatal(err)
	}
	f.runCritical(t, 4)
	var code string
	f.DB.QueryRow(`SELECT coalesce(code,'') FROM job_effects WHERE job_id=?`, id).Scan(&code)
	js, jc := f.jobState(id)
	if st := effectStateOf(f.DB, id); st != "not_sent" || code != "rejected" || js != "failed" {
		t.Fatalf("effect %s code %q job %s %s, want not_sent rejected failed", st, code, js, jc)
	}
	if jc == "crash" {
		t.Fatal("ended as a crash")
	}
}

type flakyPushStore struct {
	*repository.Repository
	failRead atomic.Bool
}

func (s *flakyPushStore) PushSubscriptions() ([]models.PushSubscription, error) {
	if s.failRead.Load() {
		return nil, errors.New("database is locked")
	}
	return s.Repository.PushSubscriptions()
}

// A failed subscription read, through the engine: nothing was sent, the effect
// is "not connected" with one new attempt on the same client key (not a crash),
// and once the read works the push goes out exactly once.
func TestPushAdapterReadFailureEndToEnd(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	st := &flakyPushStore{Repository: f.Repo}
	f.A.Store = st
	sub := f.device(t, f.S.srv.URL+"/s/201")
	id := f.job(t, sub, 0)
	var client string
	f.DB.QueryRow(`SELECT client_key FROM job_effects WHERE job_id=?`, id).Scan(&client)
	st.failRead.Store(true)
	f.runCritical(t, 1)
	if n := n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=? AND attempt=2 AND client_key=? AND state='planned'`, id, client); n != 1 {
		_, jc := f.jobState(id)
		t.Fatalf("no second attempt on the same client key after a failed read (job code %q)", jc)
	}
	if f.S.count("/s/201") != 0 {
		t.Fatal("a request went out although the subscription could not be read")
	}
	st.failRead.Store(false)
	f.At = f.At.Add(2 * time.Minute) // past the 1 minute retry wait, inside the job's 10 minute expiry
	f.runCritical(t, 3)
	js, jc := f.jobState(id)
	if n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=? AND attempt=2 AND state='sent'`, id) != 1 || js != "done" || f.S.count("/s/201") != 1 {
		t.Fatalf("after the read worked: job %s %s, %d requests", js, jc, f.S.count("/s/201"))
	}
}

// N12: one job per device. A dead device and a failing one do not hold up a
// good one: it is sent in the same pass.
func TestPushAdapterOneJobPerDevice(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	d1 := f.device(t, jobDeadEndpoint(t))
	d2 := f.device(t, f.S.srv.URL+"/s/500")
	d3 := f.device(t, f.S.srv.URL+"/s/201")
	f.job(t, d1, 0)
	j2 := f.job(t, d2, 1)
	j3 := f.job(t, d3, 2)
	f.runCritical(t, 3)
	if st := effectStateOf(f.DB, j3); st != "sent" {
		t.Fatalf("the good device was not sent: %s", st)
	}
	if st := effectStateOf(f.DB, j2); st != "unknown" || f.S.count("/s/500") != 1 {
		t.Fatalf("the failing device: %s, %d requests", st, f.S.count("/s/500"))
	}
}

// A push has no query: an unknown push makes no recheck job and is never asked.
func TestPushAdapterUnknownIsOnlyListed(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	sub := f.device(t, f.S.srv.URL+"/s/500")
	f.job(t, sub, 0)
	f.runCritical(t, 1)
	f.At = f.At.Add(2 * time.Hour)
	if due, _ := f.E.UnknownCheckDue(f.ctx); due {
		t.Fatal("an adapter with no query was reported due")
	}
	if n, _ := f.E.ReconcileUnknown(f.ctx); n != 0 {
		t.Fatal("answered an effect without a query")
	}
	if f.S.count("/s/500") != 1 {
		t.Fatal("re-sent")
	}
}

// N6 golden: the bytes of today's prayer push body stay as they are.
func TestPushPayloadGolden(t *testing.T) {
	t.Parallel()
	got := string(prayerPayload("2026-12-01", "Fajr"))
	want := `{"body":"It is time for Fajr.","tag":"prayer-2026-12-01-fajr","title":"Fajr prayer","url":"/today"}`
	if got != want {
		t.Fatalf("payload changed:\n got %s\nwant %s", got, want)
	}
}

// GYST-311: the adapter shares the one-mailto rule of today's push; the
// configured "mailto:" must not be doubled in the VAPID sub claim.
func TestPushAdapterVapidSubjectHasOneMailto(t *testing.T) {
	t.Parallel()
	f := newJobPushFixture(t)
	sub := f.device(t, f.S.srv.URL+"/s/201")
	f.job(t, sub, 0)
	f.runCritical(t, 1)
	if got := vapidSub(t, f.S.headers.Get("Authorization")); got != "mailto:test@example.invalid" {
		t.Fatalf("sub = %q, want mailto:test@example.invalid", got)
	}
}
