package services

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
)

// GYST-216 tests. Every device is a loopback server with a fictional name and
// keys made here; nothing is sent to a real push service.

type boundDevice struct {
	posts   atomic.Int64
	mu      sync.Mutex
	at      []time.Time
	bodies  []string
	headers http.Header
	url     string
	endpt   string
}

func (d *boundDevice) arrivals() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.at...)
}

// addBoundDevice adds a device whose behaviour is `answer`. The handler decrypts
// the body first, so the payload (and its tag) is recorded as the device sees it.
func addBoundDevice(t *testing.T, s *Service, name string, answer func(w http.ResponseWriter, r *http.Request)) *boundDevice {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	rand.Read(authSecret)
	d := &boundDevice{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		plain, _ := decryptWebPush(raw, key, authSecret)
		d.mu.Lock()
		d.at = append(d.at, time.Now())
		d.bodies = append(d.bodies, plain)
		d.headers = r.Header.Clone()
		d.mu.Unlock()
		d.posts.Add(1)
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	d.url = srv.URL
	d.endpt = srv.URL + "/fictional-" + name
	if err := s.Repo.UpsertPushSubscription(models.PushSubscription{
		Endpoint: d.endpt,
		P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}); err != nil {
		t.Fatal(err)
	}
	return d
}

func boundConfig(t *testing.T) PushConfig {
	t.Helper()
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	return PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}
}

func status(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

// hang never answers until the request is cancelled or the test ends.
func hang(done <-chan struct{}) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}
}

