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
// or expired row), the existing sign-in upkeep, and the existing Hevy refresh.
// Widened by GYST-269: a question that proposes a task or project also inserts
// pending approval_requests rows and approval.propose or approval.refuse audit
// rows, and never updates or deletes an existing approval row. It never writes a
// task, a project, a health record or any other personal data: those are written
// only by approvals.Confirm, when Jay taps Confirm on the card (ADR 0007).
//
// Order per question (turn.go Ask): validate every dependency; switch, key,
// single flight, rate limits; the last 8 stored messages; CheckText; CheckRequest;
// WithGate over this call's own Catalogue.Tools(); only then the question row and
// the provider call. A refusal stores nothing and sends nothing.
package assistant
