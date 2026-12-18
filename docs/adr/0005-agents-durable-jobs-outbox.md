# ADR 0005: Durable jobs and safe side effects in SQLite

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A2 (not `docs/tasks/A2` and not the rulebook review's a2).
**Source:** GYST agents implementation plan, version 3, section 2, A2. The plan is not in this repository.

## Context

Work that sends, posts or calls must survive a restart and never happen twice.

## Decision

- A jobs table holds state, run time, lease, attempts, idempotency key and last error. One leased worker; an expired lease re-queues the job on restart.
- External side effects (send, call, post) go through an outbox: the intent is written first with its idempotency key, the provider call carries the key where the provider supports it, and the result is recorded after.
- Incoming webhooks are deduplicated by the provider's event id.
- An ambiguous result (a timeout, or a 5xx after the send) is marked "unknown" and reconciled by asking the provider before any retry. An effect that cannot be made idempotent, such as a call or an email, is never retried blind.
- No Redis, message broker or new service.

## Not changed, and known conflicts

**Not changed.** 09 B.10, 09 B.3 and 09 F.2. N6 (notification tables; prayer push unchanged).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- ADR 0002 point 5
- C18, C19
- M22

## Consequences

- An additive migration.
- Restart and duplicate tests.
- A job list for the owner.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

None.