func drop(w http.ResponseWriter, r *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func claimRows(t *testing.T, database *sql.DB) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM push_deliveries`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var isha = func(t *testing.T) time.Time { return winnipegTime(t, "2026-06-22 00:20") }

// c1: a device that never answers does not hold the second one back, and each
// send stops at its own deadline. Without the concurrent dispatch the second
// device would wait for the silent one's whole send.
func TestSilentDeviceDoesNotDelayTheNextDevice(t *testing.T) {
	s, _ := testServiceDB(t)
	s.pushAttemptTimeout = 400 * time.Millisecond
	s.pushRepeatAfter = time.Millisecond
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	silent := addBoundDevice(t, s, "silent", hang(done))
	healthy := addBoundDevice(t, s, "healthy", status(http.StatusCreated))
	started := time.Now()
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))
	elapsed := time.Since(started)
	if healthy.posts.Load() != 1 {
		t.Fatalf("healthy device got %d alerts, want 1", healthy.posts.Load())
	}
	if lag := healthy.arrivals()[0].Sub(started); lag > 200*time.Millisecond {
		t.Fatalf("healthy device alerted %v after the start, want before the silent device's %v deadline", lag, s.pushAttemptTimeout)
	}
	if silent.posts.Load() != 2 {
		t.Fatalf("silent device attempts = %d, want 2 (one, one repeat)", silent.posts.Load())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("run took %v: each attempt must end at its own deadline", elapsed)
	}
}

// c2: for each ambiguous failure at most two attempts, the same tag, and no
// more on later ticks of the window.
func TestAmbiguousFailureIsRepeatedOnceAndNeverAgain(t *testing.T) {
	t.Parallel()
	cases := map[string]func(done <-chan struct{}) func(http.ResponseWriter, *http.Request){
		"500":     func(<-chan struct{}) func(http.ResponseWriter, *http.Request) { return status(500) },
		"429":     func(<-chan struct{}) func(http.ResponseWriter, *http.Request) { return status(429) },
		"dropped": func(<-chan struct{}) func(http.ResponseWriter, *http.Request) { return drop },
		"timeout": hang,
	}
	for name, behave := range cases {
		t.Run(name, func(t *testing.T) {
			s, database := testServiceDB(t)
			s.pushAttemptTimeout = 100 * time.Millisecond
			s.pushRepeatAfter = time.Millisecond
			done := make(chan struct{})
			t.Cleanup(func() { close(done) })
			d := addBoundDevice(t, s, "d", behave(done))
			cfg := boundConfig(t)
			for i := 0; i < 4; i++ {
				s.sendDuePrayerPushes(context.Background(), cfg, isha(t).Add(time.Duration(i)*30*time.Second))
			}
			if d.posts.Load() != 2 {
				t.Fatalf("attempts = %d over four ticks, want exactly 2", d.posts.Load())
			}
			want := `"tag":"prayer-2026-06-21-isha"`
			for _, body := range d.bodies {
				if !strings.Contains(body, want) {
					t.Fatalf("payload %q lost the tag %s", body, want)
				}
			}
			if got := claimRows(t, database); got != 2 {
				t.Fatalf("claim rows = %d, want 2 (first attempt and its one repeat)", got)
			}
			if subs, _ := s.Repo.PushSubscriptions(); len(subs) != 1 {
				t.Fatal("an ambiguous failure must keep the subscription")
			}
		})
	}
}

// c2: the repeat succeeds; a 429 that asks to wait past the window is not
// repeated; a refusal is not repeated.
func TestRepeatSucceedsAndOtherAnswersAreNotRepeated(t *testing.T) {
	t.Parallel()
	s, _ := testServiceDB(t)
	s.pushRepeatAfter = time.Millisecond
	var n atomic.Int64
	flaky := addBoundDevice(t, s, "flaky", func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(201)
	})
	slow429 := addBoundDevice(t, s, "slow429", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(429)
	})
	refused := addBoundDevice(t, s, "refused", status(403))
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))
	for _, c := range []struct {
		name string
		d    *boundDevice
		want int64
	}{{"fail then ok", flaky, 2}, {"429 past the window", slow429, 1}, {"403", refused, 1}} {
		if c.d.posts.Load() != c.want {
			t.Fatalf("%s: attempts = %d, want %d", c.name, c.d.posts.Load(), c.want)
		}
	}
}

// c7: stopping the app ends a send in progress, starts no repeat and no new send.
func TestShutdownStopsASendInProgress(t *testing.T) {
	t.Parallel()
	s, _ := testServiceDB(t)
	s.pushRepeatAfter = time.Millisecond // the default 10 s deadline must not be what ends it
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	d := addBoundDevice(t, s, "stuck", hang(done))
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		s.sendDuePrayerPushes(ctx, boundConfig(t), isha(t))
		close(finished)
	}()
	for d.posts.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("the send did not stop when the app was stopped")
	}
	s.sendDuePrayerPushes(ctx, boundConfig(t), isha(t).Add(30*time.Second))
	// A restart inside the window: the interrupted attempt still counts, so the
	// next run does not send it a second time from a fresh claim.
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t).Add(60*time.Second))
	if d.posts.Load() != 1 {
		t.Fatalf("attempts = %d after shutdown and a restart, want 1 (no repeat, no new send)", d.posts.Load())
	}
}

// c3 and c4: a redirect is the answer and its target is never contacted; only
// a direct 404 or 410 deletes the device.
func TestRedirectIsNotFollowedAndOnlyGoneDevicesAreDeleted(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
	}))
	t.Cleanup(target.Close)
	for _, code := range []int{301, 302, 307, 308, 200, 201, 400, 403, 413, 429, 500, 503} {
		s, _ := testServiceDB(t)
		s.pushRepeatAfter = time.Millisecond
		d := addBoundDevice(t, s, "d", func(w http.ResponseWriter, r *http.Request) {
			if code >= 300 && code < 400 {
				w.Header().Set("Location", target.URL+"/elsewhere")
			}
			w.WriteHeader(code)
		})
		s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))
		if subs, _ := s.Repo.PushSubscriptions(); len(subs) != 1 {
			t.Fatalf("status %d deleted the subscription", code)
		}
		if code >= 300 && code < 400 && d.posts.Load() != 1 {
			t.Fatalf("redirect %d: attempts = %d, want 1 (final)", code, d.posts.Load())
		}
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target contacted %d times, want 0", targetHits.Load())
	}
	for _, code := range []int{404, 410} {
		s, _ := testServiceDB(t)
		d := addBoundDevice(t, s, "d", status(code))
		s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))
		if subs, _ := s.Repo.PushSubscriptions(); len(subs) != 0 || d.posts.Load() != 1 {
			t.Fatalf("status %d: subscriptions %d attempts %d, want 0 and 1", code, len(subs), d.posts.Load())
		}
	}
}

// c5: a failure logs the subscription id, a category and the status, and none
// of the endpoint, the response body or the error text.
func TestPushFailureLogsCarryNoAddressOrResponse(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{&mu, &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s, _ := testServiceDB(t)
	s.pushAttemptTimeout = 100 * time.Millisecond
	s.pushRepeatAfter = time.Millisecond
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	addBoundDevice(t, s, "ENDPOINTMARKER-500", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte("BODYMARKER"))
	})
	addBoundDevice(t, s, "ENDPOINTMARKER-redirect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1:1/ENDPOINTMARKER-target")
		w.WriteHeader(302)
	})
	addBoundDevice(t, s, "ENDPOINTMARKER-drop", drop)
	addBoundDevice(t, s, "ENDPOINTMARKER-hang", hang(done))
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))

	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	for _, banned := range []string{"ENDPOINTMARKER", "BODYMARKER", "127.0.0.1", "http://", "fictional-"} {
		if strings.Contains(logged, banned) {
			t.Fatalf("log carries %q: %s", banned, logged)
		}
	}
	for _, want := range []string{"subscription_id=", "category=status", "status=500", "category=redirect", "status=302", "category=network", "category=timeout"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log lacks %q: %s", want, logged)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// c6: a device that answers normally gets one send, the exact payload, the
// headers the send had before GYST-216 and one delivery row with no repeat row.
func TestNormalSendIsUnchanged(t *testing.T) {
	t.Parallel()
	s, database := testServiceDB(t)
	d := addBoundDevice(t, s, "normal", status(http.StatusCreated))
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t))
	if d.posts.Load() != 1 {
		t.Fatalf("sends = %d, want 1", d.posts.Load())
	}
	const wantPayload = `{"body":"It is time for Isha.","tag":"prayer-2026-06-21-isha","title":"Isha prayer","url":"/today"}`
	if d.bodies[0] != wantPayload {
		t.Fatalf("payload = %s, want %s", d.bodies[0], wantPayload)
	}
	for header, want := range map[string]string{"Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream", "Ttl": "120"} {
		if got := d.headers.Get(header); got != want {
			t.Fatalf("header %s = %q, want %q", header, got, want)
		}
	}
	if !strings.HasPrefix(d.headers.Get("Authorization"), "vapid t=") {
		t.Fatal("the VAPID Authorization header is missing")
	}
	var names []string
	var rows int
	r, err := database.Query(`SELECT prayer_name FROM push_deliveries`)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var name string
		r.Scan(&name)
		names = append(names, name)
		rows++
	}
	if rows != 1 || names[0] != "Isha" {
		t.Fatalf("delivery rows = %v, want exactly [Isha]", names)
	}
}

// c2/c7 (GYST-216): stopping the app while a device waits between its first
// attempt and its one repeat must end the wait and send no repeat. The test sets
// a one-hour wait, so only the shutdown branch of that wait can end it in time.
func TestShutdownBetweenAttemptsSendsNoRepeat(t *testing.T) {
	t.Parallel()
	s, database := testServiceDB(t)
	s.pushRepeatAfter = time.Hour
	d := addBoundDevice(t, s, "between", status(500))
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		s.sendDuePrayerPushes(ctx, boundConfig(t), isha(t))
		close(finished)
	}()
	for d.posts.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the first attempt end and the wait begin
	cancel()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("the wait before the repeat did not stop when the app was stopped")
	}
	// A restart inside the window must not make up for the repeat that never
	// started with a second first attempt either.
	s.sendDuePrayerPushes(context.Background(), boundConfig(t), isha(t).Add(30*time.Second))
	if d.posts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (no repeat after shutdown)", d.posts.Load())
	}
	if got := claimRows(t, database); got != 1 {
		t.Fatalf("claim rows = %d, want 1 (the repeat was never claimed)", got)
	}
}

// c2 (GYST-216): overlapping ticks racing for the same device and occurrence
// admit one first attempt and at most one repeat in total, never one each.
func TestConcurrentTicksAdmitAtMostOneRepeat(t *testing.T) {
	t.Parallel()
	s, database := testServiceDB(t)
	s.pushRepeatAfter = 20 * time.Millisecond
	d := addBoundDevice(t, s, "racing", status(500))
	cfg := boundConfig(t)
	const ticks = 8
	var start, wg sync.WaitGroup
	start.Add(1)
	for i := 0; i < ticks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start.Wait()
			s.sendDuePrayerPushes(context.Background(), cfg, isha(t))
		}()
	}
	start.Done()
	wg.Wait()
	if d.posts.Load() != 2 {
		t.Fatalf("attempts = %d across %d overlapping ticks, want exactly 2", d.posts.Load(), ticks)
	}
	if got := claimRows(t, database); got != 2 {
		t.Fatalf("claim rows = %d, want 2", got)
	}
}
