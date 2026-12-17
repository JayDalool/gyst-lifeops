package healthcoach

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// GYST-255 (c11): the Secretary's guard stops a turn by cancelling the context
// its tool was given (secretary.WithGate). The loop reuses that context for the
// next request (anthropic.go, the call to Messages.New after the tools run), so
// a cancelled context must send nothing more. Test only; no adapter change.
func TestAnthropicToolCancelStopsNextRequest(t *testing.T) {
	a, f := newFake(t,
		jsonReply(200, message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"stop_turn","input":{}}]`)),
		jsonReply(200, message("end_turn", `[{"type":"text","text":"This must never be asked for."}]`)),
	)
	cause := errors.New("guard stopped the turn")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	tools := []Tool{{Name: "stop_turn", Description: "cancels the turn", Run: func(context.Context, json.RawMessage) (string, error) {
		cancel(cause)
		return "", cause
	}}}
	_, err := a.Respond(ctx, Request{System: "rules", History: []Message{{Role: "user", Text: "hi"}}, Tools: tools})
	if err == nil {
		t.Fatal("a cancelled turn must return an error")
	}
	f.mu.Lock()
	n := len(f.requests)
	f.mu.Unlock()
	if n != 1 {
		t.Errorf("the fake API must hold exactly 1 request, has %d", n)
	}
	if !errors.Is(context.Cause(ctx), cause) {
		t.Errorf("Cause(ctx) = %v, want the tool's cause", context.Cause(ctx))
	}
}
