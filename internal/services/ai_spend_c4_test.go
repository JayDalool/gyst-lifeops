package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/spendmeter"
)

// c4 (GYST-199): the prayer push is an essential alert and must go out whatever
// state the AI spending ledger is in: above the hard cap, missing, or damaged.
func TestPrayerPushGoesOutWhateverTheSpendLedgerHolds(t *testing.T) {
	t.Parallel()
	scenarios := map[string]func(t *testing.T, database *sql.DB){
		"ledger above 30 USD": func(t *testing.T, database *sql.DB) {
			mustExec(t, database, `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
				VALUES ('a','t','anthropic','claude-sonnet-5','normal','reserved',31000000,'2026-12-13',1,'2026-12-13T10:00:00.000000000Z','2026-12')`)
			mustExec(t, database, `UPDATE ai_spend_ledger SET state='settled', settled_micro=31000000, settled_at='2026-12-13T10:00:01.000000000Z', input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`)
		},
		"ledger table missing": func(t *testing.T, database *sql.DB) {
			mustExec(t, database, `DROP TABLE ai_spend_ledger`)
		},
		"ledger table damaged": func(t *testing.T, database *sql.DB) {
			mustExec(t, database, `DROP TABLE ai_spend_ledger`)
			mustExec(t, database, `CREATE TABLE ai_spend_ledger (id INTEGER)`)
			mustExec(t, database, `INSERT INTO ai_spend_ledger (id) VALUES (1)`)
		},
	}
	for name, damage := range scenarios {
		t.Run(name, func(t *testing.T) {
			s, database := testServiceDB(t)
			damage(t, database)

			var sends atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				w.WriteHeader(http.StatusCreated)
			}))
			defer srv.Close()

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
			sub := models.PushSubscription{
				Endpoint: srv.URL + "/fictional-endpoint",
				P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
				Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
			}
			if err := s.Repo.UpsertPushSubscription(sub); err != nil {
				t.Fatal(err)
			}
			cfg := PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}
			s.sendPrayerPush(context.Background(), cfg, "2026-12-13", "Fajr")
			s.sendPrayerPush(context.Background(), cfg, "2026-12-13", "Fajr") // the claim keeps it to one
			if got := sends.Load(); got != 1 {
				t.Fatalf("push sends = %d, want exactly 1 per subscription", got)
			}
		})
	}
}

func mustExec(t *testing.T, database *sql.DB, stmt string) {
	t.Helper()
	if _, err := database.Exec(stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// The prayer push says exactly this, whatever the ledger holds (GYST-199 c4).
func TestPrayerPushPayloadIsFixed(t *testing.T) {
	got := string(prayerPayload("2026-12-13", "Fajr"))
	want := `{"body":"It is time for Fajr.","tag":"prayer-2026-12-13-fajr","title":"Fajr prayer","url":"/today"}`
	if got != want {
		t.Fatalf("payload %s, want %s", got, want)
	}
}

// c4 at the same moment: the ledger is above 30 USD, the meter refuses an AI
// send on a controlled clock, and the prayer push still goes out once, the
// attention list is unchanged, and a ledger lock held for a moment (as a
// reservation holds it) only delays the push.
func TestPushAndAttentionContinueWhileAIIsRefused(t *testing.T) {
	t.Parallel()
	s, database := testServiceDB(t)
	attentionBefore := s.Attention(context.Background())

	mustExec(t, database, `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('a','t','anthropic','claude-sonnet-5','normal','reserved',31000000,'2026-12-13',1,'2026-12-13T10:00:00.000000000Z','2026-12')`)
	mustExec(t, database, `UPDATE ai_spend_ledger SET state='settled', settled_micro=31000000, settled_at='2026-12-13T10:00:01.000000000Z', input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`)

	var providerSends atomic.Int64
	meter := &spendmeter.Meter{
		Ledger: spendmeter.NewLedger(database, clock.Clock{Now: func() time.Time { return time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC) }}),
		Next: roundTripFn(func(*http.Request) (*http.Response, error) {
			providerSends.Add(1)
			return nil, errors.New("the provider must not be reached")
		}),
	}
	ctx := spendmeter.WithLabel(context.Background(), spendmeter.Label{Agent: "coach", Task: "chat"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true",
		strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	if _, err := meter.RoundTrip(req); !errors.Is(err, spendmeter.ErrHardCap) {
		t.Fatalf("AI send above 30 USD: err = %v, want ErrHardCap", err)
	}
	if providerSends.Load() != 0 {
		t.Fatalf("the refused AI send reached the provider %d times", providerSends.Load())
	}

	var pushSends atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushSends.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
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
		Endpoint: srv.URL + "/fictional-endpoint",
		P256DH:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}); err != nil {
		t.Fatal(err)
	}

	// Another writer holds the write lock for a moment, as a reservation does.
	holder, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		holder.ExecContext(context.Background(), "ROLLBACK")
		holder.Close()
	}()
	cfg := PushConfig{PublicKey: pub, PrivateKey: priv, Subscriber: "mailto:a@example.test"}
	s.sendPrayerPush(context.Background(), cfg, "2026-12-13", "Fajr")
	if got := pushSends.Load(); got != 1 {
		t.Fatalf("push sends = %d, want 1 though the AI is refused and the ledger lock was held", got)
	}
	if after := s.Attention(context.Background()); !reflect.DeepEqual(after, attentionBefore) {
		t.Fatalf("the attention list changed with the ledger above 30 USD:\nbefore %+v\nafter  %+v", attentionBefore, after)
	}
}

type roundTripFn func(*http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
