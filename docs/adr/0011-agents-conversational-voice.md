# ADR 0011: Conversational voice

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A8 (not `docs/tasks/A8` and not the rulebook review's a8).
**Source:** GYST agents implementation plan, version 3, section 2, A8, and Command Center decision D-059 for "voice never approves". The plan is not in this repository.

## Context

An unanswered urgent item may justify a telephone call.

## Decision

- Two-way calls through a telephone provider (Twilio ConversationRelay), to the owner's own number only, set in GYST and never in the repository.
- Voice can acknowledge, snooze, ask for a reschedule and read status. Voice never approves; no consequential action by voice (D-059).
- A limit on time and cost for each call. Transcripts are kept 90 days.

## Not changed, and known conflicts

**Not changed.** S37 (what is said aloud); S16; D3 and S19 for in-app voice, which stays on the phone.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- D9, S21
- S20
- 09 E, F.1, G.1
- 10A D-S1

## Consequences

Nothing is exposed by this ADR.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

- The public webhook stays open until the security review in its own ticket.
- Call length.
- "Done" by voice.
- The telephone company is a new outside receiver of personal text; D2 and S3 decide only the AI provider.
