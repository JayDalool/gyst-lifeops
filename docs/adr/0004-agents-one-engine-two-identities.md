# ADR 0004: One agent engine, two identities

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A1 (not `docs/tasks/A1` and not the rulebook review's a1).
**Source:** GYST agents implementation plan, version 3, sections 1 and 2, A1. The plan is not in this repository.

## Context

19A S28 made the Secretary and the Coach one assistant. The owner wants two assistants with separate duties, without two systems.

## Decision

- One engine: the same jobs, model router, tools and audit for both agents.
- A registry in GYST's SQLite holds for each agent: id, name, persona, objectives, permission set, memory namespace, responsibilities and model policy.
- The agent's identity is attached to every job, tool call, message and audit row.
- This replaces S28, its still-open point included: how the existing Coach screen is shown next to the Secretary stays open (see Open).

## Not changed, and known conflicts

**Not changed.** Carried over from S28: the model is not trained on the owner; GYST sends what is needed each time, with About me (S29); everyday coaching runs on Sonnet (S22); the Secretary reads his history through GYST lookups.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- S3, S24, S29
- 13B DD-27
- 09 M
- docs/ARCHITECTURE.md "Audit events"

## Consequences

- An additive migration will be needed later.
- Tests that one agent cannot use the other's tools.
- The audit store needs a way to name the agent.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

How the existing Coach screen is shown next to the Secretary.
