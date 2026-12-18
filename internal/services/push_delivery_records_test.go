package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
)

// GYST-185 c5 helpers. Synthetic devices only: each is a local fake push
// endpoint with a fictional name, a status to answer with and an optional delay.
type fakeAlertDevice struct {
	name    string
	status  int
	delay   time.Duration
	mu      sync.Mutex
	arrived []time.Time
}

func (d *fakeAlertDevice) hits() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.arrived)
}

func (d *fakeAlertDevice) first() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.arrived) == 0 {
		return time.Time{}
	}
	return d.arrived[0]
}

func addFakeAlertDevice(t *testing.T, s *Service, d *fakeAlertDevice) (endpoint string) {
	t.Helper()
	if d.status == 0 {
		d.status = http.StatusCreated
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.arrived = append(d.arrived, time.Now())
		d.mu.Unlock()
		time.Sleep(d.delay)
		w.WriteHeader(d.status)
	}))
	t.Cleanup(srv.Close)
	endpoint = srv.URL + "/fictional-" + d.name
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	rand.Read(authSecret)
	if err := s.Repo.UpsertPushSubscription(models.PushSubscription{
		Endpoint: endpoint,
		P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}); err != nil {
		t.Fatal(err)
	}
	return endpoint
}

func subscriptionIDByEndpoint(t *testing.T, database *sql.DB, endpoint string) int64 {
	t.Helper()
	var id int64
	if err := database.QueryRow(`SELECT id FROM push_subscriptions WHERE endpoint = ?`, endpoint).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// GYST-185 c5, delivery records: with one device Off, every other device that
// accepted the alert has exactly one push_deliveries row for the scheduled
// prayer; the Off device has none; a device that refused the alert has none
// (its claim is released so a later tick can retry).
func TestPrayerAlertDeliveryRecordsForOtherDevicesWhenOneDeviceIsOff(t *testing.T) {
	s, database := testServiceDB(t)
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	off := &fakeAlertDevice{name: "off-device"}
	b := &fakeAlertDevice{name: "device-b"}
	c := &fakeAlertDevice{name: "device-c"}
	refuses := &fakeAlertDevice{name: "device-refuses", status: http.StatusInternalServerError}
	offEndpoint := addFakeAlertDevice(t, s, off)
	offID := subscriptionIDByEndpoint(t, database, offEndpoint)
	bID := subscriptionIDByEndpoint(t, database, addFakeAlertDevice(t, s, b))
	cID := subscriptionIDByEndpoint(t, database, addFakeAlertDevice(t, s, c))
	refusesID := subscriptionIDByEndpoint(t, database, addFakeAlertDevice(t, s, refuses))

	if err := s.Repo.DeletePushSubscription(offEndpoint); err != nil {
		t.Fatal(err)
	}

	schedule, err := s.PrayerTimes(time.Date(2026, 12, 13, 12, 0, 0, 0, s.Location()))
	if err != nil {
		t.Fatal(err)
	}
	fajr := schedule.Times[0]
	cfg := PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}
	s.sendDuePrayerPushes(context.Background(), cfg, fajr.At)

	rows := func(id int64) (n int, date, prayer string) {
		err := database.QueryRow(`SELECT COUNT(*), COALESCE(MAX(prayer_date), ''), COALESCE(MAX(prayer_name), '') FROM push_deliveries WHERE subscription_id = ?`, id).Scan(&n, &date, &prayer)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	for name, id := range map[string]int64{"device-b": bID, "device-c": cID} {
		n, date, prayer := rows(id)
		if n != 1 || date != schedule.Date || prayer != fajr.Name {
			t.Fatalf("%s delivery rows = %d (%q %q), want 1 for %q %q", name, n, date, prayer, schedule.Date, fajr.Name)
		}
	}
	if n, _, _ := rows(offID); n != 0 {
		t.Fatalf("the Off device has %d delivery rows, want 0", n)
	}
	if refuses.hits() != 1 {
		t.Fatalf("refusing device was tried %d times, want 1", refuses.hits())
	}
	if n, _, _ := rows(refusesID); n != 0 {
		t.Fatalf("a device that refused the alert has %d delivery rows, want 0", n)
	}
	var total int
	if err := database.QueryRow(`SELECT COUNT(*) FROM push_deliveries`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("total delivery rows = %d, want 2 (one per other device)", total)
	}
}

// GYST-185 c5, timing: the Off device (the first row) and a slow device must not
// hold back the other devices. The slow device sits last in send order, so the
// two healthy devices must be reached long before its delayed response ends,
// and all of it inside the run for the scheduled time on the controlled clock.
func TestPrayerAlertTimingNotDelayedByOffOrSlowDevice(t *testing.T) {
	s, database := testServiceDB(t)
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	const slowBy = 1500 * time.Millisecond
	off := &fakeAlertDevice{name: "off-device"}
	b := &fakeAlertDevice{name: "device-b"}
	c := &fakeAlertDevice{name: "device-c"}
	slow := &fakeAlertDevice{name: "device-slow", delay: slowBy}
	offEndpoint := addFakeAlertDevice(t, s, off)
	addFakeAlertDevice(t, s, b)
	addFakeAlertDevice(t, s, c)
	addFakeAlertDevice(t, s, slow)
	if err := s.Repo.DeletePushSubscription(offEndpoint); err != nil {
		t.Fatal(err)
	}

	schedule, err := s.PrayerTimes(time.Date(2026, 12, 13, 12, 0, 0, 0, s.Location()))
	if err != nil {
		t.Fatal(err)
	}
	fajr := schedule.Times[0]
	cfg := PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}

	started := time.Now()
	s.sendDuePrayerPushes(context.Background(), cfg, fajr.At)

	for _, d := range []*fakeAlertDevice{b, c} {
		if d.hits() != 1 {
			t.Fatalf("%s alerts at the scheduled time = %d, want 1", d.name, d.hits())
		}
		if lag := d.first().Sub(started); lag < 0 || lag > slowBy/3 {
			t.Fatalf("%s alert arrived %v after the run started, want well under the slow device's %v", d.name, lag, slowBy)
		}
	}
	if off.hits() != 0 {
		t.Fatalf("the Off device got %d alerts, want 0", off.hits())
	}
	if slow.hits() != 1 {
		t.Fatalf("slow device alerts = %d, want 1 (slow is not dropped)", slow.hits())
	}
	var rowsN int
	if err := database.QueryRow(`SELECT COUNT(*) FROM push_deliveries`).Scan(&rowsN); err != nil {
		t.Fatal(err)
	}
	if rowsN != 3 {
		t.Fatalf("delivery rows = %d, want 3 (b, c, slow)", rowsN)
	}
}
