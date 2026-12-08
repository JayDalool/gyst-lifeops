# ADR 0012: Model routing and budgets enforced before the call

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A9 (not `docs/tasks/A9` and not the rulebook review's a9).
**Source:** GYST agents implementation plan, version 3, section 2, A9, and Command Center decision D-059. The plan is not in this repository.

## Context

AI use needs a limit that holds before the money is spent.

## Decision

- Default Sonnet; Haiku for sorting and extraction; Opus only for the weekly report or when the owner asks for deeper thought.
- Every AI request reserves its worst-case cost before it is sent, in one SQLite transaction that counts settled spend plus all open reservations. If the reservation would cross a line, the request is refused.
- The reservation is settled to real use afterwards; an unsettled one expires to its worst case.
- The limits are those in D-059: a warning, a target above which non-urgent AI is refused, a cap above which all AI is refused, and a separate telephone limit. GYST enforces them. The amounts stay in D-059.
- Essential rule-based alerts never depend on AI; they fall back to fixed templates.

## Not changed, and known conflicts

**Not changed.** S36; S33 (the local fallback); D7 (provider and call style).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- S22
- S34
- D8

## Consequences

- A usage ledger and a concurrency test.
- A change of the default model is its own ticket.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

None.
