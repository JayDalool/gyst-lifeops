package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
)

// GYST-185 c5: with one device set to Off, the other devices still get the
// prayer alert at the scheduled time. Off is the existing delete of that
// device's subscription, so the device that goes Off is the FIRST row, to catch
// any path that stops, skips or delays the loop over the rest. Time is a
// controlled value passed to the scheduler, not the wall clock. Synthetic data.
func TestPrayerAlertReachesOtherDevicesWhenOneDeviceIsOff(t *testing.T) {
	t.Parallel()
	s, _ := testServiceDB(t)
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}

	type device struct {
		name     string
		endpoint string
		hits     int
		firstAt  time.Time
		bodies   []string
	}
	var mu sync.Mutex
	devices := map[string]*device{}
	var order []*device
	for _, name := range []string{"off-device", "device-b", "device-c"} {
		d := &device{name: name}
		key, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		authSecret := make([]byte, 16)
		rand.Read(authSecret)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			plain, err := decryptWebPush(raw, key, authSecret)
			if err != nil {
				t.Errorf("fake push server: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			d.bodies = append(d.bodies, plain)
			d.hits++
			if d.hits == 1 {
				d.firstAt = time.Now()
			}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()
		d.endpoint = srv.URL + "/fictional-" + name
		if err := s.Repo.UpsertPushSubscription(models.PushSubscription{
			Endpoint: d.endpoint,
			P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
		}); err != nil {
			t.Fatal(err)
		}
		devices[name] = d
		order = append(order, d)
	}

	// The first device goes Off, exactly as DELETE /api/push/subscribe does it.
	if err := s.Repo.DeletePushSubscription(devices["off-device"].endpoint); err != nil {
		t.Fatal(err)
	}

	// Controlled clock: the schedule's own Fajr time, and a time before it.
	day := time.Date(2026, 12, 13, 12, 0, 0, 0, s.Location())
	schedule, err := s.PrayerTimes(day)
	if err != nil {
		t.Fatal(err)
	}
	fajr := schedule.Times[0]
	cfg := PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}
	ctx := context.Background()

	// Before the scheduled time: nothing goes out for anyone.
	s.sendDuePrayerPushes(ctx, cfg, fajr.At.Add(-time.Second))
	for _, d := range order {
		if d.hits != 0 {
			t.Fatalf("%s got %d alerts before the scheduled time", d.name, d.hits)
		}
	}

	// At the scheduled time: the other devices get it, in this very run, once.
	started := time.Now()
	s.sendDuePrayerPushes(ctx, cfg, fajr.At)
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"device-b", "device-c"} {
		d := devices[name]
		if d.hits != 1 {
			t.Fatalf("%s alerts at the scheduled time = %d, want exactly 1", name, d.hits)
		}
		if d.firstAt.Before(started) || d.firstAt.Sub(started) > 5*time.Second {
			t.Fatalf("%s alert was delayed: %v after the run started", name, d.firstAt.Sub(started))
		}
	}
	wantBody := `{"body":"It is time for ` + fajr.Name + `.","tag":"prayer-` + schedule.Date + `-` + strings.ToLower(fajr.Name) + `","title":"` + fajr.Name + ` prayer","url":"/today"}`
	for _, name := range []string{"device-b", "device-c"} {
		if got := devices[name].bodies; len(got) != 1 || got[0] != wantBody {
			t.Fatalf("%s received payload %q, want exactly %q", name, got, wantBody)
		}
	}
	if got := devices["off-device"].hits; got != 0 {
		t.Fatalf("the Off device got %d alerts, want 0", got)
	}

	// A later tick inside the same window does not repeat it for anyone.
	mu.Unlock()
	s.sendDuePrayerPushes(ctx, cfg, fajr.At.Add(time.Minute))
	mu.Lock()
	if devices["device-b"].hits != 1 || devices["device-c"].hits != 1 {
		t.Fatalf("repeat after the first send: b=%d c=%d, want 1 each", devices["device-b"].hits, devices["device-c"].hits)
	}
}
