# ADR 0014: Quiet hours with exceptions

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A11 (not `docs/tasks/A11` and not the rulebook review's a11).
**Source:** GYST agents implementation plan, version 3, section 2, A11. The plan is not in this repository.

## Context

Agents that may speak first need times when routine messages wait, and a short list of things that cannot.

## Decision

- Quiet hours, as the owner set them (kept out of this repository), hold routine messages. The hours are a setting in GYST.
- They never block four kinds of message, each exactly as the private plan defines it, never wider: one Coach exception; security threats; urgent appointments; critical incidents from Command Center.
- With [ADR 0006](0006-agents-responsibilities.md) this replaces S14 in part, for both agents. Nothing unprompted until the owner sets a daily limit (the owner, 2026-11-30).

## Not changed, and known conflicts

**Not changed.** The daily brief and its email (S14, N8, N10); prayer push (N6) and event reminders (N2); S36 (the off switch stops everything).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- N3

## Consequences

- One test per exception.
- No routine message inside quiet hours.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

The daily limit on unprompted messages.
