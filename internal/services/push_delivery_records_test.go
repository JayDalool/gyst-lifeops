package services

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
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

// GYST-185 c5 helpers. Synthetic devices only: each is a local fake push
// endpoint with a fictional name, a status to answer with and an optional delay.
type fakeAlertDevice struct {
	name    string
	status  int
	delay   time.Duration
	mu      sync.Mutex
	arrived []time.Time
	bodies  []string // decrypted payloads, in arrival order
}

func (d *fakeAlertDevice) payloads() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.bodies...)
}

// decryptWebPush opens an RFC 8291 aes128gcm message with the device's own keys,
// so a test sees the plaintext that left the send boundary. It returns an error
// and never calls t.Fatal: it runs in httptest handler goroutines, where FailNow
// is not allowed (GYST-262).
func decryptWebPush(body []byte, key *ecdh.PrivateKey, auth []byte) (string, error) {
	if len(body) < 21 {
		return "", fmt.Errorf("push body too short: %d bytes", len(body))
	}
	salt, idLen := body[:16], int(body[20])
	if len(body) < 21+idLen {
		return "", errors.New("push body header truncated")
	}
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idLen])
	if err != nil {
		return "", err
	}
	secret, err := key.ECDH(asPub)
	if err != nil {
		return "", err
	}
	info := append(append([]byte("WebPush: info\x00"), key.PublicKey().Bytes()...), asPub.Bytes()...)
	ikm, err := hkdf.Key(sha256.New, secret, auth, string(info), 32)
	if err != nil {
		return "", err
	}
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, body[21+idLen:], nil)
	if err != nil {
		return "", fmt.Errorf("payload did not decrypt with the device's keys: %w", err)
	}
	for len(plain) > 0 && plain[len(plain)-1] == 0 {
		plain = plain[:len(plain)-1]
	}
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		return "", errors.New("missing final padding delimiter")
	}
	return string(plain[:len(plain)-1]), nil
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
		d.mu.Lock()
		d.arrived = append(d.arrived, time.Now())
		d.bodies = append(d.bodies, plain)
		d.mu.Unlock()
		time.Sleep(d.delay)
		w.WriteHeader(d.status)
	}))
	t.Cleanup(srv.Close)
	endpoint = srv.URL + "/fictional-" + d.name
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
// prayer; the Off device has none; a device that answered 500 keeps its claim
// and has one more row for its single repeat (GYST-216 c2: it used to release
// the claim and be tried again on every tick).
func TestPrayerAlertDeliveryRecordsForOtherDevicesWhenOneDeviceIsOff(t *testing.T) {
	t.Parallel()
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
	s.pushRepeatAfter = time.Millisecond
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
	// The bytes that left the send boundary, not the helper's output: literal text for this prayer.
	wantBody := `{"body":"It is time for ` + fajr.Name + `.","tag":"prayer-` + schedule.Date + `-` + strings.ToLower(fajr.Name) + `","title":"` + fajr.Name + ` prayer","url":"/today"}`
	for _, d := range []*fakeAlertDevice{b, c} {
		if got := d.payloads(); len(got) != 1 || got[0] != wantBody {
			t.Fatalf("%s received payload %q, want exactly %q", d.name, got, wantBody)
		}
	}
	if n, _, _ := rows(offID); n != 0 {
		t.Fatalf("the Off device has %d delivery rows, want 0", n)
	}
	if refuses.hits() != 2 {
		t.Fatalf("500 device was tried %d times, want 2 (first send and one repeat)", refuses.hits())
	}
	if n, _, _ := rows(refusesID); n != 2 {
		t.Fatalf("a device that answered 500 has %d delivery rows, want 2 (claim kept plus the repeat's)", n)
	}
	var total int
	if err := database.QueryRow(`SELECT COUNT(*) FROM push_deliveries`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 4 {
		t.Fatalf("total delivery rows = %d, want 4 (one per other device, two for the 500 device)", total)
	}
}

// GYST-185 c5, timing: the Off device (the first row) and a slow device must not
// hold back the other devices. The slow device sits last in send order, so the
// two healthy devices must be reached long before its delayed response ends,
// and all of it inside the run for the scheduled time on the controlled clock.
func TestPrayerAlertTimingNotDelayedByOffOrSlowDevice(t *testing.T) {
	t.Parallel()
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

// GYST-262 c3: the helper reports a bad body as an error. It used to call t.Fatalf,
// which is not allowed from the httptest handler goroutine that runs it.
func TestDecryptWebPushReportsBadBodies(t *testing.T) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	rand.Read(authSecret)

	// A real body, produced by the same library the sender uses.
	var good []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		good, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := webpush.SendNotification([]byte("fictional-payload"), &webpush.Subscription{
		Endpoint: srv.URL + "/fictional-decrypt",
		Keys: webpush.Keys{
			P256dh: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	}, &webpush.Options{Subscriber: "mailto:test@push.example", VAPIDPublicKey: pub, VAPIDPrivateKey: priv, TTL: 30})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got, err := decryptWebPush(good, key, authSecret); err != nil || got != "fictional-payload" {
		t.Fatalf("happy path: %q, %v", got, err)
	}

	flipped := append([]byte(nil), good...)
	flipped[len(flipped)-1] ^= 0xff
	badSender := append([]byte(nil), good...)
	for i := 21; i < 21+int(good[20]); i++ {
		badSender[i] = 0
	}
	for name, body := range map[string][]byte{
		"too short":          good[:10],
		"truncated header":   good[:25],
		"bad sender key":     badSender,
		"flipped ciphertext": flipped,
	} {
		if got, err := decryptWebPush(body, key, authSecret); err == nil || got != "" {
			t.Errorf("%s: want an error and no text, got %q, %v", name, got, err)
		}
	}
}
