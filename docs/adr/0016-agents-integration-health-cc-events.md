# ADR 0016: Integration health and Command Center events

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A13 (not `docs/tasks/A13` and not the rulebook review's a13).
**Source:** GYST agents implementation plan, version 3, section 2, A13. The plan is not in this repository.

## Context

An agent that answers from stale data misleads. `internal/secretary/fresh.go` already checks freshness (19A S2).

## Decision

- Each integration reports its last success and its expected freshness. Stale data is flagged and the agents say the data is stale instead of guessing.
- Command Center sends GYST signed, minimal events for security alerts, service outages and urgent support. Each becomes a Secretary responsibility ([ADR 0006](0006-agents-responsibilities.md)).

## Not changed, and known conflicts

**Not changed.** S2; 08A D-J7; 09 B.3, B.4 and G.1.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- 09 E, M
- docs/ARCHITECTURE.md "Audit events"

## Consequences

Duplicate events are dropped by id.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

D-059 says nothing about events, so Command Center needs its own decision or ticket there.
