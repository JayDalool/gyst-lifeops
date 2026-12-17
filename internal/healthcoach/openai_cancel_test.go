package healthcoach

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// GYST-255 (c11, point 3): the same for the OpenAI loop. The reply holds two
// function calls; the first tool cancels the context, the loop still runs the
// second call (it only reads the context), and then the post for the next step
// is built with the cancelled context, so no second request goes out.
func TestOpenAIToolCancelStopsNextRequest(t *testing.T) {
	o, f := newOAIFake(t,
		jsonReply(200, oaiCalls(oaiCall("c1", "stop_turn", "{}"), oaiCall("c2", "later", "{}"))),
		jsonReply(200, oaiMsg),
	)
	cause := errors.New("guard stopped the turn")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	tools := []Tool{
		{Name: "stop_turn", Description: "cancels the turn", Run: func(context.Context, json.RawMessage) (string, error) {
			cancel(cause)
			return "", cause
		}},
		{Name: "later", Description: "runs after", Run: func(context.Context, json.RawMessage) (string, error) { return "{}", nil }},
	}
	req := oaiReq()
	req.Tools = tools
	if _, err := o.Respond(ctx, req); err == nil {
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
