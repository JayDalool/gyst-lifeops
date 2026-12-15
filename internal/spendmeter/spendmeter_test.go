package spendmeter

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
)

// fixedNow is a fake-clock instant in the middle of a month, so the month
// boundary is never the thing under test unless a test moves the clock.
var fixedNow = time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = t
}

func newFixture(t *testing.T) (*sql.DB, *Ledger, *fakeClock) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "gyst.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	fc := &fakeClock{now: fixedNow}
	c := clock.Clock{Now: fc.Now}
	return database, NewLedger(database, c), fc
}

// seed inserts one row worth micro micro-USD in the given state. A row starts
// reserved, as the ledger's triggers require, then moves to its state the way
// a settlement would.
func seed(t *testing.T, database *sql.DB, at time.Time, state string, micro int64) {
	t.Helper()
	reserved := micro
	if reserved < 1 { // a reservation is positive; a released row settles at 0
		reserved = 1
	}
	res, err := database.Exec(`INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'reserved', ?, '2026-12-13', 1, ?, ?)`,
		reserved, clock.FormatInstant(at), appMonth(at, clock.Clock{}.Location()))
	if err != nil {
		t.Fatal(err)
	}
	if state == "reserved" {
		return
	}
	id, _ := res.LastInsertId()
	settled := any(nil)
	if state == "settled" || state == "released" {
		settled = micro
	}
	settledAt := any(clock.FormatInstant(at))
	var inTok, outTok, served any
	switch state {
	case "settled":
		inTok, outTok, served = 1, 1, "claude-sonnet-5"
	case "expired":
		settledAt = nil // an expired row has no settlement time
	}
	if _, err := database.Exec(`UPDATE ai_spend_ledger SET state = ?, settled_micro = ?, settled_at = ?,
		input_tokens = ?, output_tokens = ?, served_model = ? WHERE id = ?`,
		state, settled, settledAt, inTok, outTok, served, id); err != nil {
		t.Fatal(err)
	}
}

var testWho = Who{ActorRef: "session:0a1b2c3d", Ingress: "tailnet", RequestID: "0a1b2c3d4e5f6071"}

func cnt(v int64) *count { c := count(v); return &c }

func usd(d float64) int64 { return int64(d*1_000_000 + 0.5) }

// smallBody is a valid Anthropic-shaped request with a fixed size.
func smallBody(model string, maxTokens int) []byte {
	return []byte(fmt.Sprintf(`{"model":%q,"max_tokens":%d,"messages":[{"role":"user","content":"hi"}]}`, model, maxTokens))
}

func TestBoundMatchesFormula(t *testing.T) {
	body := smallBody("claude-sonnet-5", 100)
	got, err := Bound(body)
	if err != nil {
		t.Fatal(err)
	}
	// inTokens = body bytes + 2048 margin; input priced at 2x; output at max_tokens; +10% geo.
	in := int64(len(body)) + fixedMarginTokens
	cost := ceilDiv(in*2*2_000_000, 1_000_000) + ceilDiv(100*10_000_000, 1_000_000)
	want := ceilDiv(cost*11, 10)
	if got != want {
		t.Fatalf("Bound = %d, want %d", got, want)
	}
}

func TestBoundRemovesImageBase64AndCountsPerImage(t *testing.T) {
	plain := smallBody("claude-sonnet-5", 100)
	data := strings.Repeat("A", 40_000)
	withImage := []byte(fmt.Sprintf(`{"model":"claude-sonnet-5","max_tokens":100,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":%q}}]}]}`, data))
	bImage, err := Bound(withImage)
	if err != nil {
		t.Fatal(err)
	}
	// The 40,000 base64 bytes are not counted as text; each image adds 4,784 tokens.
	s, err := shapeOf(withImage)
	if err != nil {
		t.Fatal(err)
	}
	if s.images != 1 || s.inBytes >= int64(len(withImage)) {
		t.Fatalf("image not removed: images=%d inBytes=%d len=%d", s.images, s.inBytes, len(withImage))
	}
	bPlain, _ := Bound(plain)
	if bImage <= bPlain {
		t.Fatalf("image bound %d should exceed a plain text bound %d by its token count", bImage, bPlain)
	}
}

func TestBoundRefusesBadShapes(t *testing.T) {
	cases := map[string][]byte{
		"not json":      []byte("{"),
		"no max_tokens": []byte(`{"model":"claude-sonnet-5","messages":[]}`),
		"no model":      []byte(`{"max_tokens":10,"messages":[]}`),
		"unknown model": smallBody("claude-unknown-9", 10),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Bound(body); err == nil {
				t.Fatal("expected refusal")
			}
		})
	}
	big := []byte(`{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":"` + strings.Repeat("x", 200_001) + `"}]}`)
	if _, err := Bound(big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over 200,000 bytes: err = %v, want ErrTooLarge", err)
	}
}

