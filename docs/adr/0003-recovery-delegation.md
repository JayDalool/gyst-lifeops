# ADR 0003: Temporary recovery delegation for GYST

Date: 2026-12-03 · Status: accepted by Jay in principle (2026-12-03, with amendments). Effective only when Jay merges
this PR and Command Center's ADR 0010 PR. The full text, duration, merge rule, deploy prerequisites and "Still Jay's"
list are in Command Center's `docs/adr/0010-recovery-delegation.md`; this file applies it to GYST.

## Duration
Starts when Jay merges the later of the two PRs. Ends at the earliest of: 14 days after the start, Jay accepting the
recovery completion report, or Jay revoking it. Only Jay can extend it. Then rule 13 and the Release section of
AGENTS.md apply unchanged.

## What the GYST recovery team may do (gyst-recovery-claude, gyst-recovery-codex and their seats)
- Plan, build and test ordinary GYST work on **synthetic data**: food logging, health dashboards, date handling,
  data-correctness and security fixes. Handling personal-data fields in such features does not by itself need Jay.
- Merge into `master` when required CI is green on the exact head, an independent reviewer (never the builder)
  recorded APPROVE at that head, a screen change also has a user check pass at that head, and the authorizing actor
  is recorded in the Command Center ticket and on the PR. Recheck all of it right before
  `gh pr merge N --merge --match-head-commit <sha>`.
- Deploy merged work only with the verified deploy script: `lifeops backup` first, stop unless `integrity_check ok`,
  build, start, health check, then a recorded verification. Before the first deploy under this ADR, the script, the
  backup and going back to the previous image are verified on a throwaway compose project with its own volume.
  The live database is never rolled back or overwritten by an older backup automatically.

## Plan approval
Only the matters listed under "Still Jay's" need Jay's plan approval during recovery. Every other plan,
risky or not, is approved inside the team (plan review by a fresh seat where the work is risky).

## Backups (GYST-046)
Routine scheduled backup creation is authorized once the mechanism and target are verified (nightly
`lifeops backup`, restore test into an isolated database, alert on failure). Deleting backups, restoring a database
and pruning or retention stay Jay's. Jay configures the encryption key himself.

## Still Jay's in GYST
- Direct access to or changes of Jay's real personal and health records (the QA-copy exception in AGENTS.md still
  needs Jay asking in the session).
- Authentication and authorization boundaries; AI provenance semantics; live-data migrations; secrets; destructive
  operations; restoring a database; deleting or pruning backups; personal-agent consequential actions.
- AG-01 to AG-06 (GYST-199 to GYST-204) are deferred until recovery ends.
- Branch protection, repository settings, AGENTS.md, CLAUDE.md, CI configuration and this ADR.

## Suspended while in effect
- AGENTS.md rule 13 "Agents never merge into `master`", for merges under the rule above.
- AGENTS.md Release section "deploys stay Jay's", for deploys under the rule above.
- "Jay merges" in the Shared tools flow line, in the same way.

## Note
Rule 13 says branch protection isn't available on the current plan. As of 2026-12-03 the repository is public, and
GitHub offers branch protection on public repositories on the free plan. Turning it on is Jay's (repository
settings).
