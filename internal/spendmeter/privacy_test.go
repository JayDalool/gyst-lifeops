package spendmeter

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// Privacy markers (plan): text planted in the prompt, the reply, the photo, the
// key and the error must never reach the ledger, the corrections, the audit
// detail or a log line, after a success, a refusal, an error and a panic.
const (
	markPrompt = "MARK_PROMPT_zq81"
	markReply  = "MARK_REPLY_zq82"
	markPhoto  = "MARK_PHOTO_zq83"
	markKey    = "MARK_KEY_zq84"
	markError  = "MARK_ERROR_zq85"
)

var allMarks = []string{markPrompt, markReply, markPhoto, markKey, markError}

func markedRequest(ctx context.Context, url string) *http.Request {
	body := `{"model":"claude-sonnet-5-5","max_tokens":10,"system":"` + markPrompt + `","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"` + markPrompt + `"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + markPhoto + `"}}]}]}`
	req, _ := http.NewRequestWithContext(WithLabel(ctx, Label{Agent: "coach", Task: "chat"}),
		http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("X-Api-Key", markKey)
	req.Header.Set("Authorization", "Bearer "+markKey)
	return req
}

func dumpTable(t *testing.T, database *sql.DB, table string) string {
	t.Helper()
	rows, err := database.Query(`SELECT * FROM ` + table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, v := range vals {
			out.WriteString(strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(toText(v), "\n", " "), "\x00", "")))
			out.WriteString("|")
		}
		out.WriteString("\n")
	}
	return out.String()
}

func toText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(x)
	case string:
		return x
	}
	return fmt.Sprint(v)
}

func TestNoMarkerReachesTheLedgerCorrectionsAuditOrLogs(t *testing.T) {
	var logs bytes.Buffer
	oldLog, oldSlog := log.Writer(), slog.Default()
	log.SetOutput(&logs)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { log.SetOutput(oldLog); slog.SetDefault(oldSlog) })

	database, l, _ := newFixture(t)
	routes := []Route{{Provider: "anthropic", Scheme: "http", Host: "x.test", Path: "/v1/messages"}}
	run := func(name string, next http.RoundTripper, mutate func(*http.Request) *http.Request, panics bool) {
		t.Helper()
		m := &Meter{Ledger: l, Next: next, Routes: routes}
		req := markedRequest(context.Background(), "http://x.test/v1/messages")
		if mutate != nil {
			req = mutate(req)
		}
		func() {
			defer func() {
				r := recover()
				if panics != (r != nil) {
					t.Fatalf("%s: panic = %v, want panic %v", name, r, panics)
				}
			}()
			if resp, err := m.RoundTrip(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	reply := func(status int, body string) http.RoundTripper {
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
	}
	// success
	run("success", reply(200, `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"`+markReply+`"}],"usage":{"input_tokens":5,"output_tokens":2}}`), nil, false)
	// error reply with the marker in its body
	run("error reply", reply(500, `{"error":{"message":"`+markError+" "+markReply+`"}}`), nil, false)
	// send error carrying the marker
	run("send error", roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New(markError + " " + markKey) }), nil, false)
	// refusals: unknown route, no label, header refusal
	run("unknown route", reply(200, `{}`), func(r *http.Request) *http.Request {
		r2 := markedRequest(context.Background(), "http://x.test/v1/complete")
		return r2
	}, false)
	run("no label", reply(200, `{}`), func(r *http.Request) *http.Request {
		r2, _ := http.NewRequest(http.MethodPost, "http://x.test/v1/messages", r.Body)
		r2.Header.Set("X-Api-Key", markKey)
		return r2
	}, false)
	run("extra header", reply(200, `{}`), func(r *http.Request) *http.Request {
		r.Header.Set("Anthropic-Extra", markKey)
		return r
	}, false)
	// panic inside the send
	run("panic", roundTripFunc(func(*http.Request) (*http.Response, error) { panic(markError + " " + markKey) }), nil, true)

	// Correcting the unclear row (the error reply) writes a correction and its audit record.
	if err := l.Correct(context.Background(), 2, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatal(err)
	}

	var all strings.Builder
	for _, table := range []string{"ai_spend_ledger", "ai_spend_corrections", "audit_events"} {
		all.WriteString(dumpTable(t, database, table))
	}
	all.WriteString(logs.String())
	for _, mark := range allMarks {
		if strings.Contains(all.String(), mark) {
			t.Errorf("marker %s reached the ledger, corrections, audit or logs", mark)
		}
	}
	if countRows(t, database, "ai_spend_ledger") != 4 {
		t.Errorf("rows = %d, want 4 (success, error reply, send error, panic)", countRows(t, database, "ai_spend_ledger"))
	}
}

// GYST-199 review r2 p5 #2: an unverified model name in a reply, beside a valid
// named iteration, leaves the row unclear with the full reserve, and the name
// never reaches storage.
func TestUnverifiedReplyModelStaysUnclearAndIsNotStored(t *testing.T) {
	const marker = "fictional-reply-marker"
	replies := map[string]string{
		"top-level": `{"model":"` + marker + `","usage":{"iterations":[{"type":"message","model":"claude-sonnet-5-5","input_tokens":5,"output_tokens":2}]}}`,
		"usage":     `{"model":"claude-sonnet-5-5","usage":{"model":"` + marker + `","iterations":[{"type":"message","model":"claude-sonnet-5-5","input_tokens":5,"output_tokens":2}]}}`,
	}
	for name, body := range replies {
		database, l, _ := newFixture(t)
		m := &Meter{Ledger: l, Routes: []Route{{Provider: "anthropic", Scheme: "http", Host: "x.test", Path: "/v1/messages"}},
			Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
		resp, err := m.RoundTrip(markedRequest(context.Background(), "http://x.test/v1/messages"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		var state string
		var settled sql.NullInt64
		var reserved int64
		if err := database.QueryRow(`SELECT state, settled_micro, reserved_micro FROM ai_spend_ledger`).Scan(&state, &settled, &reserved); err != nil {
			t.Fatal(err)
		}
		if state != "unclear" || settled.Valid || reserved <= 0 {
			t.Errorf("%s: state %q settled %v reserved %d, want unclear, no settled cost, full reserve", name, state, settled, reserved)
		}
		if strings.Contains(dumpTable(t, database, "ai_spend_ledger"), marker) {
			t.Errorf("%s: the reply's model text reached the ledger", name)
		}
	}
}