func TestFallbackAddsSecondPrice(t *testing.T) {
	plain := smallBody("claude-opus-5-5", 50)
	withFallback := []byte(fmt.Sprintf(`{"model":"claude-opus-5-5","max_tokens":50,"fallbacks":{"default":{}},"messages":[{"role":"user","content":"hi"}]}`))
	a, err := Bound(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Bound(withFallback)
	if err != nil {
		t.Fatal(err)
	}
	if b <= a {
		t.Fatalf("fallback bound %d should exceed plain %d", b, a)
	}
}

// c1 (ledger level): concurrent reservations never admit more than the line.
func TestConcurrentReservationsNeverCrossTheLine(t *testing.T) {
	database, l, _ := newFixture(t)
	seed(t, database, fixedNow.Add(-time.Hour), "settled", usd(19.90))

	amount, err := Bound(smallBody("claude-sonnet-5", 4000))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.reserve(context.Background(), reservation{
				agent: "coach", task: "chat", provider: "anthropic",
				model: "claude-sonnet-5", class: ClassNormal, amount: amount,
			})
			if err == nil {
				mu.Lock()
				accepted++
				mu.Unlock()
			} else if !errors.Is(err, ErrOperatingLimit) && !errors.Is(err, ErrPaused) {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	counted, err := l.Counted(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counted > OperatingMicro {
		t.Fatalf("counted %d µUSD crosses the 20 USD line", counted)
	}
	if accepted == 0 {
		t.Fatal("expected at least one reservation to fit under the line")
	}
	if accepted == 10 {
		t.Fatal("expected some reservations to be refused")
	}
}

// c1 (transport level): 10 concurrent requests at 19.90 USD never cross 20 USD.
// Replies carry no usage, so each reserved row is held as unclear at worst case.
func TestTenConcurrentRequestsAtNineteenNinetyStayUnderTwenty(t *testing.T) {
	database, l, _ := newFixture(t)
	seed(t, database, fixedNow.Add(-time.Hour), "settled", usd(19.90))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(`{"id":"x"}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	m := &Meter{Ledger: l, Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages"}}}
	client := &http.Client{Transport: m}

	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
				http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5", 4000)))
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	counted, err := l.Counted(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counted > OperatingMicro {
		t.Fatalf("counted %d µUSD crosses the 20 USD line", counted)
	}
	if ok == 0 || ok == 10 {
		t.Fatalf("accepted %d of 10; expected some but not all", ok)
	}
}

// c2: each call settles to exactly one row carrying agent, task, model, tokens and cost.
func TestEachCallSettlesToOneRow(t *testing.T) {
	database, l, _ := newFixture(t)
	reply := `{"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":3}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	m := &Meter{Ledger: l, Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: strings.TrimPrefix(srv.URL, "http://"), Path: "/v1/messages"}}}
	client := &http.Client{Transport: m}

	for i := 0; i < 3; i++ {
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5", 10)))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	var rows, settled int
	if err := database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 3 {
		t.Fatalf("rows = %d, want 3 (one per call)", rows)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state='settled' AND agent='coach' AND task='chat' AND model='claude-sonnet-5' AND provider='anthropic' AND input_tokens=12 AND output_tokens=3 AND settled_micro > 0`).Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if settled != 3 {
		t.Fatalf("settled rows with the expected fields = %d, want 3", settled)
	}
}

// c3: warning at 15 USD, operating refusal at 20 for normal calls, hard cap at 30.
func TestWarningAndLimitsWithFakeClock(t *testing.T) {
	if LevelFor(usd(14.99)) != LevelNormal || LevelFor(usd(15)) != LevelWarning {
		t.Fatal("warning must start at 15 USD")
	}
	if LevelFor(usd(20)) != LevelOperating || LevelFor(usd(30)) != LevelHardCap {
		t.Fatal("operating and hard-cap levels are wrong")
	}

	amount, _ := Bound(smallBody("claude-sonnet-5", 1))

	database, l, _ := newFixture(t)
	seed(t, database, fixedNow.Add(-time.Hour), "settled", usd(20)-amount+1)
	if _, err := l.reserve(context.Background(), reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5", class: ClassNormal, amount: amount}); !errors.Is(err, ErrOperatingLimit) {
		t.Fatalf("normal call over 20 USD: err = %v, want ErrOperatingLimit", err)
	}
	if _, err := l.reserve(context.Background(), reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5", class: ClassUrgent, amount: amount}); err != nil {
		t.Fatalf("urgent call under 30 USD: err = %v, want nil", err)
	}

	database2, l2, _ := newFixture(t)
	seed(t, database2, fixedNow.Add(-time.Hour), "settled", usd(30)-amount+1)
	if _, err := l2.reserve(context.Background(), reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5", class: ClassUrgent, amount: amount}); !errors.Is(err, ErrHardCap) {
		t.Fatalf("any call over 30 USD: err = %v, want ErrHardCap", err)
	}
}

// Spend from an earlier month does not count; the next month starts at zero.
func TestCountedSpendIsThisMonthOnly(t *testing.T) {
	database, l, fc := newFixture(t)
	seed(t, database, time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC), "settled", usd(29))
	counted, _ := l.Counted(context.Background())
	if counted != 0 {
		t.Fatalf("last month counted = %d, want 0", counted)
	}
	// 12:00 UTC on 1 December is still 1 December in the Winnipeg timezone.
	fc.set(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	seed(t, database, time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC), "settled", usd(1))
	counted, _ = l.Counted(context.Background())
	if counted != usd(1) {
		t.Fatalf("this month counted = %d, want %d", counted, usd(1))
	}
}

// settleRow runs one send through a real Meter and a real loopback transport
// and returns the single ledger row's state and settled amount. The provider
// behind the loopback is a fake that answers with handler.
func settleRow(t *testing.T, scheme string, handler http.HandlerFunc, model string, ctxFn func() (context.Context, context.CancelFunc), closedPort bool) (state string, settled sql.NullInt64, err error) {
	t.Helper()
	database, l, _ := newFixture(t)
	var host string
	var next http.RoundTripper = http.DefaultTransport
	switch {
	case closedPort:
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			t.Fatal(lerr)
		}
		host = ln.Addr().String()
		ln.Close()
	case scheme == "https":
		srv := httptest.NewTLSServer(handler)
		t.Cleanup(srv.Close)
		host = strings.TrimPrefix(srv.URL, "https://")
		// The client does not trust the test certificate: the handshake fails.
	default:
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		host = strings.TrimPrefix(srv.URL, "http://")
	}
	m := &Meter{Ledger: l, Next: next, Routes: []Route{{Provider: "anthropic", Scheme: scheme, Host: host, Path: "/v1/messages"}}}
	ctx, cancel := context.WithCancel(context.Background())
	if ctxFn != nil {
		ctx, cancel = ctxFn()
	}
	defer cancel()
	req, _ := http.NewRequestWithContext(WithLabel(ctx, Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
		http.MethodPost, scheme+"://"+host+"/v1/messages", bytes.NewReader(smallBody(model, 10)))
	resp, err := (&http.Client{Transport: m}).Do(req)
	if err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if qerr := database.QueryRow(`SELECT state, settled_micro FROM ai_spend_ledger`).Scan(&state, &settled); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		t.Fatal(qerr)
	}
	return state, settled, err
}

func statusReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

// Every named outcome, through the real transport: only a send that never got
// a connection is released; every other non-settled outcome is held as unclear.
func TestSettleOutcomes(t *testing.T) {
	const sonnet = "claude-sonnet-5-5"
	usageOK := `{"model":"claude-sonnet-5-5","stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`
	type tc struct {
		name    string
		handler http.HandlerFunc
		model   string
		state   string
		cost    int64 // expected settled micro-USD when state is settled
	}
	// 5 in + 2 out at 2 and 10 USD per MTok: 10 + 20 = 30 micro-USD.
	cases := []tc{
		{name: "200 with usage", handler: statusReply(200, usageOK), state: "settled", cost: 30},
		{name: "refusal with usage", handler: statusReply(200, `{"model":"claude-sonnet-5-5","stop_reason":"refusal","usage":{"input_tokens":5,"output_tokens":0}}`), state: "settled", cost: 10},
		{name: "an iteration on another family is unclear", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":1,"output_tokens":1,"iterations":[{"model":"claude-opus-5-5","input_tokens":5,"output_tokens":1}]}}`), state: "unclear"},
		{name: "geo us", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"inference_geo":"us"}}`), state: "settled", cost: 33},
		{name: "geo global", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"inference_geo":"global"}}`), state: "settled", cost: 30},
		{name: "geo unknown", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"inference_geo":"mars"}}`), state: "settled", cost: 33},
		{name: "served model of another family is unclear", handler: statusReply(200, `{"model":"claude-opus-5-5","usage":{"input_tokens":5,"output_tokens":2}}`), state: "unclear"},
		{name: "unpriced served model", handler: statusReply(200, `{"model":"claude-unknown-9","usage":{"input_tokens":5,"output_tokens":2}}`), state: "unclear"},
		{name: "empty usage object is unclear, never 0", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{}}`), state: "unclear"},
		{name: "zero input tokens is unclear", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":0,"output_tokens":4}}`), state: "unclear"},
		{name: "unknown iteration type is unclear", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"iterations":[{"type":"compaction","input_tokens":5,"output_tokens":2}]}}`), state: "unclear"},
		{name: "message iteration settles", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"iterations":[{"type":"message","input_tokens":5,"output_tokens":2}]}}`), state: "settled", cost: 30},
		{name: "server tool use is unclear", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"server_tool_use":{"web_search_requests":1}}}`), state: "unclear"},
		{name: "unreadable server tool use is unclear", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"server_tool_use":"yes"}}`), state: "unclear"},
		{name: "zero server tool use settles", handler: statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"server_tool_use":{"web_search_requests":0}}}`), state: "settled", cost: 30},
		{name: "200 without usage", handler: statusReply(200, `{"id":"x"}`), state: "unclear"},
		{name: "200 truncated", handler: func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "500")
			w.WriteHeader(200)
			w.Write([]byte(usageOK[:20]))
		}, state: "unclear"},
		{name: "reply over 2 MB", handler: statusReply(200, `{"pad":"`+strings.Repeat("x", maxResponseBytes+10)+`"}`), state: "unclear"},
	}
	for _, status := range []int{400, 401, 408, 409, 413, 429, 500, 503, 529} {
		cases = append(cases, tc{name: fmt.Sprintf("status %d", status), handler: statusReply(status, `{"error":"x"}`), state: "unclear"})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			model := c.model
			if model == "" {
				model = sonnet
			}
			state, settled, err := settleRow(t, "http", c.handler, model, nil, false)
			_ = err
			if state != c.state {
				t.Fatalf("state = %q, want %q", state, c.state)
			}
			if c.state == "settled" && settled.Int64 != c.cost {
				t.Fatalf("settled = %d, want %d", settled.Int64, c.cost)
			}
		})
	}

	t.Run("timeout after the connection is unclear", func(t *testing.T) {
		state, _, err := settleRow(t, "http", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}, sonnet, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 200*time.Millisecond)
		}, false)
		if err == nil || state != "unclear" {
			t.Fatalf("state = %q err = %v, want unclear with an error", state, err)
		}
	})
	t.Run("cancel after the headers went out is unclear", func(t *testing.T) {
		state, _, err := settleRow(t, "http", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}, sonnet, func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(200*time.Millisecond, cancel)
			return ctx, cancel
		}, false)
		if err == nil || state != "unclear" {
			t.Fatalf("state = %q err = %v, want unclear with an error", state, err)
		}
	})
	t.Run("cancel before the send writes no row", func(t *testing.T) {
		state, _, err := settleRow(t, "http", statusReply(200, usageOK), sonnet, func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, false)
		if err == nil || state != "" {
			t.Fatalf("state = %q err = %v, want no row and an error", state, err)
		}
	})
	t.Run("a transport without trace hooks is never released", func(t *testing.T) {
		database, l, _ := newFixture(t)
		m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("boom")
		}), Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: "x.test", Path: "/v1/messages"}}}
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, "http://x.test/v1/messages", bytes.NewReader(smallBody(sonnet, 10)))
		if _, err := m.RoundTrip(req); err == nil {
			t.Fatal("want the transport error")
		}
		var state string
		var settled sql.NullInt64
		if err := database.QueryRow(`SELECT state, settled_micro FROM ai_spend_ledger`).Scan(&state, &settled); err != nil {
			t.Fatal(err)
		}
		if state != "unclear" || settled.Valid {
			t.Fatalf("state = %q settled = %v, want unclear with no settled amount", state, settled)
		}
	})
	t.Run("dial failure releases", func(t *testing.T) {
		state, settled, err := settleRow(t, "http", nil, sonnet, nil, true)
		if err == nil || state != "released" || !settled.Valid || settled.Int64 != 0 {
			t.Fatalf("state = %q settled = %v err = %v, want released at 0", state, settled, err)
		}
	})
	t.Run("TLS failure releases", func(t *testing.T) {
		state, settled, err := settleRow(t, "https", statusReply(200, usageOK), sonnet, nil, false)
		if err == nil || state != "released" || !settled.Valid || settled.Int64 != 0 {
			t.Fatalf("state = %q settled = %v err = %v, want released at 0", state, settled, err)
		}
	})
}

func TestRefusalsWriteNoRow(t *testing.T) {
	database, l, _ := newFixture(t)
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a refused request must never be sent")
		return nil, nil
	})}
	body := smallBody("claude-sonnet-5", 10)
	labelled := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal})

	req, _ := http.NewRequestWithContext(labelled, http.MethodPost, "https://api.anthropic.com/v1/complete", bytes.NewReader(body))
	if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) {
		t.Fatalf("unknown route: err = %v, want ErrNotRecognised", err)
	}
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	if _, err := m.RoundTrip(req); !errors.Is(err, ErrNoLabel) {
		t.Fatalf("no label: err = %v, want ErrNoLabel", err)
	}
	var rows int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("refused calls wrote %d rows", rows)
	}
}

func probeReservation() reservation {
	return reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5", class: ClassNormal, amount: 1}
}

// seedUnclear inserts one unclear row that settled at the given instant.
func seedUnclear(t *testing.T, database *sql.DB, at time.Time) { seed(t, database, at, "unclear", 1) }

// One or two unclear rows in a row do not pause anything.
func TestFewUnclearRowsDoNotPause(t *testing.T) {
	database, l, _ := newFixture(t)
	seedUnclear(t, database, fixedNow.Add(-time.Minute))
	seedUnclear(t, database, fixedNow.Add(-time.Minute))
	if _, err := l.reserve(context.Background(), probeReservation()); err != nil {
		t.Fatalf("two unclear rows: err = %v, want nil", err)
	}
}

// The ladder on a fake clock: 3, 4, 5, 6 trailing unclear rows pause 15 min,
// 1 h, 6 h, 24 h; one probe goes after each pause; a good row ends the run.
func TestBreakerLadderOnFakeClock(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	seed(t, database, fixedNow.Add(-24*time.Hour), "settled", usd(0.01)) // an older good row ends the run
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	ladder := []struct {
		rows  int
		pause time.Duration
	}{{3, 15 * time.Minute}, {4, time.Hour}, {5, 6 * time.Hour}, {6, 24 * time.Hour}, {7, 24 * time.Hour}}
	at := fixedNow
	for i, step := range ladder {
		// Just inside the pause: refused.
		fc.set(at.Add(step.pause - time.Second))
		if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
			t.Fatalf("%d rows, inside the pause: err = %v, want ErrPaused", step.rows, err)
		}
		// At the end of the pause: exactly one probe.
		fc.set(at.Add(step.pause))
		id, err := l.reserve(ctx, probeReservation())
		if err != nil {
			t.Fatalf("%d rows, after the pause: probe err = %v", step.rows, err)
		}
		if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
			t.Fatalf("%d rows: a second probe while one is in flight: err = %v, want ErrPaused", step.rows, err)
		}
		// The probe comes back unclear: the run is one longer, the pause restarts.
		if err := l.settle(ctx, id, "unclear", nil, nil); err != nil {
			t.Fatal(err)
		}
		at = at.Add(step.pause)
		_ = i
	}
}

// State is read from the ledger, so a new Ledger on the same file (a restart)
// still pauses; a correction or a good row ends the run.
func TestBreakerSurvivesRestartAndEndsOnGoodOrCorrectedRow(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	restarted := NewLedger(database, clock.Clock{Now: fc.Now})
	if _, err := restarted.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("after restart: err = %v, want ErrPaused", err)
	}
	// Correcting the newest unclear row ends the run.
	if _, err := database.Exec(`INSERT INTO ai_spend_corrections (ledger_id, corrected_micro, reason, corrected_at) VALUES ((SELECT MAX(id) FROM ai_spend_ledger), 0, 'console_not_billed', '2026-12-13T15:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := l.reserve(ctx, probeReservation()); err != nil {
		t.Fatalf("after correction: err = %v, want nil", err)
	}
	// A settled row after three unclear rows also ends the run.
	seed(t, database, fixedNow, "settled", 1)
	if _, err := l.reserve(ctx, probeReservation()); err != nil {
		t.Fatalf("after a good row: err = %v, want nil", err)
	}
}

