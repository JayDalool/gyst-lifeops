# ADR 0013: Secretary to CTO messages

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A10 (not `docs/tasks/A10` and not the rulebook review's a10).
**Source:** GYST agents implementation plan, version 3, section 2, A10, and Command Center decision D-059. The plan is not in this repository.

## Context

The Secretary will notice needs that belong to development work in Command Center.

## Decision

- The owner registers `agent:secretary` only. It may post messages to the CTO conversation and do nothing else there.
- The Coach has no Command Center access until the owner decides otherwise.
- Messages are untrusted requests, never the owner's words, approval, answer, consent or dispatch (D-059). The CTO routes them to the project lead as tickets.
- A message carries the minimum: no mail bodies, no health data.

## Not changed, and known conflicts

**Not changed.** 08A D-J4 and D-J5. This ADR changes no Command Center gate and no rule in AGENTS.md.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- D11

## Consequences

Nothing is registered by this ADR.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

None.
