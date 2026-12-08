# ADR 0006: Responsibilities, acknowledgement and resolution

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A3 (not `docs/tasks/A3` and not the rulebook review's a3).
**Source:** GYST agents implementation plan, version 3, section 2, A3. The plan is not in this repository.

## Context

An agent has to own an item until it is finished.

## Decision

- A commitment records the owning agent, what, when due, the source, a dedup key (source plus normalised hash) and a follow-up schedule.
- Acknowledging and resolving are separate. Acknowledging stops the current escalation only; the item stays open with its next follow-up scheduled until it is resolved (done, cancelled or delegated).
- States: open, acknowledged, resolved, plus snoozed and escalated. A commitment survives a restart and is never sent twice.
- With [ADR 0014](0014-agents-quiet-hours.md) it replaces S14 in part, for both agents: "She speaks only when asked" no longer stands. Nothing unprompted until the owner sets a daily limit (the owner, 2026-11-30). The channels are in [ADR 0010](0010-agents-channels.md).

## Not changed, and known conflicts

**Not changed.** S14's daily brief and its one email stand. 05A C1 (one Attention model: a commitment is the underlying record, and Attention is the view of it, with no second inbox).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- S18, S35
- 05A D5

## Consequences

- An additive migration.
- Tests for dedup, restart and acknowledged-but-open items.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

- The daily limit on unprompted messages.
- The escalation timings.
