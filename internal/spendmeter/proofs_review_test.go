package spendmeter

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
)

// Proofs GYST-199's reviewers found missing (code p8 #9, security p5 #6).

func openPool(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

const okReply = `{"model":"claude-sonnet-5","usage":{"input_tokens":5,"output_tokens":2}}`

func labelled(ctx context.Context) context.Context {
	return WithLabel(ctx, Label{Agent: "coach", Task: "chat"})
}

// Two pools on one file (what two processes are to SQLite), ten callers whose
// replies are held at the provider. Room for exactly three requests: the cap is
// met with equality, three go, seven are refused, and each send the provider
// saw has exactly one reserved row, all counted at their worst case while the
// replies are still held.
func TestTwoPoolsWithHeldRepliesNeverPassTheLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gyst.db")
	setup := openPool(t, path)
	if err := db.Migrate(setup, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	second := openPool(t, path)
	fc := &fakeClock{now: fixedNow}
	c := clock.Clock{Now: fc.Now}
	body := smallBody("claude-sonnet-5", 100)
	bound, err := Bound(body)
	if err != nil {
		t.Fatal(err)
	}
	// Counted spend is exactly 20.00 USD minus three reservations.
	seed(t, setup, fixedNow.Add(-time.Hour), "settled", OperatingMicro-3*bound)

	release := make(chan struct{})
	var sends atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		sends.Add(1)
		<-release
		w.Write([]byte(okReply))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	routes := []Route{{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages"}}
	meters := []*Meter{
		{Ledger: NewLedger(setup, c), Next: http.DefaultTransport, Routes: routes},
		{Ledger: NewLedger(second, c), Next: http.DefaultTransport, Routes: routes},
	}

	var refused, passed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(labelled(context.Background()), http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(body))
			resp, err := (&http.Client{Transport: meters[i%2]}).Do(req)
			switch {
			case errors.Is(err, ErrOperatingLimit):
				refused.Add(1)
			case err != nil:
				t.Errorf("caller %d: %v", i, err)
			default:
				passed.Add(1)
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}(i)
	}
	deadline := time.Now().Add(15 * time.Second)
	for (sends.Load() != 3 || refused.Load() != 7) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if sends.Load() != 3 || refused.Load() != 7 {
		t.Fatalf("with replies held: %d sends and %d refusals, want 3 and 7", sends.Load(), refused.Load())
	}
	var reserved, rows int64
	setup.QueryRow(`SELECT COUNT(*), COALESCE(SUM(reserved_micro), 0) FROM ai_spend_ledger WHERE state = 'reserved'`).Scan(&rows, &reserved)
	if rows != 3 || reserved != 3*bound {
		t.Fatalf("reserved rows = %d (%d micro), want 3 rows of %d", rows, reserved, 3*bound)
	}
	if counted, _ := meters[1].Ledger.Counted(context.Background()); counted != OperatingMicro {
		t.Fatalf("counted with replies held = %d, want exactly %d", counted, OperatingMicro)
	}
	close(release)
	wg.Wait()
	var settled int
	setup.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'settled' AND id > 1`).Scan(&settled)
	if settled != 3 || passed.Load() != 3 || sends.Load() != 3 {
		t.Fatalf("after release: %d settled rows, %d passed, %d sends, want 3 each", settled, passed.Load(), sends.Load())
	}
}

// A worker process is killed with its reply outstanding. Nothing settles it.
// Its worst case still counts, a restart expires it without freeing it, and
// Settings can correct it without sending anything.
func TestKilledWorkerLeavesItsWorstCaseCountedAcrossARestart(t *testing.T) {
	if os.Getenv("SPEND_WORKER_DB") != "" {
		t.Skip("worker mode")
	}
	path := filepath.Join(t.TempDir(), "gyst.db")
	database := openPool(t, path)
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerHelper$")
	cmd.Env = append(os.Environ(), "SPEND_WORKER_DB="+path, "SPEND_WORKER_READY="+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, ready)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	offset := time.Duration(0)
	l := NewLedger(database, clock.Clock{Now: func() time.Time { return time.Now().Add(offset) }})
	bound, _ := Bound(smallBody("claude-sonnet-5", 100))
	var state string
	if err := database.QueryRow(`SELECT state FROM ai_spend_ledger`).Scan(&state); err != nil || state != "reserved" {
		t.Fatalf("killed worker's row: state %q err %v, want reserved", state, err)
	}
	if n, _ := l.Counted(context.Background()); n != bound {
		t.Fatalf("counted after the kill = %d, want its worst case %d", n, bound)
	}
	// The restarted app expires it after the TTL; the amount keeps counting.
	offset = reservationTTL + time.Minute
	restarted := NewLedger(database, clock.Clock{Now: func() time.Time { return time.Now().Add(offset) }})
	if err := restarted.ExpireStale(context.Background()); err != nil {
		t.Fatal(err)
	}
	database.QueryRow(`SELECT state FROM ai_spend_ledger`).Scan(&state)
	if n, _ := restarted.Counted(context.Background()); state != "expired" || n != bound {
		t.Fatalf("after restart: state %q counted %d, want expired and %d", state, n, bound)
	}
	if err := restarted.Correct(context.Background(), 1, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatal(err)
	}
	if n, _ := restarted.Counted(context.Background()); n != 0 {
		t.Fatalf("after the correction counted = %d, want 0", n)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the worker never reserved")
}

// TestWorkerHelper is the body of the killed worker; it does nothing unless the
// parent test started it. It reserves one request, then blocks at the "provider".
func TestWorkerHelper(t *testing.T) {
	path := os.Getenv("SPEND_WORKER_DB")
	if path == "" {
		return
	}
	database, err := db.Open(path)
	if err != nil {
		os.Exit(2)
	}
	m := &Meter{Ledger: NewLedger(database, clock.System()), Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		os.WriteFile(os.Getenv("SPEND_WORKER_READY"), []byte("x"), 0o600)
		select {} // the reply never comes; the parent kills this process
	})}
	req, _ := http.NewRequestWithContext(labelled(context.Background()), http.MethodPost, "https://api.anthropic.com/v1/messages",
		bytes.NewReader(smallBody("claude-sonnet-5", 100)))
	m.RoundTrip(req)
}

// ---- Real HTTP replay -------------------------------------------------

// HTTP/1.1: the server answers one request, then reads the next on the same
// kept-alive connection and drops it without a reply. The standard transport
// replays such a POST when it can; the meter's clone cannot be replayed, so the
// provider sees it once. The negative control proves the server can see a replay.
func TestHTTP1ReusedConnectionDropIsNotReplayed(t *testing.T) {
	var seen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		seen.Add(1)
		if r.Header.Get("X-Drop") == "1" {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.Write([]byte(okReply))
	}))
	defer srv.Close()
	body := smallBody("claude-sonnet-5", 10)
	warm := func(c *http.Client) {
		req, _ := http.NewRequestWithContext(labelled(context.Background()), http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(body))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	drop := func(c *http.Client, mutate func(*http.Request)) error {
		req, _ := http.NewRequestWithContext(labelled(context.Background()), http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(body))
		req.Header.Set("X-Drop", "1")
		mutate(req)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	// Negative control: a plain client, the request marked idempotent. It replays.
	plain := &http.Client{Transport: &http.Transport{}}
	warm(plain)
	seen.Store(0)
	_ = drop(plain, func(r *http.Request) { r.Header.Set("Idempotency-Key", "k") })
	if seen.Load() < 2 {
		t.Fatalf("control: the provider saw %d request(s); the harness cannot see a replay", seen.Load())
	}

	// Through the meter, with the same marker: exactly one send, one unclear row.
	database, l, _ := newFixture(t)
	host := strings.TrimPrefix(srv.URL, "http://")
	m := &Meter{Ledger: l, Next: &http.Transport{}, Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages"}}}
	metered := &http.Client{Transport: m}
	warm(metered)
	seen.Store(0)
	if err := drop(metered, func(r *http.Request) { r.Header.Set("Idempotency-Key", "k") }); err == nil {
		t.Fatal("a dropped reply was reported as a success")
	}
	if seen.Load() != 1 {
		t.Fatalf("through the meter the provider saw %d requests, want exactly 1", seen.Load())
	}
	var rows int
	var state string
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	database.QueryRow(`SELECT state FROM ai_spend_ledger ORDER BY id DESC LIMIT 1`).Scan(&state)
	if rows != 2 || state != "unclear" {
		t.Fatalf("%d rows, last %q, want two sends with the dropped one held unclear", rows, state)
	}
}

// h2Server is the smallest HTTP/2 server that can refuse a stream or send a
// GOAWAY on its first request: frames are written by hand, because net/http
// offers no way to do either. Later requests are answered 200.
type h2Server struct {
	addr    string
	pool    *x509.CertPool
	headers atomic.Int64 // HEADERS frames received over all connections
}

func startH2(t *testing.T, firstRequest string) *h2Server {
	t.Helper()
	cert := httptest.NewUnstartedServer(http.NotFoundHandler())
	cert.StartTLS()
	pool := x509.NewCertPool()
	pool.AddCert(cert.Certificate())
	tlsCert := cert.TLS.Certificates[0]
	cert.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &h2Server{addr: ln.Addr().String(), pool: pool}
	var first atomic.Bool
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, firstRequest, &first)
		}
	}()
	return s
}

func h2Frame(typ, flags byte, stream uint32, payload []byte) []byte {
	f := make([]byte, 9+len(payload))
	f[0], f[1], f[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	f[3], f[4] = typ, flags
	binary.BigEndian.PutUint32(f[5:], stream)
	copy(f[9:], payload)
	return f
}

func (s *h2Server) serve(conn net.Conn, firstRequest string, first *atomic.Bool) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	preface := make([]byte, 24)
	if _, err := io.ReadFull(conn, preface); err != nil {
		return
	}
	conn.Write(h2Frame(4, 0, 0, nil)) // our (empty) SETTINGS
	hdr := make([]byte, 9)
	handled := map[uint32]bool{}
	for {
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		n := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		typ, flags := hdr[3], hdr[4]
		stream := binary.BigEndian.Uint32(hdr[5:]) & 0x7fffffff
		payload := make([]byte, n)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		switch typ {
		case 4: // SETTINGS
			if flags&1 == 0 {
				conn.Write(h2Frame(4, 1, 0, nil))
			}
		case 1: // HEADERS: a request has arrived
			s.headers.Add(1)
			if !first.Swap(true) {
				switch firstRequest {
				case "refused":
					rst := make([]byte, 4)
					binary.BigEndian.PutUint32(rst, 0x7) // REFUSED_STREAM
					conn.Write(h2Frame(3, 0, stream, rst))
					continue
				case "goaway":
					ga := make([]byte, 8) // last stream 0: nothing was processed
					conn.Write(h2Frame(7, 0, 0, ga))
					// GYST-340: closing here, with the client's request body
					// still in flight, reset the connection; a client write that
					// lost that race failed with "broken pipe" before it could
					// read the GOAWAY and replay. Read until the request is
					// complete (END_STREAM), then close.
					if flags&1 == 0 {
						drainTo(conn, stream)
					}
					return
				}
			}
			handled[stream] = true
			if flags&1 != 0 {
				s.reply(conn, stream)
			}
		case 0: // DATA
			if flags&1 != 0 && handled[stream] {
				s.reply(conn, stream)
			}
		}
	}
}

// drainTo reads and discards frames until the client has finished sending the
// given stream.
func drainTo(conn net.Conn, stream uint32) {
	hdr := make([]byte, 9)
	for {
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		n := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
			return
		}
		if binary.BigEndian.Uint32(hdr[5:])&0x7fffffff == stream && (hdr[3] == 0 || hdr[3] == 1) && hdr[4]&1 != 0 {
			return
		}
	}
}

func (s *h2Server) reply(conn net.Conn, stream uint32) {
	conn.Write(h2Frame(1, 4, stream, []byte{0x88})) // :status 200
	conn.Write(h2Frame(0, 1, stream, []byte(okReply)))
}

func (s *h2Server) transport() *http.Transport {
	return &http.Transport{TLSClientConfig: &tls.Config{RootCAs: s.pool}, ForceAttemptHTTP2: true}
}

// HTTP/2: the first request is refused (RST_STREAM REFUSED_STREAM) or the
// connection says GOAWAY with nothing processed. Both are cases the transport
// replays when the body can be rewound. Through the meter it cannot, so the
// server sees one request; the control, a plain client with a rewindable body,
// sees the replay.
func TestHTTP2RefusedStreamAndGoAwayAreNotReplayed(t *testing.T) {
	for _, mode := range []string{"refused", "goaway"} {
		t.Run(mode, func(t *testing.T) {
			body := smallBody("claude-sonnet-5", 10)

			control := startH2(t, mode)
			req, _ := http.NewRequest(http.MethodPost, "https://"+control.addr+"/v1/messages", bytes.NewReader(body))
			resp, err := (&http.Client{Transport: control.transport(), Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				t.Fatalf("control: %v", err)
			}
			resp.Body.Close()
			if control.headers.Load() != 2 {
				t.Fatalf("control: the server saw %d requests, want 2 (a replay)", control.headers.Load())
			}

			database, l, _ := newFixture(t)
			metered := startH2(t, mode)
			m := &Meter{Ledger: l, Next: metered.transport(), Routes: []Route{{Provider: "anthropic", Scheme: "https", Host: metered.addr, Path: "/v1/messages"}}}
			// The SDK builds requests with a rewindable body, as the control does.
			req, _ = http.NewRequestWithContext(labelled(context.Background()), http.MethodPost, "https://"+metered.addr+"/v1/messages", bytes.NewReader(body))
			resp, err = (&http.Client{Transport: m, Timeout: 10 * time.Second}).Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatal("a refused or abandoned send was reported as a success")
			}
			if metered.headers.Load() != 1 {
				t.Fatalf("through the meter the server saw %d requests, want exactly 1 (%v)", metered.headers.Load(), err)
			}
			var state string
			if err := database.QueryRow(`SELECT state FROM ai_spend_ledger`).Scan(&state); err != nil {
				t.Fatal(err)
			}
			// A connection was obtained, so the worst case is held, never released.
			if state != "unclear" {
				t.Fatalf("row state %q, want unclear: money is held after a connection was made", state)
			}
		})
	}
	_ = fmt.Sprint
}
