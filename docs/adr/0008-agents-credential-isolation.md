# ADR 0008: Credential isolation

**Status:** Decision approved by the owner on 2026-11-25 (Command Center decision D-059). This text follows version 3 of the plan and counts as accepted when the owner merges the pull request that adds it.
**Plan ID:** GYST agents A5 (not `docs/tasks/A5` and not the rulebook review's a5).
**Source:** GYST agents implementation plan, version 3, section 2, A5. The plan is not in this repository.

## Context

The agents need outside services. A model that is manipulated must not reach a credential.

## Decision

- Integration tokens (mail, calendar, Slack, telephone, AI) are encrypted at rest with the existing AES-GCM pattern (`internal/services/ai_settings.go`), with the least scopes; mail starts read-only.
- Tools have fixed destinations. Models never see tokens, keys or passwords.
- A redaction test scans prompts and logs.

## Not changed, and known conflicts

**Not changed.** ADR 0002 points 3 and 4 (the AI tool layer holds no provider token; access tokens stay in memory); 19A section 3 Secrets layout (for OAuth clients, amended by [ADR 0017](0017-integrations-foundation.md), pending: client secrets are sealed `oauth_client` rows under the credential store's rules (`internal/sealbox`, own key file, beside `integration_credentials`), client ids plain with the connection, not the environment); M11, M16, M18, C2, C3.

**Known conflicts.** Until the owner rules on each of these rows, the stricter rule holds, or neither is built (the owner, 2026-11-30); each ticket names the rows it needs ruled on.

- 09 D.1
- docs/ARCHITECTURE.md "Deployment" and "External work references"
- M1, M2, M3, M20

## Consequences

Which secrets may be stored is settled in its own ticket.

Nothing here is built by this ADR. Each part is its own ticket, with its own plan review.

## Open

None.