func TestStaleReservationExpiresButStillCounts(t *testing.T) {
	database, l, _ := newFixture(t)
	seed(t, database, fixedNow.Add(-11*time.Minute), "reserved", usd(2))
	if _, err := l.reserve(context.Background(), reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5", class: ClassNormal, amount: 1}); err != nil {
		t.Fatal(err)
	}
	var state string
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE reserved_micro = ?`, usd(2)).Scan(&state)
	if state != "expired" {
		t.Fatalf("stale reservation state = %q, want expired", state)
	}
	counted, _ := l.Counted(context.Background())
	if counted != usd(2)+1 {
		t.Fatalf("counted = %d, want the expired worst case plus the new reservation", counted)
	}
}

// c4: the push sender and the attention producers never import the meter or the coach.
func TestPushAndAttentionDoNotImportMeter(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "services", "attention*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join("..", "services", "push.go"))
	banned := []string{"lifeops-tracker/internal/spendmeter", "lifeops-tracker/internal/healthcoach"}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			for _, b := range banned {
				if path == b {
					t.Errorf("%s imports %s", filepath.Base(f), b)
				}
			}
		}
	}
	if _, err := os.Stat(filepath.Join("..", "services", "push.go")); err != nil {
		t.Fatalf("push.go not found: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUnwiredRefusesEverySend(t *testing.T) {
	req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "a", Task: "t", Class: ClassNormal}),
		http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5", 10)))
	if _, err := Unwired.RoundTrip(req); !errors.Is(err, ErrNotWired) {
		t.Fatalf("err = %v, want ErrNotWired", err)
	}
}

// The price rows are copied from the published pages (checked 2026-12-13);
// a change here must come with a new check of those pages.
func TestPriceRowsAreTheVerifiedOnes(t *testing.T) {
	want := map[string]Price{
		"claude-opus-5-5":   {InPerMTok: 4_000_000, OutPerMTok: 20_000_000, CacheReadPerMTok: 200_000},
		"claude-sonnet-5-5": {InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 100_000},
		"claude-sonnet-5":   {InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 200_000},
		"gpt-6.1-sol":       {InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 100_000, CachedInInput: true},
	}
	if len(prices) != len(want) {
		t.Fatalf("%d price rows, want %d", len(prices), len(want))
	}
	for model, p := range want {
		if prices[model] != p {
			t.Errorf("%s: %+v, want %+v", model, prices[model], p)
		}
	}
}

// An OpenAI photo sends its image as a data URL. The image bytes leave the
// input cap (they are counted per image instead), so a normal-sized photo is
// not refused as too large.
func TestOpenAIPhotoDataURLLeavesTheInputCap(t *testing.T) {
	data := strings.Repeat("A", 300_000)
	body := []byte(fmt.Sprintf(`{"model":"gpt-6.1-sol","max_output_tokens":4000,"store":false,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"data:image/jpeg;base64,%s","detail":"high"}]}]}`, data))
	s, err := shapeOf(body)
	if err != nil {
		t.Fatalf("shapeOf: %v", err)
	}
	if s.images != 1 {
		t.Fatalf("images %d, want 1", s.images)
	}
	if _, err := Bound(body); err != nil {
		t.Fatalf("Bound: %v", err)
	}
}

// One send per reservation: the clone handed to the next transport cannot be
// replayed (no GetBody) and carries no idempotency header.
func TestSendCloneCannotBeReplayedAndHasNoIdempotencyKey(t *testing.T) {
	_, l, _ := newFixture(t)
	var seen *http.Request
	m := &Meter{Ledger: l, Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r
		io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":1,"output_tokens":1}}`)), Header: http.Header{}}, nil
	})}
	req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
		http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5", 10)))
	req.Header.Set("Idempotency-Key", "k1")
	req.Header.Set("X-Idempotency-Key", "k2")
	if _, err := m.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.GetBody != nil {
		t.Fatalf("clone must have GetBody nil, got %v", seen)
	}
	if seen.Header.Get("Idempotency-Key") != "" || seen.Header.Get("X-Idempotency-Key") != "" {
		t.Fatalf("idempotency headers were forwarded: %v", seen.Header)
	}
}

