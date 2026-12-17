# ADR 0015: The Secretary acts on GYST through services

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A12 (not `docs/tasks/A12` and not the rulebook review's a12).
**Source:** GYST agents implementation plan, version 3, section 2, A12. The plan is not in this repository.

## Context

GYST's rules (recurrence, XP, project state) live in its application services. A direct write would skip them.

## Decision

- The Secretary manages tasks, projects, roadmaps, reminders, priorities and routines only through GYST's application services (the transactional use cases, PR #229, Issue #84), never by writing SQL.
- Each operation is in the action catalogue ([ADR 0007](0007-agents-action-authorization.md)). Creating or editing tasks, reminders and priorities is automatic under rules. Deleting, archiving, or changing projects and roadmaps needs approval.
- Every change is audited with the agent's identity ([ADR 0004](0004-agents-one-engine-two-identities.md)) and can be undone where S23 says so.

## Not changed, and known conflicts

**Not changed.** S10 (a new project is always a proposal); S25 (roadmaps); the part of S23 that lists what stays with the owner; 05A and 08A as source of truth.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- D6, S23
- 13B DD-27

## Consequences

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

The level for routines. A12 lists routines as managed but gives them no level.
