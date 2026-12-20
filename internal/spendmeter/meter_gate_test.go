package spendmeter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// GYST-201 K2b: the integration gate sits in the meter, before the reservation.

type fakeGate struct {
	off     atomic.Bool
	tracked atomic.Int32
	asked   atomic.Int32
	cancel  atomic.Pointer[context.CancelFunc]
}

func (g *fakeGate) Track(ctx context.Context, provider string) (context.Context, func(), error) {
	g.asked.Add(1)
	if g.off.Load() {
		return nil, nil, errors.New("off")
	}
	tctx, cancel := context.WithCancel(ctx)
	g.cancel.Store(&cancel)
	g.tracked.Add(1)
	return tctx, func() { g.tracked.Add(-1); cancel() }, nil
}

func gateReq() *http.Request {
	req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"}),
		http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5", 10)))
	return req
}

func TestSwitchedOffProviderReservesAndSendsNothing(t *testing.T) {
	database, l, _ := newFixture(t)
	var sent atomic.Int32
	g := &fakeGate{}
	g.off.Store(true)
	m := &Meter{Ledger: l, Gate: g, Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		return nil, errors.New("must not be called")
	})}
	if _, err := m.RoundTrip(gateReq()); !errors.Is(err, ErrIntegrationOff) {
		t.Fatalf("got %v", err)
	}
	if sent.Load() != 0 || g.asked.Load() != 1 {
		t.Fatalf("sent %d asked %d", sent.Load(), g.asked.Load())
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d ledger rows for a refused request, %v", n, err)
	}
}

func TestRevokeCancelsARequestOnTheWireAndReleasesTracking(t *testing.T) {
	_, l, _ := newFixture(t)
	started := make(chan struct{})
	g := &fakeGate{}
	m := &Meter{Ledger: l, Gate: g, Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	done := make(chan error, 1)
	go func() { _, err := m.RoundTrip(gateReq()); done <- err }()
	<-started
	(*g.cancel.Load())() // what a revoke does to a tracked request
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled request finished normally")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request still running")
	}
	if g.tracked.Load() != 0 {
		t.Fatalf("%d requests still tracked", g.tracked.Load())
	}
}

func TestAllowedProviderStillSendsAndSettles(t *testing.T) {
	database, l, _ := newFixture(t)
	g := &fakeGate{}
	m := &Meter{Ledger: l, Gate: g, Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":1,"output_tokens":1}}`)), Header: http.Header{}}, nil
	})}
	if _, err := m.RoundTrip(gateReq()); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := database.QueryRow(`SELECT state FROM ai_spend_ledger`).Scan(&state); err != nil || state != "settled" {
		t.Fatalf("state %q %v", state, err)
	}
	if g.tracked.Load() != 0 {
		t.Fatal("tracking not released")
	}
}