// c1 refusals: each of these is refused before anything is sent and writes no row.
func TestAllowlistRefusesWhatItDoesNotKnow(t *testing.T) {
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return nil, errors.New("must not be sent")
	})}
	ctx := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal})
	base := func() map[string]any {
		return map[string]any{
			"model": "claude-sonnet-5-5", "max_tokens": 100,
			"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}}}},
		}
	}
	with := func(k string, v any) func() map[string]any {
		return func() map[string]any { b := base(); b[k] = v; return b }
	}
	text := func(extra map[string]any) func() map[string]any {
		return func() map[string]any {
			b := base()
			blk := map[string]any{"type": "text", "text": "hi"}
			for k, v := range extra {
				blk[k] = v
			}
			b["messages"] = []any{map[string]any{"role": "user", "content": []any{blk}}}
			return b
		}
	}
	cases := []struct {
		name   string
		method string
		url    string
		body   func() map[string]any
	}{
		{"other host", "POST", "https://api.example.invalid/v1/messages", base},
		{"http scheme", "POST", "http://api.anthropic.com/v1/messages", base},
		{"other path", "POST", "https://api.anthropic.com/v1/complete", base},
		{"unknown query", "POST", "https://api.anthropic.com/v1/messages?x=1", base},
		{"GET", "GET", "https://api.anthropic.com/v1/messages", base},
		{"user info in the URL", "POST", "https://u:p@api.anthropic.com/v1/messages", base},
		{"unknown body key", "POST", "https://api.anthropic.com/v1/messages", with("metadata", map[string]any{})},
		{"stream", "POST", "https://api.anthropic.com/v1/messages", with("stream", true)},
		{"speed", "POST", "https://api.anthropic.com/v1/messages", with("speed", "fast")},
		{"inference_geo", "POST", "https://api.anthropic.com/v1/messages", with("inference_geo", "us")},
		{"service_tier", "POST", "https://api.anthropic.com/v1/messages", with("service_tier", "priority")},
		{"cache_control", "POST", "https://api.anthropic.com/v1/messages", text(map[string]any{"cache_control": map[string]any{"type": "ephemeral"}})},
		{"unknown key in a block", "POST", "https://api.anthropic.com/v1/messages", text(map[string]any{"extra": 1})},
		{"unknown block type", "POST", "https://api.anthropic.com/v1/messages", with("messages", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "document"}}}})},
		{"server tool", "POST", "https://api.anthropic.com/v1/messages", with("tools", []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}})},
		{"fallbacks default", "POST", "https://api.anthropic.com/v1/messages?beta=true", with("fallbacks", "default")},
		{"fallback to another model", "POST", "https://api.anthropic.com/v1/messages?beta=true", with("fallbacks", []any{map[string]any{"model": "claude-opus-5-5"}})},
		{"fallback with an override", "POST", "https://api.anthropic.com/v1/messages?beta=true", with("fallbacks", []any{map[string]any{"model": "claude-sonnet-5", "speed": "fast"}})},
		{"fallback on the wrong route", "POST", "https://api.anthropic.com/v1/messages", with("fallbacks", []any{map[string]any{"model": "claude-sonnet-5"}})},
		{"fallback for another model", "POST", "https://api.anthropic.com/v1/messages?beta=true", func() map[string]any {
			b := with("fallbacks", []any{map[string]any{"model": "claude-sonnet-5"}})()
			b["model"] = "claude-opus-5-5"
			return b
		}},
		{"max_tokens too high", "POST", "https://api.anthropic.com/v1/messages", with("max_tokens", 100000)},
		{"unknown model", "POST", "https://api.anthropic.com/v1/messages", with("model", "claude-unknown-9")},
		{"openai stream", "POST", "https://api.openai.com/v1/responses", func() map[string]any {
			return map[string]any{"model": "gpt-6.1-sol", "max_output_tokens": 10, "input": []any{}, "stream": true}
		}},
		{"openai store true", "POST", "https://api.openai.com/v1/responses", func() map[string]any {
			return map[string]any{"model": "gpt-6.1-sol", "max_output_tokens": 10, "input": []any{}, "store": true}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw, _ := json.Marshal(c.body())
			req, _ := http.NewRequestWithContext(ctx, c.method, c.url, bytes.NewReader(raw))
			if _, err := m.RoundTrip(req); err == nil {
				t.Fatal("expected a refusal")
			}
		})
	}
	if sent != 0 {
		t.Fatalf("%d refused requests were sent", sent)
	}
	var rows int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("refused requests wrote %d rows", rows)
	}

	// The named fallback on its own route is allowed.
	b := with("fallbacks", []any{map[string]any{"model": "claude-sonnet-5"}})()
	raw, _ := json.Marshal(b)
	if err := validateBody("anthropic", "beta=true", raw); err != nil {
		t.Fatalf("named fallback refused: %v", err)
	}
}

// A closed or unmigrated ledger refuses; nothing is sent.
func TestUnreadableLedgerRefusesAndSendsNothing(t *testing.T) {
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) { sent++; return nil, errors.New("sent") })}
	ctx := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal})
	do := func() error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5-5", 10)))
		_, err := m.RoundTrip(req)
		return err
	}
	if _, err := database.Exec(`ALTER TABLE ai_spend_ledger RENAME TO ai_spend_ledger_gone`); err != nil {
		t.Fatal(err)
	}
	if err := do(); err == nil {
		t.Fatal("missing table: expected a refusal")
	}
	database.Close()
	if err := do(); err == nil {
		t.Fatal("closed database: expected a refusal")
	}
	if sent != 0 {
		t.Fatalf("%d sends with an unreadable ledger", sent)
	}
}

