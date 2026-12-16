// Package assistant is the Secretary's chat turn (GYST-256, Issue #349): the one
// guarded path from a typed question to the AI provider and back to a saved reply.
//
// It sits above secretary (the tools, the guard) and services, and below
// handlers. It imports no net/http: the provider is built in handlers and reaches
// the network only through the spend meter.
//
// What a question may change (criterion c11): the chat (assistant_turns), one
// ai_spend_ledger row per AI request, the meter's existing expiry of stale
// reservations (and the effective_at stamp its breaker sets on an earlier unclear
// or expired row), the existing sign-in upkeep, and the existing Hevy refresh. It
// never writes a task, a project, a health record or any other personal data.
// No tool here proposes or performs an action.
//
// Order per question (turn.go Ask): validate every dependency; switch, key,
// single flight, rate limits; the last 8 stored messages; CheckText; CheckRequest;
// WithGate over this call's own Catalogue.Tools(); only then the question row and
// the provider call. A refusal stores nothing and sends nothing.
package assistant
