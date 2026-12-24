# ADR 0009: Prompt-injection defence

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it. Amended 2026-12-22 by the owner's standing authorization for mail headers (GYST-323), pending merge.
**Plan ID:** GYST agents A6 (not `docs/tasks/A6` and not the rulebook review's a6).
**Source:** GYST agents implementation plan, version 3, section 2, A6. The plan is not in this repository.

## Context

Mail, receipts and web pages are written by other people and can carry instructions. `internal/secretary/envelope.go` already marks such text as untrusted.

## Decision

- Email, receipts and web text are untrusted. A tool-less extractor (Haiku) turns them into typed fields inside the existing envelope.
- The acting agent sees the fields, not the raw text.
- Anything an email asks for is at most "needs approval".
- An injection test set runs in CI.
- Mail headers (sender, subject, received time, read state) are typed fields already. Under the owner's standing authorization (ADR 0017 section 9) list_mail returns them as untrusted Envelopes without the extractor, only for his question about email while the mail switch is on. A turn that read them is tainted (S11). Bodies still reach the model only through the extractor, which is not built.
- This replaces S4 for the reading path only: the answering agent no longer reads bodies itself. Background triage of mail stays open (see Open).

## Not changed, and known conflicts

**Not changed.** The rest of S4 stands as 19A words it: at most 3 bodies per turn, the daily brief job, S16, and no other background AI triage until the owner rules. S11, which is stricter than "at most needs approval", stays whole. M1 (read-only at the provider). S4 limits on bodies stand; headers are not bodies.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- S3, S24, S26, S27
- M10, M23

## Consequences

The extractor and its injection test set are their own ticket.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

Background triage of mail.