// A reservation cancelled at any point (before, during or after BEGIN and
// COMMIT) never leaves the write lock held: a second connection writes at once
// after every round.
func TestCancelledReservationNeverHoldsTheWriteLock(t *testing.T) {
	database, l, _ := newFixture(t)
	if _, err := database.Exec(`PRAGMA busy_timeout = 300`); err != nil {
		t.Log("busy_timeout:", err)
	}
	for round := 0; round < 200; round++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			l.reserve(ctx, reservation{agent: "a", task: "t", provider: "anthropic", model: "claude-sonnet-5-5", class: ClassNormal, amount: 1})
		}()
		time.Sleep(time.Duration(round%20) * 25 * time.Microsecond)
		cancel()
		<-done

		conn, err := database.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = conn.ExecContext(context.Background(), "BEGIN IMMEDIATE")
		if err == nil {
			_, err = conn.ExecContext(context.Background(), "COMMIT")
		}
		conn.Close()
		if err != nil || time.Since(start) > 250*time.Millisecond {
			t.Fatalf("round %d: second writer waited %v, err %v: the write lock was left held", round, time.Since(start), err)
		}
	}
}

// Expired rows count in the run; released rows neither add nor end it; only a
// settled row ends it.
func TestBreakerRunCountsExpiredAndSkipsReleased(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	seedUnclear(t, database, fixedNow)
	seedUnclear(t, database, fixedNow)
	seed(t, database, fixedNow, "released", 0)
	if _, err := l.reserve(ctx, probeReservation()); err != nil {
		t.Fatalf("two unclear and a released row: err = %v, want nil", err)
	}
	// That reservation goes stale and expires: it is the third run row.
	fcNow := fixedNow.Add(11 * time.Minute)
	l2 := NewLedger(database, clock.Clock{Now: func() time.Time { return fcNow }})
	if _, err := l2.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("two unclear and one expired row: err = %v, want ErrPaused", err)
	}
}

// A model without a verified price is refused, gpt-5.6-sol included (its
// published price ended 2026-11-30); nothing is sent and no row is written.
func TestExpiredOrMissingPriceIsRefused(t *testing.T) {
	database, l, _ := newFixture(t)
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("must not be sent")
		return nil, nil
	})}
	for _, model := range []string{"gpt-5.6-sol", "claude-unknown-9"} {
		body := []byte(fmt.Sprintf(`{"model":%q,"max_output_tokens":10,"store":false,"input":[]}`, model))
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(body))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNoPrice) {
			t.Fatalf("%s: err = %v, want ErrNoPrice", model, err)
		}
	}
	var rows int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d rows for refused models", rows)
	}
}

// Every reservation stores the date the prices were read and the table revision.
func TestRowStoresPriceDateAndRev(t *testing.T) {
	database, l, _ := newFixture(t)
	if _, err := l.reserve(context.Background(), probeReservation()); err != nil {
		t.Fatal(err)
	}
	var date string
	var rev int
	if err := database.QueryRow(`SELECT price_date, price_rev FROM ai_spend_ledger`).Scan(&date, &rev); err != nil {
		t.Fatal(err)
	}
	if date != PriceDate || rev != PriceRev {
		t.Fatalf("stored %s rev %d, want %s rev %d", date, rev, PriceDate, PriceRev)
	}
}

