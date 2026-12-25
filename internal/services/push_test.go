package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// pushFixture is a service with n fictional devices behind a loopback server.
// Keys are generated here; nothing leaves the machine (GYST-210).
func pushFixture(t *testing.T, devices int) (*Service, *sql.DB, PushConfig, *atomic.Int64) {
	t.Helper()
	s, database := testServiceDB(t)
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < devices; i++ {
		key, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		authSecret := make([]byte, 16)
		rand.Read(authSecret)
		if err := s.Repo.UpsertPushSubscription(models.PushSubscription{
			Endpoint: fmt.Sprintf("%s/fictional-device-%d", srv.URL, i),
			P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s, database, PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}, &posts
}

func deliveries(t *testing.T, database *sql.DB, date, prayer string) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM push_deliveries WHERE prayer_date = ? AND prayer_name = ?`, date, prayer).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// t1 (c1): 2026-06-21 Isha is 00:20 on 06-22. Over 30 s ticks from 20:00 to
// 04:00 each device gets Maghrib, Isha and Fajr once; the Isha claim is under
// 06-21 and first lands inside its two minutes. Without the previous day's
// schedule in the scan this test sees no Isha.
func TestIshaAfterMidnightIsPushedOncePerDevice(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	s, database, cfg, posts := pushFixture(t, 2)
	var ishaAt time.Time
	for tick := winnipegTime(t, "2026-06-21 20:00"); !tick.After(winnipegTime(t, "2026-06-22 04:00")); tick = tick.Add(30 * time.Second) {
		s.sendDuePrayerPushes(context.Background(), cfg, tick)
		if ishaAt.IsZero() && deliveries(t, database, "2026-06-21", "Isha") > 0 {
			ishaAt = tick
		}
	}
	if got := deliveries(t, database, "2026-06-21", "Isha"); got != 2 {
		t.Fatalf("Isha claims under 2026-06-21 = %d, want 2", got)
	}
	if deliveries(t, database, "2026-06-22", "Isha") != 0 {
		t.Fatal("Isha claimed under the day it fell on, not the evening it belongs to")
	}
	if lo, hi := winnipegTime(t, "2026-06-22 00:20"), winnipegTime(t, "2026-06-22 00:22"); ishaAt.Before(lo) || !ishaAt.Before(hi) {
		t.Fatalf("Isha pushed at %s, want within 00:20-00:22", ishaAt.Format("15:04:05"))
	}
	if got := posts.Load(); got != 6 {
		t.Fatalf("%d POSTs, want 6 (Maghrib, Isha, Fajr x 2 devices)", got)
	}
}

// t6 (c5): a restart at 00:21 is a new Service on the same database; the
// stored claim keeps Isha from going out twice.
func TestRestartAfterIshaDoesNotPushAgain(t *testing.T) {
	t.Parallel()
	s, database, cfg, posts := pushFixture(t, 2)
	s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:20"))
	if posts.Load() != 2 {
		t.Fatalf("first send: %d POSTs, want 2", posts.Load())
	}
	restarted := New(repository.New(database))
	restarted.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:21"))
	if posts.Load() != 2 {
		t.Fatalf("after restart: %d POSTs, want still 2", posts.Load())
	}
}

// t7 (c5): a scheduler that was stopped over Isha, first ticking at 00:23 or at
// noon, sends nothing old.
func TestNoOldIshaPushAfterALongStop(t *testing.T) {
	t.Parallel()
	s, _, cfg, posts := pushFixture(t, 2)
	for _, at := range []string{"2026-06-22 00:23", "2026-06-22 12:00"} {
		s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, at))
	}
	if posts.Load() != 0 {
		t.Fatalf("%d old pushes sent after a long stop", posts.Load())
	}
}

// t12: if yesterday's schedule cannot be read, today's pushes still go and the
// log line names no date, time or endpoint.
func TestYesterdayScheduleFailureKeepsTodaysPushes(t *testing.T) {
	t.Parallel()
	buf := captureLog(t)
	s, _, cfg, posts := pushFixture(t, 1)
	s.pushScheduleFor = func(date time.Time) (models.PrayerSchedule, error) {
		if date.In(s.Location()).Day() == 21 {
			return models.PrayerSchedule{}, errors.New("read failed for 2026-06-21 at fictional-device-0")
		}
		return s.PrayerTimes(date)
	}
	s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 02:42"))
	if posts.Load() != 1 {
		t.Fatalf("%d POSTs, want today's Fajr push", posts.Load())
	}
	logged := buf.String()
	if !strings.Contains(logged, "prayer push schedule unavailable") {
		t.Fatalf("no schedule failure line: %q", logged)
	}
	for _, leak := range []string{"2026-06", "06-21", "fictional-device", "read failed", "127.0.0.1"} {
		if strings.Contains(logged, leak) {
			t.Fatalf("log line leaks %q: %s", leak, logged)
		}
	}
}

// t5 (c4): over every 30 s tick of 2027, in two phases, the pushes due are the
// ones before this change plus exactly the after-midnight Isha lines. The
// golden file was produced from the pre-change code (the scan of today's
// schedule alone) and is data: one line per prayer and date with its first and
// last due tick and tick count.
func TestPrayerPushGoldenOver2027(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile("testdata/prayer_push_golden_2027.txt")
	if err != nil {
		t.Fatal(err)
	}
	svc := testService(t)
	config, err := svc.PrayerConfig()
	if err != nil {
		t.Fatal(err)
	}
	loc := svc.Location()
	type dayKey struct {
		y int
		m time.Month
		d int
	}
	// a struct key: a Sprintf key per tick cost about 10 s under -race (2.1 M ticks)
	schedules := map[dayKey]models.PrayerSchedule{}
	scheduleOn := func(y int, m time.Month, d int) models.PrayerSchedule {
		key := dayKey{y, m, d}
		if sc, ok := schedules[key]; ok {
			return sc
		}
		sc := prayerSchedule(config, loc, y, m, d)
		schedules[key] = sc
		return sc
	}
	var lines []string
	for phase, offset := range []time.Duration{0, 15 * time.Second} {
		type agg struct {
			first, last time.Time
			n           int
		}
		m := map[string]*agg{}
		end := time.Date(2028, 1, 1, 0, 0, 0, 0, loc)
		for tick := time.Date(2027, 1, 1, 0, 0, 0, 0, loc).Add(offset); tick.Before(end); tick = tick.Add(30 * time.Second) {
			local := tick.In(loc)
			py, pm, pd := yesterdayOf(tick, loc)
			for _, due := range duePrayers(tick, scheduleOn(py, pm, pd), scheduleOn(local.Year(), local.Month(), local.Day())) {
				k := due.Date + " " + due.Name
				a := m[k]
				if a == nil {
					a = &agg{first: tick}
					m[k] = a
				}
				a.last = tick
				a.n++
			}
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			a := m[k]
			lines = append(lines, fmt.Sprintf("phase%d %s first=%s last=%s ticks=%d", phase, k, a.first.Format(time.RFC3339), a.last.Format(time.RFC3339), a.n))
		}
	}
	old := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(golden)), "\n") {
		old[l] = true
	}
	var extra []string
	for _, l := range lines {
		if old[l] {
			delete(old, l)
			continue
		}
		extra = append(extra, l)
	}
	if len(old) != 0 {
		t.Fatalf("%d pre-change push lines changed or vanished, e.g. %v", len(old), firstOf(old))
	}
	// 36 nights (2027-06-05 to 2027-07-10), seen once in each phase.
	if len(extra) != 72 {
		t.Fatalf("%d new lines, want 72 (36 Isha lines x 2 phases)", len(extra))
	}
	for _, l := range extra {
		f := strings.Fields(l)
		if f[2] != "Isha" || f[1] < "2027-06-05" || f[1] > "2027-07-10" {
			t.Fatalf("unexpected new push line: %s", l)
		}
	}
}

func firstOf(m map[string]bool) string {
	for k := range m {
		return k
	}
	return ""
}

// Plan pin: only Isha is carried from yesterday. With Maghrib +180 and Isha
// +180 both past midnight, yesterday's Maghrib must not push (it never did);
// yesterday's Isha pushes once, under yesterday's date.
func TestOnlyIshaIsCarriedFromYesterday(t *testing.T) {
	t.Parallel()
	service := testService(t)
	config, err := service.PrayerConfig()
	if err != nil {
		t.Fatal(err)
	}
	config.Adjustments["maghrib"] = 180
	config.Adjustments["isha"] = 180
	loc := service.Location()
	yesterday := prayerSchedule(config, loc, 2026, time.June, 21)
	today := prayerSchedule(config, loc, 2026, time.June, 22)
	maghrib, isha := yesterday.Times[3], yesterday.Times[4]
	if !maghrib.NextDay || !isha.NextDay {
		t.Fatalf("setup: Maghrib %s Isha %s do not both cross midnight", maghrib.At, isha.At)
	}
	if due := duePrayers(maghrib.At, yesterday, today); len(due) != 0 {
		t.Fatalf("yesterday's Maghrib after midnight pushed: %v", due)
	}
	due := duePrayers(isha.At, yesterday, today)
	if len(due) != 1 || due[0] != (duePrayer{Date: "2026-06-21", Name: "Isha"}) {
		t.Fatalf("yesterday's Isha: %v, want one Isha under 2026-06-21", due)
	}
}

// statusFixture is pushFixture with one device whose server answers a settable
// status and keeps the last VAPID Authorization header (GYST-311).
func statusFixture(t *testing.T, status int) (*Service, *sql.DB, PushConfig, *atomic.Int64, *atomic.Value, *atomic.Int64) {
	t.Helper()
	s, database := testServiceDB(t)
	var posts, code atomic.Int64
	code.Store(int64(status))
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		auth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(int(code.Load()))
	}))
	t.Cleanup(srv.Close)
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	rand.Read(authSecret)
	if err := s.Repo.UpsertPushSubscription(models.PushSubscription{
		Endpoint: srv.URL + "/fictional-device",
		P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}); err != nil {
		t.Fatal(err)
	}
	return s, database, PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}, &posts, &auth, &code
}

// vapidSub reads the "sub" claim out of a "vapid t=<jwt>, k=<key>" header.
func vapidSub(t *testing.T, header string) string {
	t.Helper()
	token := strings.TrimPrefix(strings.SplitN(header, ",", 2)[0], "vapid t=")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a VAPID token: %q", header)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	return claims.Sub
}

// GYST-311 (a): a 403 is a refusal, not a passing fault. Over the four 30 s
// ticks inside Isha's two minutes the device gets one send and keeps its claim.
func TestForbiddenPushIsNotRetriedAndKeepsItsClaim(t *testing.T) {
	t.Parallel()
	s, database, cfg, posts, _, _ := statusFixture(t, http.StatusForbidden)
	for i := 0; i < 4; i++ {
		s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:20").Add(time.Duration(i)*30*time.Second))
	}
	if posts.Load() != 1 {
		t.Fatalf("%d sends for a 403 device over four ticks, want 1", posts.Load())
	}
	if got := deliveries(t, database, "2026-06-21", "Isha"); got != 1 {
		t.Fatalf("claim rows = %d, want 1 (kept)", got)
	}
	if subs, _ := s.Repo.PushSubscriptions(); len(subs) != 1 {
		t.Fatal("a 403 must not delete the subscription")
	}
}

// GYST-311 (b): the VAPID sub claim has exactly one mailto: prefix.
func TestVapidSubjectHasOneMailto(t *testing.T) {
	t.Parallel()
	s, _, cfg, posts, auth, _ := statusFixture(t, http.StatusCreated)
	s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:20"))
	if posts.Load() != 1 {
		t.Fatalf("%d sends, want 1", posts.Load())
	}
	if got := vapidSub(t, auth.Load().(string)); got != "mailto:a@example.test" {
		t.Fatalf("sub = %q, want mailto:a@example.test", got)
	}
}

// GYST-311 guard, narrowed by GYST-216: transient statuses are still sent again,
// but once (inside the first tick, not on each later one); a gone device is
// still deleted.
func TestPushRetryAndDeleteRulesStay(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		s, _, cfg, posts, _, _ := statusFixture(t, status)
		s.pushRepeatAfter = time.Millisecond
		s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:20"))
		s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:21"))
		if posts.Load() != 2 {
			t.Fatalf("status %d: %d sends over two ticks, want 2 (one repeat)", status, posts.Load())
		}
	}
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		s, _, cfg, _, _, _ := statusFixture(t, status)
		s.sendDuePrayerPushes(context.Background(), cfg, winnipegTime(t, "2026-06-22 00:20"))
		if subs, _ := s.Repo.PushSubscriptions(); len(subs) != 0 {
			t.Fatalf("status %d: subscription kept, want deleted", status)
		}
	}
}
