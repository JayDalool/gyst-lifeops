package healthcoach

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

var errTestHit = errors.New("test content hit")

// GYST-256: a failing content check stops the loop before the reply is sent back
// or any tool runs: exactly one request.
func TestContentCheckBeforeReuse(t *testing.T) {
	a, f := newFake(t,
		jsonReply(200, message("tool_use", `[{"type":"text","text":"HIT here"},{"type":"tool_use","id":"tu_1","name":"get_today","input":{}}]`)),
		jsonReply(200, message("end_turn", `[{"type":"text","text":"never"}]`)),
	)
	a.WithContentCheck(func(s string) error {
		if strings.Contains(s, "HIT") {
			return errTestHit
		}
		return nil
	})
	ran := false
	tools := []Tool{{Name: "get_today", Description: "d", Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "{}", nil }}}
	_, err := a.Respond(context.Background(), Request{System: "s", History: []Message{{Role: "user", Text: "q"}}, Tools: tools})
	if !errors.Is(err, errTestHit) {
		t.Fatalf("err = %v, want the check's error", err)
	}
	if len(f.requests) != 1 || ran {
		t.Fatalf("requests %d, tool ran %v; want 1 and false", len(f.requests), ran)
	}
}

// Finding 2: the check runs on the decoded strings of what is replayed, not on
// raw JSON, and on blocks the earlier checks skipped. A newline the model wrote
// in a tool input is a backslash-n in the raw bytes, so a raw check cannot see a
// value that spans lines; a thinking block is replayed but was never checked.
func TestContentCheckSeesDecodedAndOtherReplayedFields(t *testing.T) {
	for name, content := range map[string]string{
		"decoded tool input": `[{"type":"tool_use","id":"tu_1","name":"get_today","input":{"note":"line one\nHIT two"}}]`,
		"thinking block":     `[{"type":"thinking","thinking":"HIT inside","signature":"sig"},{"type":"tool_use","id":"tu_1","name":"get_today","input":{}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			a, f := newFake(t,
				jsonReply(200, message("tool_use", content)),
				jsonReply(200, message("end_turn", `[{"type":"text","text":"never"}]`)),
			)
			a.WithContentCheck(func(s string) error {
				if strings.Contains(s, "one\nHIT") || s == "HIT inside" {
					return errTestHit
				}
				return nil
			})
			ran := false
			tools := []Tool{{Name: "get_today", Description: "d", Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "{}", nil }}}
			_, err := a.Respond(context.Background(), Request{System: "s", History: []Message{{Role: "user", Text: "q"}}, Tools: tools})
			if !errors.Is(err, errTestHit) {
				t.Fatalf("err = %v, want the check's error", err)
			}
			if len(f.requests) != 1 || ran {
				t.Fatalf("requests %d, tool ran %v; want 1 and false", len(f.requests), ran)
			}
		})
	}
}

// The joined reply is checked too: each block alone passes.
func TestContentCheckSeesJoinedReply(t *testing.T) {
	a, _ := newFake(t, jsonReply(200, message("end_turn", `[{"type":"text","text":"half one "},{"type":"text","text":"half two"}]`)))
	a.WithContentCheck(func(s string) error {
		if strings.Contains(s, "one \n\nhalf") {
			return errTestHit
		}
		return nil
	})
	if _, err := a.Respond(context.Background(), coachRequest()); !errors.Is(err, errTestHit) {
		t.Fatalf("err = %v", err)
	}
}

// The send boundary runs before every request, and a refusal sends nothing.
func TestSendBoundaryStopsTheNextRequest(t *testing.T) {
	a, f := newFake(t,
		jsonReply(200, message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"get_today","input":{}}]`)),
		jsonReply(200, message("end_turn", `[{"type":"text","text":"never"}]`)),
	)
	entered, released := 0, 0
	a.WithSendBoundary(func(context.Context) (func(), error) {
		entered++
		if entered == 2 {
			return nil, errTestHit
		}
		return func() { released++ }, nil
	})
	tools := []Tool{{Name: "get_today", Description: "d", Run: func(context.Context, json.RawMessage) (string, error) { return "{}", nil }}}
	if _, err := a.Respond(context.Background(), Request{System: "s", History: []Message{{Role: "user", Text: "q"}}, Tools: tools}); err == nil {
		t.Fatal("want an error from the refused second step")
	}
	if len(f.requests) != 1 || entered != 2 || released != 1 {
		t.Fatalf("requests %d entered %d released %d; want 1, 2, 1", len(f.requests), entered, released)
	}
}

// R4: a Secretary request carries no fallback and no beta header; the Coach's
// keeps both, byte for byte as before.
func TestSecretaryOptionsDropFallbackAndBeta(t *testing.T) {
	sec, sf := newFake(t, jsonReply(200, message("end_turn", `[{"type":"text","text":"ok"}]`)))
	sec.WithoutFallback()
	if _, err := sec.Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	if _, has := sf.requests[0]["fallbacks"]; has || sf.headers[0].Get("anthropic-beta") != "" {
		t.Fatalf("secretary request has fallbacks %v beta %q", sf.requests[0]["fallbacks"], sf.headers[0].Get("anthropic-beta"))
	}
	coach, cf := newFake(t, jsonReply(200, message("end_turn", `[{"type":"text","text":"ok"}]`)))
	if _, err := coach.Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	if _, has := cf.requests[0]["fallbacks"]; !has || cf.headers[0].Get("anthropic-beta") == "" {
		t.Fatal("the Coach request lost its fallback or beta")
	}
	if coach.SecretaryReady() {
		t.Fatal("a Coach provider must not look Secretary-ready")
	}
}