// The ledger is append-only: these changes are refused by the table's triggers,
// and a settle, a late settle and a correction are accepted.
func TestLedgerTriggersRefuseRewrites(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	refuse := func(name, stmt string, args ...any) {
		t.Helper()
		if _, err := database.Exec(stmt, args...); err == nil {
			t.Errorf("%s: expected the trigger to refuse", name)
		}
	}
	ins := `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month) VALUES ('a','t','anthropic','claude-sonnet-5','normal', ?, 100, '2026-12-13', 1, ?, '2026-12')`
	at := clock.FormatInstant(fixedNow)
	refuse("insert as settled", ins, "settled", at)
	refuse("insert as unclear", ins, "unclear", at)
	seed(t, database, fixedNow, "settled", 100)  // id 1
	seed(t, database, fixedNow, "unclear", 100)  // id 2
	seed(t, database, fixedNow, "released", 0)   // id 3
	seed(t, database, fixedNow, "expired", 100)  // id 4
	seed(t, database, fixedNow, "reserved", 100) // id 5
	refuse("OR REPLACE", `INSERT OR REPLACE INTO ai_spend_ledger (id, agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month) VALUES (5,'a','t','anthropic','claude-sonnet-5','normal','reserved',1,'2026-12-13',1,?,'2026-12')`, at)
	refuse("delete", `DELETE FROM ai_spend_ledger WHERE id = 5`)
	refuse("identity change", `UPDATE ai_spend_ledger SET reserved_micro = 1 WHERE id = 5`)
	refuse("price stamp change", `UPDATE ai_spend_ledger SET price_rev = 2 WHERE id = 5`)
	refuse("change a settled row", `UPDATE ai_spend_ledger SET settled_micro = 1 WHERE id = 1`)
	corr := func(id int, micro int) string {
		reason := "console_not_billed"
		if micro != 0 {
			reason = "console_billed_less"
		}
		return fmt.Sprintf(`INSERT INTO ai_spend_corrections (ledger_id, corrected_micro, reason, corrected_at) VALUES (%d, %d, '%s', '2026-12-13T15:00:00.000000000Z')`, id, micro, reason)
	}
	refuse("correct a settled row", corr(1, 0))
	refuse("correct a released row", corr(3, 0))
	refuse("correct a reserved row", corr(5, 0))
	refuse("correct upwards", corr(2, 101))
	refuse("rewrite an unclear row", `UPDATE ai_spend_ledger SET settled_micro = 5 WHERE id = 2`)
	refuse("unclear back to settled", `UPDATE ai_spend_ledger SET state = 'settled', settled_micro = 5 WHERE id = 2`)
	refuse("expired back to reserved", `UPDATE ai_spend_ledger SET state = 'reserved' WHERE id = 4`)
	if _, err := database.Exec(corr(2, 40)); err != nil {
		t.Fatalf("correct an unclear row: %v", err)
	}
	refuse("second correction", corr(2, 0))
	refuse("update a correction", `UPDATE ai_spend_corrections SET corrected_micro = 1`)
	refuse("delete a correction", `DELETE FROM ai_spend_corrections`)
	if _, err := database.Exec(corr(4, 0)); err != nil {
		t.Fatalf("correct an expired row: %v", err)
	}
	refuse("late settle of a corrected expired row", `UPDATE ai_spend_ledger SET state = 'settled', settled_micro = 1 WHERE id = 4`)
	// A normal settle and a late settle (expired row, no correction) still work.
	if err := l.settle(ctx, 5, "settled", func() *int64 { v := int64(7); return &v }(), &tokenCount{in: 1, out: 1, served: "claude-sonnet-5"}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	var state string
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 5`).Scan(&state)
	if state != "settled" {
		t.Fatalf("row 5 state %q after settle", state)
	}
}

// A ledger locked by another writer refuses a reservation (it cannot take the
// write lock in time) and nothing is written; the lock is not left held.
func TestLockedLedgerRefusesReservation(t *testing.T) {
	database, l, _ := newFixture(t)
	holder, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := l.reserve(ctx, probeReservation()); err == nil {
		t.Fatal("a locked ledger must refuse")
	}
	holder.ExecContext(context.Background(), "ROLLBACK")
	holder.Close()
	var rows int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d rows written while locked", rows)
	}
	if _, err := l.reserve(context.Background(), probeReservation()); err != nil {
		t.Fatalf("after the lock is released: %v", err)
	}
}

// The dated-snapshot rule. A served name counts as the requested id only if it
// is exactly that id plus a date suffix in the provider's own form, and the
// requested id has a price. The named fallback follows the same rule.
func TestDatedSnapshotRule(t *testing.T) {
	cost := func(served string, fallback bool, model string) (int64, priceStatus) {
		u := replyUsage{usage: usage{InputTokens: cnt(5), OutputTokens: cnt(2)}, served: served}
		res, st := usageCost(u, model, fallback)
		c := res.cost
		return c, st
	}
	old := datedSnapshotsBilledAsBase
	defer func() { datedSnapshotsBilledAsBase = old }()

	// Verified billing: a dated name settles at the base price, both providers.
	datedSnapshotsBilledAsBase = true
	for _, c := range []struct {
		model, served string
		fallback      bool
		want          int64
	}{
		{"gpt-6.1-sol", "gpt-6.1-sol-2026-11-01", false, 30},
		{"gpt-6.1-sol", "gpt-6.1-sol", false, 30},
		{"claude-sonnet-5-5", "claude-sonnet-5-5-20261101", false, 30},
		{"claude-sonnet-5-5", "claude-sonnet-5-20261101", true, 30}, // the named fallback, dated, at its own price
	} {
		got, st := cost(c.served, c.fallback, c.model)
		if st != priceOK || got != c.want {
			t.Errorf("%s as %s: cost %d status %d, want %d ok", c.served, c.model, got, st, c.want)
		}
	}
	// Whatever the flag says, these stay unpriced (unclear at worst case).
	for _, c := range []struct {
		model, served string
		fallback      bool
	}{
		{"gpt-6.1-sol", "gpt-6.1-sol-mini-2026-11-01", false},
		{"gpt-6.1-sol", "gpt-6.1-sol-mini", false},
		{"gpt-6.1-sol", "gpt-6.1-sol-latest", false},
		{"gpt-6.1-sol", "gpt-6.1-sol-2026-13-45", false},
		{"gpt-6.1-sol", "gpt-6.1-sol-20261101", false}, // Anthropic's date form on OpenAI
		{"gpt-6.1-sol", "gpt-5.6-sol-2026-11-01", false},
		{"gpt-6.1-sol", "claude-sonnet-5-5", false},
		{"claude-sonnet-5-5", "claude-sonnet-5-5-20261345", false},
		{"claude-sonnet-5-5", "claude-sonnet-5-5-2026-11-01", false},
		{"claude-sonnet-5-5", "claude-sonnet-5-5-latest", false},
		{"claude-sonnet-5-5", "claude-opus-5-5-20261101", false},
		{"claude-sonnet-5-5", "claude-sonnet-5-20261101", false}, // fallback not in the request
		{"claude-unpriced-9", "claude-unpriced-9-20261101", false},
	} {
		if _, st := cost(c.served, c.fallback, c.model); st != priceUnpriced {
			t.Errorf("%s as %s: status %d, want unpriced", c.served, c.model, st)
		}
	}
}

// With billing of dated names not verified (the default), a dated served name
// holds the worst case as 'held' and does not count toward the three-in-a-row
// pause; a wrong-family name stays 'unclear' and does.
func TestDatedSnapshotIsHeldAndOutsideThePauseUntilVerified(t *testing.T) {
	database, l, _ := newFixture(t)
	if datedSnapshotsBilledAsBase {
		t.Fatal("billing of dated names is not verified; the flag must default to false")
	}
	reply := `{"status":"completed","model":"gpt-6.1-sol-2026-11-01","usage":{"input_tokens":5,"output_tokens":2},"output":[]}`
	m := &Meter{Ledger: l, Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	send := func() error {
		body := []byte(`{"model":"gpt-6.1-sol","max_output_tokens":10,"store":false,"input":[]}`)
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(body))
		resp, err := m.RoundTrip(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	for i := 0; i < 5; i++ {
		if err := send(); err != nil {
			t.Fatalf("send %d: %v (held rows must not trip the pause)", i, err)
		}
	}
	var held int
	var reserved, counted int64
	database.QueryRow(`SELECT COUNT(*), COALESCE(SUM(reserved_micro),0) FROM ai_spend_ledger WHERE state = 'held'`).Scan(&held, &reserved)
	counted, _ = l.Counted(context.Background())
	if held != 5 || counted != reserved {
		t.Fatalf("held rows %d, counted %d, reserved %d: held rows must count at their worst case", held, counted, reserved)
	}
	// A held row can be corrected like an unclear one.
	if err := l.Correct(context.Background(), 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatalf("correct a held row: %v", err)
	}
	// A wrong-family served name is unclear and does count toward the pause.
	reply = `{"status":"completed","model":"gpt-6.1-sol-mini","usage":{"input_tokens":5,"output_tokens":2},"output":[]}`
	for i := 0; i < 3; i++ {
		if err := send(); err != nil {
			t.Fatal(err)
		}
	}
	if err := send(); !errors.Is(err, ErrPaused) {
		t.Fatalf("after three unclear rows: err = %v, want ErrPaused", err)
	}
}

// Cache-read tokens settle at the model's own cache-read price: 0.10 USD per
// MTok on Sonnet 5.5 and 0.20 on Opus 5.5 (Anthropic models page, 2026-12-13).
func TestCacheReadSettlesAtTheModelsCacheReadPrice(t *testing.T) {
	u := replyUsage{usage: usage{InputTokens: cnt(0), OutputTokens: cnt(0), CacheRead: cnt(1_000_000)}}
	for model, want := range map[string]int64{"claude-sonnet-5-5": 100_000, "claude-opus-5-5": 200_000} {
		res, st := usageCost(u, model, false)
		got := res.cost
		if st != priceOK || got != want {
			t.Errorf("%s: cache read cost %d (status %d), want %d", model, got, st, want)
		}
	}
}

// A caller's cancel cannot end a correction's COMMIT (plan P4): the audit hook
// cancels the caller's context after the correction row is inserted, so the
// cancel lands between the INSERT and COMMIT. The correction must still commit,
// with exactly one correction row and one audit row.
func TestCorrectionIgnoresTheCallersCancel(t *testing.T) {
	database, l, _ := newFixture(t)
	seedUnclear(t, database, fixedNow)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audit := defaultAudit(l, testWho)
	err := l.correct(ctx, 1, 0, ReasonNotBilled, func(c context.Context, conn *sql.Conn, id, held, corrected int64) error {
		if err := audit(c, conn, id, held, corrected); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("correct after the caller cancelled: %v", err)
	}
	if n := countRows(t, database, "ai_spend_corrections"); n != 1 {
		t.Fatalf("correction rows = %d, want 1", n)
	}
	if n := countRows(t, database, "audit_events"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}

func dumpLedger(t *testing.T, database *sql.DB) string {
	t.Helper()
	rows, err := database.Query(`SELECT id, agent, task, provider, model, class, state, reserved_micro, settled_micro, price_date, price_rev, input_tokens, output_tokens, created_at, settled_at FROM ai_spend_ledger ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var id, res, rev int64
		var in, outT sql.NullInt64
		var agent, task, prov, model, class, state, pd, created string
		var settled sql.NullInt64
		var settledAt sql.NullString
		if err := rows.Scan(&id, &agent, &task, &prov, &model, &class, &state, &res, &settled, &pd, &rev, &in, &outT, &created, &settledAt); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&out, id, agent, task, prov, model, class, state, res, settled, pd, rev, in, outT, created, settledAt)
	}
	return out.String()
}

