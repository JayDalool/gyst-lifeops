//go:build devscripted

// Package devscripted is the dev-only scripted Secretary (GYST-339). It exists
// only in a binary built with -tags devscripted; the production build has no
// file of this package (guard test). The transport answers in process, so the
// real Anthropic adapter, spend meter, content check, send boundary and the
// Confirm and taint gates all run exactly as in production, with no model and
// no network.
package devscripted

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"lifeops-tracker/internal/spendmeter"
)

// ErrRefused is every refusal. It carries no request content.
var ErrRefused = errors.New("devscripted: this request is not one the scripted provider answers")

// maxBody bounds the request read; real Secretary requests are far smaller.
const maxBody = 8 << 20

// Transport is the in-process scripted provider. It never dials, never uses
// the default client or transport, and writes no log line: a request body
// holds the user's question and tool results, which must stay in process.
type Transport struct{ seq atomic.Int64 }

// New returns the scripted transport.
func New() *Transport { return &Transport{} }

// allowed accepts exactly the Anthropic Messages shapes the meter itself
// recognises, read from its route list so no provider host is named here.
func allowed(req *http.Request) bool {
	u := req.URL
	if req.Method != http.MethodPost || u == nil || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.ForceQuery {
		return false
	}
	if req.Host != "" && req.Host != u.Host {
		return false
	}
	for _, r := range spendmeter.DefaultRoutes() {
		if r.Provider == "anthropic" && u.Scheme == r.Scheme && u.Host == r.Host && u.Path == r.Path && u.RawQuery == r.Query {
			return true
		}
	}
	return false
}

// RoundTrip answers a Messages request from the fixed script.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if !allowed(req) || req.Body == nil {
		return nil, ErrRefused
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, ErrRefused
	}
	var in request
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, ErrRefused
	}
	out := t.answer(in)
	body, err := json.Marshal(out)
	if err != nil {
		return nil, ErrRefused
	}
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// RefuseAll is the transport the shared meter gets in a scripted build: every
// AI send that is not the Secretary's (the Coach, a meal photo) fails here, in
// process, so no health data can leave while the switch is on (plan review,
// condition 2).
func RefuseAll() http.RoundTripper { return refuseAll{} }

type refuseAll struct{}

func (refuseAll) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	return nil, ErrRefused
}

// request is the part of the Messages request the script reads.
type request struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	Tools    []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// blocks decodes a message's content, which is a string or a list of blocks.
func (m message) blocks() []block {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return []block{{Type: "text", Text: s}}
	}
	var bs []block
	_ = json.Unmarshal(m.Content, &bs)
	return bs
}

func (b block) resultText() string {
	var s string
	if json.Unmarshal(b.Content, &s) == nil {
		return s
	}
	var parts []block
	if json.Unmarshal(b.Content, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		texts = append(texts, p.Text)
	}
	return strings.Join(texts, "")
}

type reply struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Model      string         `json:"model"`
	StopReason string         `json:"stop_reason"`
	Content    []replyBlock   `json:"content"`
	Usage      map[string]int `json:"usage"`
}

type replyBlock struct {
	Type  string         `json:"type"`
	Text  string         `json:"text,omitempty"`
	ID    string         `json:"id,omitempty"`
	Name  string         `json:"name,omitempty"`
	Input map[string]any `json:"input,omitempty"`
}

func (t *Transport) answer(in request) reply {
	n := t.seq.Add(1)
	offered := map[string]bool{}
	for _, tl := range in.Tools {
		offered[tl.Name] = true
	}
	step := decide(in.Messages, offered)
	r := reply{
		ID: "msg_devscripted_" + itoa(n), Type: "message", Role: "assistant", Model: in.Model,
		Usage: map[string]int{"input_tokens": 1, "output_tokens": 1},
	}
	if step.tool != "" {
		r.StopReason = "tool_use"
		r.Content = []replyBlock{{Type: "tool_use", ID: "toolu_devscripted_" + itoa(n), Name: step.tool, Input: step.input}}
		return r
	}
	r.StopReason = "end_turn"
	r.Content = []replyBlock{{Type: "text", Text: step.text}}
	return r
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
