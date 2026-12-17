# ADR 0010: Channels

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A7 (not `docs/tasks/A7` and not the rulebook review's a7).
**Source:** GYST agents implementation plan, version 3, section 2, A7, and Command Center decision D-059. The plan is not in this repository.

## Context

19A N1 and N5 allow Web Push only, with Slack or email as a fallback. The owner wants a second place to answer.

## Decision

- GYST Web Push plus a small Slack app. No Telegram.
- Each nudge has one id. The first answer from either channel wins, and the other copy shows it.
- Slack takes low-risk answers only: acknowledge, snooze, request. It never approves (D-059). Approvals happen only in GYST.
- The Command Center decision D-024 exception for replying to a Slack direct message does not apply to the GYST Slack app (D-059).
- This replaces N1 and N5. Carried over: N1's Home Screen and desktop push (N9), and N5 for email.

## Not changed, and known conflicts

**Not changed.** N4 as worded; the closing words of N9 follow N5; N10 and N12; 05A C1 (nudges are shown in Attention).

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- S18, S35
- 05A D5
- 09 E, F.1, G.1

## Consequences

A Slack app and its signing secret are needed, held as [ADR 0008](0008-agents-credential-isolation.md) says.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

- Slack is a new outside receiver of personal text; D2 and S3 decide only the AI provider.
- What text a Slack nudge may carry.
- How answers reach GYST.