func countRows(t *testing.T, database *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// (a) A correction appends its own row and an audit record; no ledger row is
// updated or deleted. Counted spend drops to the corrected figure.
func TestCorrectionNeverUpdatesOrDeletesALedgerRow(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	seed(t, database, fixedNow, "settled", usd(1))
	before := dumpLedger(t, database)
	countedBefore, _ := l.Counted(ctx)

	if err := l.Correct(ctx, 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatalf("correct: %v", err)
	}
	if after := dumpLedger(t, database); after != before {
		t.Fatalf("a ledger row changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if n := countRows(t, database, "ai_spend_corrections"); n != 1 {
		t.Fatalf("corrections = %d, want 1", n)
	}
	var detail, action string
	if err := database.QueryRow(`SELECT action, detail FROM audit_events`).Scan(&action, &detail); err != nil {
		t.Fatal(err)
	}
	if action != "settings.ai_usage.correct" || detail != "held=1 corrected=0" {
		t.Fatalf("audit row %q %q", action, detail)
	}
	countedAfter, _ := l.Counted(ctx)
	if countedAfter != countedBefore-1 {
		t.Fatalf("counted %d -> %d, want one micro-USD less", countedBefore, countedAfter)
	}
	// Only a held row: the settled row cannot be corrected.
	if err := l.Correct(ctx, 4, 0, ReasonNotBilled, testWho); !errors.Is(err, ErrCorrectionRefused) {
		t.Fatalf("correct a settled row: %v, want ErrCorrectionRefused", err)
	}
	if err := l.Correct(ctx, 2, 5, ReasonNotBilled, testWho); !errors.Is(err, ErrCorrectionRefused) {
		t.Fatalf("correct above the held amount: %v, want ErrCorrectionRefused", err)
	}
}

// (b) A second correction on the same row is refused and writes nothing.
func TestSecondCorrectionOnTheSameRowIsRefused(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	seedUnclear(t, database, fixedNow)
	if err := l.Correct(ctx, 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatal(err)
	}
	if err := l.Correct(ctx, 1, 0, ReasonBilledLess, testWho); !errors.Is(err, ErrCorrectionRefused) {
		t.Fatalf("second correction: %v, want ErrCorrectionRefused", err)
	}
	if countRows(t, database, "ai_spend_corrections") != 1 || countRows(t, database, "audit_events") != 1 {
		t.Fatalf("a refused second correction wrote a row")
	}
}

// (c) If the audit insert fails, neither the correction nor the audit row is written.
func TestFailedAuditInsertWritesNeitherRow(t *testing.T) {
	database, l, _ := newFixture(t)
	seedUnclear(t, database, fixedNow)
	before := dumpLedger(t, database)
	err := l.correct(context.Background(), 1, 0, ReasonNotBilled, func(context.Context, *sql.Conn, int64, int64, int64) error {
		return errors.New("audit insert failed")
	})
	if err == nil {
		t.Fatal("expected the audit failure to surface")
	}
	if countRows(t, database, "ai_spend_corrections") != 0 || countRows(t, database, "audit_events") != 0 {
		t.Fatal("a correction or audit row was written although the audit insert failed")
	}
	if dumpLedger(t, database) != before {
		t.Fatal("the ledger changed")
	}
	// The row can still be corrected afterwards.
	if err := l.Correct(context.Background(), 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatalf("correct after a failed attempt: %v", err)
	}
}

// Only anthropic-version (pinned) and the one fallback beta may be sent; every
// other anthropic-* header is refused with nothing sent and no row written.
func TestHeaderAllowlist(t *testing.T) {
	fb := map[string]any{"model": "claude-sonnet-5-5", "max_tokens": 100,
		"messages":  []any{map[string]any{"role": "user", "content": "hi"}},
		"fallbacks": []any{map[string]any{"model": "claude-sonnet-5"}}}
	plain := map[string]any{"model": "claude-sonnet-5-5", "max_tokens": 100,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	cases := []struct {
		name   string
		url    string
		body   map[string]any
		header map[string][]string
		ok     bool
	}{
		{"no anthropic headers", "https://api.anthropic.com/v1/messages", plain, nil, true},
		{"pinned version", "https://api.anthropic.com/v1/messages", plain, map[string][]string{"Anthropic-Version": {"2023-06-01"}}, true},
		{"fallback beta on the fallback request", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"server-side-fallback-2026-07-01"}}, true},
		{"changed version", "https://api.anthropic.com/v1/messages", plain, map[string][]string{"Anthropic-Version": {"2024-01-01"}}, false},
		{"two version values", "https://api.anthropic.com/v1/messages", plain, map[string][]string{"Anthropic-Version": {"2023-06-01", "2023-06-01"}}, false},
		{"extra anthropic header", "https://api.anthropic.com/v1/messages", plain, map[string][]string{"Anthropic-Dangerous": {"1"}}, false},
		{"lowercase map key", "https://api.anthropic.com/v1/messages", plain, map[string][]string{"anthropic-extra": {"1"}}, false},
		{"beta without a fallback", "https://api.anthropic.com/v1/messages?beta=true", plain,
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-07-01"}}, false},
		{"beta on the plain route", "https://api.anthropic.com/v1/messages", fb,
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-07-01"}}, false},
		{"other beta value", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-06-01"}}, false},
		{"fast mode beta", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Beta": {"fast-mode-2026-02-01"}}, false},
		{"fallback credit beta", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Beta": {"fallback-credit-2026-07-01"}}, false},
		{"two beta values", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-07-01", "fast-mode-2026-02-01"}}, false},
		{"comma list in one beta value", "https://api.anthropic.com/v1/messages?beta=true", fb,
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-07-01,fast-mode-2026-02-01"}}, false},
		{"beta on another model", "https://api.anthropic.com/v1/messages?beta=true",
			map[string]any{"model": "claude-opus-5-5", "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
				"fallbacks": []any{map[string]any{"model": "claude-sonnet-5"}}},
			map[string][]string{"Anthropic-Beta": {"server-side-fallback-2026-07-01"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			database, l, _ := newFixture(t)
			sent := 0
			m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sent++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2}}`))}, nil
			})}
			raw, _ := json.Marshal(c.body)
			req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
				http.MethodPost, c.url, bytes.NewReader(raw))
			req.Header = http.Header(c.header)
			if req.Header == nil {
				req.Header = http.Header{}
			}
			_, err := m.RoundTrip(req)
			if c.ok {
				if err != nil || sent != 1 {
					t.Fatalf("err = %v sent = %d, want one send", err, sent)
				}
				return
			}
			if !errors.Is(err, ErrNotRecognised) || sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
				t.Fatalf("err = %v sent = %d rows = %d, want a refusal with nothing sent", err, sent, countRows(t, database, "ai_spend_ledger"))
			}
		})
	}
	t.Run("openai route refuses any anthropic header", func(t *testing.T) {
		_, l, _ := newFixture(t)
		m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("must not be sent")
			return nil, nil
		})}
		raw := []byte(`{"model":"gpt-6.1-sol","max_output_tokens":100,"store":false,"input":[{"role":"user","content":"hi"}]}`)
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(raw))
		req.Header = http.Header{"Anthropic-Version": {"2023-06-01"}}
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) {
			t.Fatalf("err = %v, want ErrNotRecognised", err)
		}
	})
}

// The migration's own limits (binding 6): positive ids, release only from
// reserved, "not billed" only at 0.
func TestMigrationLimits(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	at := clock.FormatInstant(fixedNow)
	for _, id := range []int{-1, 0} {
		if _, err := database.Exec(`INSERT INTO ai_spend_ledger (id, agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
			VALUES (?, 'a','t','anthropic','claude-sonnet-5','normal','reserved',1,'2026-12-13',1,?,'2026-12')`, id, at); err == nil {
			t.Errorf("ledger id %d was accepted", id)
		}
	}
	seed(t, database, fixedNow, "unclear", 100) // id 1
	seed(t, database, fixedNow, "expired", 100) // id 2
	seed(t, database, fixedNow, "reserved", 100)
	for _, id := range []int{-1, 0} {
		if _, err := database.Exec(`INSERT INTO ai_spend_corrections (id, ledger_id, corrected_micro, reason, corrected_at)
			VALUES (?, 1, 0, 'console_not_billed', '2026-12-13T15:00:00.000000000Z')`, id); err == nil {
			t.Errorf("correction id %d was accepted", id)
		}
	}
	// A new row after the refused ones still inserts: nothing sits at a low id.
	seed(t, database, fixedNow, "reserved", 1)

	if _, err := database.Exec(`UPDATE ai_spend_ledger SET state = 'released', settled_micro = 0 WHERE id = 2`); err == nil {
		t.Error("an expired row was released")
	}
	if err := l.settle(ctx, 2, "released", func() *int64 { v := int64(0); return &v }(), nil); err != nil {
		t.Fatal(err)
	}
	var state string
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 2`).Scan(&state)
	if state != "expired" {
		t.Errorf("a late release changed an expired row to %q", state)
	}
	if err := l.settle(ctx, 3, "released", func() *int64 { v := int64(0); return &v }(), nil); err != nil {
		t.Fatal(err)
	}
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 3`).Scan(&state)
	if state != "released" {
		t.Errorf("a reserved row released to %q", state)
	}
	// An expired row may still settle late.
	if err := l.settle(ctx, 2, "settled", func() *int64 { v := int64(5); return &v }(), &tokenCount{in: 1, out: 1, served: "claude-sonnet-5"}); err != nil {
		t.Fatal(err)
	}
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 2`).Scan(&state)
	if state != "settled" {
		t.Errorf("a late settle left the row %q", state)
	}

	if _, err := database.Exec(`INSERT INTO ai_spend_corrections (ledger_id, corrected_micro, reason, corrected_at)
		VALUES (1, 5, 'console_not_billed', '2026-12-13T15:00:00.000000000Z')`); err == nil {
		t.Error("console_not_billed with a non-zero amount was accepted by the trigger")
	}
	if err := l.Correct(ctx, 1, 5, ReasonNotBilled, testWho); !errors.Is(err, ErrCorrectionRefused) {
		t.Errorf("Correct not billed at 5: err = %v, want refused", err)
	}
	if err := l.Correct(ctx, 1, 5, ReasonBilledLess, testWho); err != nil {
		t.Errorf("billed_less at 5 refused: %v", err)
	}
}

// Rows without usage keep NULL token columns (binding 6); a settled row keeps its tokens.
func TestTokenColumnsAreNullWithoutUsage(t *testing.T) {
	read := func(handler http.HandlerFunc, closed bool) (state string, in, out sql.NullInt64) {
		t.Helper()
		database, l, _ := newFixture(t)
		var host string
		if closed {
			ln, _ := net.Listen("tcp", "127.0.0.1:0")
			host = ln.Addr().String()
			ln.Close()
		} else {
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			host = strings.TrimPrefix(srv.URL, "http://")
		}
		m := &Meter{Ledger: l, Next: http.DefaultTransport, Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages"}}}
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}),
			http.MethodPost, "http://"+host+"/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5-5", 10)))
		if resp, err := (&http.Client{Transport: m}).Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		if err := database.QueryRow(`SELECT state, input_tokens, output_tokens FROM ai_spend_ledger`).Scan(&state, &in, &out); err != nil {
			t.Fatal(err)
		}
		return
	}
	for name, c := range map[string]struct {
		h      http.HandlerFunc
		closed bool
		state  string
		nulls  bool
	}{
		"unclear without usage": {statusReply(200, `{"id":"x"}`), false, "unclear", true},
		"unclear empty usage":   {statusReply(200, `{"model":"claude-sonnet-5-5","usage":{}}`), false, "unclear", true},
		"unclear on 500":        {statusReply(500, `{}`), false, "unclear", true},
		"released":              {nil, true, "released", true},
		"settled":               {statusReply(200, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2}}`), false, "settled", false},
	} {
		t.Run(name, func(t *testing.T) {
			state, in, out := read(c.h, c.closed)
			if state != c.state {
				t.Fatalf("state = %q, want %q", state, c.state)
			}
			if c.nulls && (in.Valid || out.Valid) {
				t.Fatalf("tokens = %v/%v, want NULL", in, out)
			}
			if !c.nulls && (!in.Valid || in.Int64 != 5 || !out.Valid || out.Int64 != 2) {
				t.Fatalf("tokens = %v/%v, want 5/2", in, out)
			}
		})
	}
}

// The audit row carries the real actor reference, ingress and request id; a
// caller without them writes nothing.
func TestCorrectionAuditCarriesTheCaller(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	seedUnclear(t, database, fixedNow)
	for _, who := range []Who{{}, {ActorRef: "s", Ingress: "public"}, {ActorRef: "s", RequestID: "r"}, {Ingress: "public", RequestID: "r"}, {ActorRef: "s", Ingress: "elsewhere", RequestID: "r"}} {
		if err := l.Correct(ctx, 1, 0, ReasonNotBilled, who); !errors.Is(err, ErrNoActor) {
			t.Fatalf("who %+v: err = %v, want ErrNoActor", who, err)
		}
	}
	if countRows(t, database, "ai_spend_corrections") != 0 || countRows(t, database, "audit_events") != 0 {
		t.Fatal("a refused caller wrote rows")
	}
	if err := l.Correct(ctx, 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatal(err)
	}
	var ref, ingress, req, actor string
	if err := database.QueryRow(`SELECT actor_type, actor_ref, ingress, request_id FROM audit_events`).Scan(&actor, &ref, &ingress, &req); err != nil {
		t.Fatal(err)
	}
	if actor != "human" || ref != testWho.ActorRef || ingress != testWho.Ingress || req != testWho.RequestID {
		t.Fatalf("audit row = %q %q %q %q", actor, ref, ingress, req)
	}
}

// A reservation dated ahead of now expires at startup.
func TestFutureDatedRowsExpireAtStartupAndCountFromNow(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	seed(t, database, fixedNow.Add(48*time.Hour), "reserved", 100)
	seed(t, database, fixedNow.Add(-time.Minute), "reserved", 100) // recent: stays open
	if err := l.ExpireStale(ctx); err != nil {
		t.Fatal(err)
	}
	var future, recent string
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 1`).Scan(&future)
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 2`).Scan(&recent)
	if future != "expired" || recent != "reserved" {
		t.Fatalf("future = %q recent = %q, want expired and reserved", future, recent)
	}
}

// A cancelled request never reserves and never sends, even when the cancel
// lands while the body is being checked (a body reader that cancels mid-read).
func TestCancelledRequestNeverReserves(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx, cancel := context.WithCancel(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat", Class: ClassNormal}))
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a cancelled request must never be sent")
		return nil, nil
	}), Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: "x.test", Path: "/v1/messages"}}}
	body := io.NopCloser(readerFunc(func(p []byte) (int, error) { cancel(); return 0, io.EOF }))
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://x.test/v1/messages", body)
	// An empty body is refused before the cancel matters; give it real bytes first.
	req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(smallBody("claude-sonnet-5-5", 10)), body))
	if _, err := m.RoundTrip(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := countRows(t, database, "ai_spend_ledger"); n != 0 {
		t.Fatalf("a cancelled request wrote %d rows", n)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// An OpenAI body must carry "store": false; leaving it out is refused.
func TestOpenAIBodyMustCarryStoreFalse(t *testing.T) {
	body := func(extra string) []byte {
		return []byte(`{"model":"m","max_output_tokens":100,"input":[{"role":"user","content":"hi"}]` + extra + `}`)
	}
	if err := validateBody("openai", "", body(`,"store":false`)); err != nil {
		t.Fatalf("store false refused: %v", err)
	}
	for name, b := range map[string][]byte{"missing": body(""), "true": body(`,"store":true`), "null": body(`,"store":null`)} {
		if err := validateBody("openai", "", b); !errors.Is(err, ErrNotRecognised) {
			t.Errorf("%s: err %v, want ErrNotRecognised", name, err)
		}
	}
}
