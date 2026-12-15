package services

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
)

// c4 (GYST-199): the prayer push is an essential alert and must go out whatever
// state the AI spending ledger is in: above the hard cap, missing, or damaged.
func TestPrayerPushGoesOutWhateverTheSpendLedgerHolds(t *testing.T) {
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
