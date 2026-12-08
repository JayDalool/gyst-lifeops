# ADR 0007: Explicit action authorization

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A4 (not `docs/tasks/A4` and not the rulebook review's a4).
**Source:** GYST agents implementation plan, version 3, section 2, A4, and Command Center decision D-059. The plan is not in this repository.

## Context

Agents will act on the owner's money, time and data. What each may do has to be written down and checked in code.

## Decision

- An action catalogue gives every action one of four levels per agent: automatic; automatic under written rules; needs approval; forbidden. Every action passes one policy check.
- Consequential actions (payments, bookings, important replies, anything irreversible) need the owner's approval inside authenticated GYST only.
- An approval is single-use, bound to the hash of the exact action, issued only by a signed-in GYST session, and expires.
- Slack and voice never approve (D-059).

## Not changed, and known conflicts

**Not changed.** The part of S23, M22 and C22 that asks for a password or passkey check as well as the tap; 10A D-S5; S11 (what a turn that read outside text may propose); D10 (one proposal system: approvals are part of it); S10; S36 (the off switch). M14 and M22 (the Secretary never sends).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- D6, S23
- 13B DD-27
- S34
- 09 C
- 10A D-S1
- M14, M22, for the level of any action that sends

## Consequences

Deny-by-default tests: no token, used token, expired token, changed target, other agent's token.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

Which action gets which level. The catalogue is written and approved in its own ticket.
