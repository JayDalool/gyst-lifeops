# ADR 0017: Integrations foundation (OAuth clients, callbacks, refresh, audit, revoke, sends, preview)

**Status:** Draft, revised 2026-12-20, for technical review. Counts as accepted when the owner merges the pull request that adds it. Supersedes ADR 0008 for OAuth clients only (see "Recorded decisions").
**Base:** checked against master `fcb6f03` (2026-12-20). Every file, type, route, table and audit name below was found with grep on that commit; a name this ADR adds is marked **new**. A plan built on this ADR names its own base commit and checks it against master before building.
**Source:** CTO directive of 2026-12-19 (lane B of the Secretary sign-in push), Command Center ticket GYST-277, GitHub Issue #375; re-based on 2026-12-20 because the first draft predated GYST-201 on master. Builds on [ADR 0002](0002-secretary-reads-synced-store.md), [ADR 0007](0007-agents-action-authorization.md), [ADR 0008](0008-agents-credential-isolation.md), [ADR 0015](0015-agents-secretary-acts-through-services.md), [ADR 0016](0016-agents-integration-health-cc-events.md) and the secrets layout in [`19A`](../audit/vnext/19A_CONNECTED_DATA_DECISIONS.md) §3.

Every host, address and value below is a placeholder. `<tailnet-host>` is the
value of `GYST_TLS_HOSTNAME` on the server; it is never written into the
repository.

## Context

The owner wants to sign in to Google (Calendar, Gmail) and Zoho Mail and try
the Secretary on a preview. Three lanes build on one base: Google read
(lane C), Zoho draft and send (lane D) and the confirm card (GYST-269, merged).

What exists on master at `fcb6f03` (GYST-201, GYST-200 and GYST-269 merged):

- **Credential store (GYST-201 K1):** `internal/sealbox` (AES-256-GCM,
  `Secret` that prints `[redacted]`, `Binding.AAD`, key-file helpers);
  `internal/services/credentials.go` (`CredentialStore`: `Store`, `Open`,
  `CommitRefresh`, `Rotate`, `Remove`, `Sweep`; kinds `oauth_refresh` and
  `ai_key`); `internal/services/credentials_keys.go` (one key file per
  credential, `data/credentials/<integration>.<key_id>.key`, matched by exact
  name); `internal/repository/integration_credentials.go`; migration
  `migrations/20261219100000_integration_credentials.sql` (tables
  `integration_gates` and `integration_credentials`, kind CHECK
  `IN ('oauth_refresh', 'ai_key')`, triggers; a gate revoke clears every active
  row of that integration in the same statement).
- **Gates, markers, revoke (K2):** `internal/services/integrations.go`
  (`Integrations`: `Allowed`, `Revoked`, `Track`, `Revoke`/`RevokeAs`,
  `TurnOn`/`TurnOnAs`, `RetryPending`, `States`, `CancelRunning`; marker
  `data/credentials/<integration>.revoked`; `RevokeResult.ProviderTold` is
  always false).
- **Scoped transport (K2):** `internal/services/scoped_transport.go`
  (`Profile{Integration, Ops}`, `Operation`, `HeaderPlace`, `Validate` with
  `sendScopeWords` checked on path and query, `NewScopedClient`, no redirects).
  The profile registry is `internal/services/integration_profiles.go`
  (`GatedIntegrations`, `HevyProfile`). A `Profile` has no OAuth scope field.
- **Settings card (K3):** `internal/handlers/integrations_page.go`, card
  `id="integrations"` in `web/templates/settings.html`, routes
  `POST /settings/integrations/revoke` and `POST /settings/integrations/on`
  (password on the request; Turn on refused on public ingress and while a key
  file is left), redirects to `/settings?integrations=<flag>#integrations`.
- **Jobs (GYST-200, K4):** `internal/services/jobs_engine.go` (a job kind names
  its `Integration`; `EndJobsOfIntegration` runs after a revoke;
  `ProviderWrite` and `Approval` kinds are refused), `GET /settings/jobs`
  (`internal/handlers/jobs_page.go`), migration `20261221100000_jobs.sql`.
- **Approvals (GYST-269):** `internal/approvals` (`Action` with `StepUp()`,
  `Service.Register`, `Propose`, `Confirm`, `Dismiss`, `Cards`; `ErrStepUp`
  for any level above `StepUpNone`); migration
  `20261220100000_approval_requests.sql` (`idem_key` UNIQUE, statuses
  `pending, applying, applied, failed, dismissed, refused`; **no `held`**).
- **AI key** moved into the store (`internal/services/ai_key_move.go`, K5).
- **Audit** (`internal/services/audit.go`, `auditActions`): `credential.created`,
  `credential.rotated`, `credential.revoked`, `credential.denied`;
  `approval.propose`, `approval.confirm`, `approval.dismiss`, `approval.refuse`.
- **Reveal guard:** `internal/guard/secret_guard_test.go` allows
  `Secret.Reveal` only in `sealbox.go`, `credentials.go`,
  `scoped_transport.go` and `ai_key_move.go` (one call).
- Unchanged: secrets from `NAME` or `NAME_FILE` (`internal/config/config.go`);
  ingress by Host (`classifyIngress`, `internal/handlers/client_ingress.go`);
  session cookie `gyst_session`, `SameSite=Lax` (`internal/handlers/auth.go`,
  `middleware.go`), so it reaches a top-level GET back from a provider; request
  log records `routeLabel` only (`internal/handlers/requestlog.go`).

Still missing: no OAuth code, no `golang.org/x/oauth2` in `go.mod` (19A M11
approves it), no `data/sync.db`, no Google or Zoho integration name outside a
migration test, no way to hold an OAuth client secret (the kind CHECK has no
such kind, and the migration comment says a client secret "has no kind").

## Decision

### 1. Packages and boundary

- **The store is GYST-201's, as merged.** This ADR adds no second key file
  scheme, gate, marker, transport or revoke path.
- **New code goes in `internal/services`**, beside the store, because it
  reuses unexported parts (`Profile.match`, `integrationNamePattern`, the
  store's mutex and crash seams): **new** `oauth_providers.go` (the provider
  registry, section 2c), `oauth_state.go` (state records, section 3),
  `oauth_connect.go` (consent URL, callback exchange, scope check, hand-off to
  `CredentialStore.Store`), `oauth_token.go` (token endpoint calls and the
  `TokenSource` for refresh), `oauth_clients.go` (save, read, remove a client
  pair). Profiles `GoogleCalendarProfile`, `GoogleMailProfile` and
  `ZohoMailProfile` go in the existing `integration_profiles.go`.
- **Provider readers** (lanes C and D): **new** `internal/providers/google`
  and `internal/providers/zoho`, each taking an `*http.Client` the way
  `hevy.NewScoped` does. They never see a token.
- **Handlers:** **new** `internal/handlers/integrations_oauth.go` for connect,
  callback, test and client-pair save and remove (section 3). Revoke and Turn
  on stay in `integrations_page.go`.
- **Boundary.** `secretary` already imports `services` (where the store
  lives), so an import ban on `services` is not possible. The boundary is
  three tests instead:
  1. **new** AST test: non-test files of `internal/secretary`,
     `internal/assistant` and `internal/approvals` import neither
     `internal/sealbox`, `golang.org/x/oauth2`, `internal/providers/google` nor
     `internal/providers/zoho`, and name none of `CredentialStore`,
     `Integrations`, `NewScopedClient`, `ScopedTransport`, `OAuthProvider`,
     `OAuthProviders`, `OAuthStates`, `ClientPair`;
  2. the existing `TestApprovalsImportBoundary` (approvals imports only
     `repository` and `clock`) stays as is;
  3. the Reveal allowlist gains exactly one entry, `oauth_token.go`, the only
     file that puts a client secret or a refresh token into a token-endpoint
     request; a pin test like the `ai_key_move.go` one counts its calls.

  The model never sees a token, a code, a state value or a client secret.
  Provider data reaches the Secretary only as stored rows through typed
  read-only lookups (ADR 0002).

### 2. Credentials

#### 2a. From GYST-201, unchanged

- **Grants**, each its own gate (19A M18, so revoking mail never ends the
  calendar): **new** names `google_calendar`, `google_mail`, `zoho_mail`, each
  stored refresh token one `integration_credentials` row of kind
  `oauth_refresh`, `account_ref` from `NewAccountRef()` (random, never an
  address).
- Key files, associated data (`Binding`, label `gyst:credential:v1`),
  generation, `Secret`, the triggers and "rows are never deleted" as merged. A
  missing, loose or wrong key or a changed row fails closed with
  `ErrConnectAgain`.
- **Gate** = `Integrations.Allowed`: database gate `on`, no marker, no latch,
  trusted key folder; read before every request, claim and lease renewal.
- **Scoped transport:** each grant's `Profile` lists its exact operations.
  The foundation's profiles hold only the connection-test call (section 5),
  since `Validate` needs at least one; lanes C and D add theirs in their plans,
  where they are reviewed. Calendar writes are not in `GoogleCalendarProfile`
  until a calendar-write ticket adds them.
- **Rotation** at each connect (`Store` ends the old row in the same
  transaction) and by `lifeops credentials rotate <integration>`
  (`internal/app/credentials_cmd.go`). Access tokens live in memory only.

#### 2b. New: the `oauth_client` kind (client ID plain, client secret a sealed row)

- **Client gates:** **new** `google_calendar_client`, `google_mail_client`,
  `zoho_mail_client`, registered with `NewIntegrations` but not shown as their
  own Settings rows (each grant row shows its client's state). Why separate
  gates: the merged revoke trigger clears every active row of the integration
  and `RemoveKeyFilesOf` deletes every key file named for it, so a client
  secret under the grant's name would be wiped by every grant revoke. Under
  its own name, "revoke the grant" and "remove the client secret" stay
  separate with no change to 201's revoke code; key files are matched by exact
  name (`keyFileNamePattern`), never by prefix.
- **Storage: a sibling table, not a rebuild.** The kind CHECK cannot be widened
  without dropping the table, and migrations are additive with no destructive
  `DROP` (AGENTS.md rule 7, `docs/RULES.md` §2.5). So GYST-277's migration
  (**new**, timestamp after `20261221100000`, proposed
  `20261222100000_integration_clients.sql`) adds `integration_client_secrets`:
  the columns of `integration_credentials` without `kind` and `account_ref`
  (kind is always `oauth_client`, account is always `''`), `integration`
  referencing `integration_gates` with `CHECK (integration GLOB '*_client')`,
  one active row per integration, and triggers that copy the `credential_*`
  rules (insert only with gate on at its epoch, identity, final, generation,
  no delete) plus a gate-revoke trigger that clears its rows the same way.
- **One store API.** The repository routes by kind: `InsertCredential`,
  `GetActiveCredential`, `CommitSealed`, `ReplaceCredential`,
  `RevokeCredentialRow` and `GetCredentialByUID` reach the sibling table for
  `oauth_client`; `ListCredentials` returns the rows of both tables, so
  `Sweep`, `Allowed` and `lifeops credentials list` cover client secrets
  unchanged (otherwise their key files would show as orphans).
  `CredentialKindOAuthClient = "oauth_client"` joins `validKind`; the existing
  rule "`oauth_refresh` if and only if an account is set" already holds;
  `scope_profile` is `oauth.client`.
- **Client ID** is not a secret: it sits in `integration_connections`
  (section 2d) in plain text.
- **Entry:** on the Settings card, per grant: write-only fields, the GYST
  password through the login throttle, the same-origin check, refused on
  public ingress and while `GYST_AUTH_DISABLED` is on. The secret is never
  returned, rendered or logged; the card shows "Saved", the date and the last
  4 characters of the client ID. Replace = `Store` (old row ended in the same
  transaction). Remove = `CredentialStore.Remove` on the client gate; a client
  secret alone grants no access, so client gates are never revoked from the
  page.
- Migration review (`jay-dev:db`) and security review before merge. The 09 §D.1
  exception that allows this is in this pull request (folded from #379).

#### 2c. New: the provider registry

**New** `OAuthProvider` entries in `oauth_providers.go`, one per grant,
registered at start next to `GatedIntegrations` and validated there (start
stops on any failure):

| Field | Google calendar | Google mail | Zoho mail |
|---|---|---|---|
| Grant gate | `google_calendar` | `google_mail` | `zoho_mail` |
| Client gate | `google_calendar_client` | `google_mail_client` | `zoho_mail_client` |
| Callback path | `/integrations/google/callback` | same | `/integrations/zoho/callback` |
| Scopes (exact) | see "Scopes" | see "Scopes" | see "Scopes" |
| `scope_profile` | `google_calendar.v1` | `google_mail.v1` | `zoho_mail.v1` |
| PKCE S256 | required | required | if Zoho's documentation confirms it, else state alone |
| Profile | `GoogleCalendarProfile` | `GoogleMailProfile` | `ZohoMailProfile` |
| Auth and token URLs | Google's, fixed | Google's, fixed | from the region table (section 3) |

Validation: the profile passes `Profile.Validate`; scopes are non-empty and
hold no scope from a code list of send and compose scopes (Gmail send,
compose, modify and full mail; Zoho message create and all) except the one
allowed `ZohoMail.messages.CREATE` for `zoho_mail`, which cites this ADR (the
merged `sendScopeWords` check covers path and query only, so the OAuth scope
rule lives here); auth and token URLs are https with an exact host; both gates are
registered. `integrationLabels` in `integrations_page.go` gains the three grant
labels.

#### 2d. New: non-secret connection details

One table in the same migration, `integration_connections(integration,
account_ref, account_label, client_id, display_label, external_ref, api_base,
read_enabled, write_mode, last_test_at, last_test_outcome, last_sync_at,
last_error_code)`. The key is `(integration, account_ref)`. A grant row has
`account_ref ''` and holds `client_id` and `api_base`. An account row has a
random 32-hex `account_ref` and an `account_label` ("main", "second"; 2 to 12
lowercase letters, unique per integration among account rows). The row CHECKs
keep grant fields and account fields apart. `write_mode`
is `off` (default) or `ask` (Ask every time; no auto-confirm, 19A D6).
No account address, display name or probe answer is stored (rule (d), owner
ruling 2026-12-21): `display_label` stays NULL on every account row, and the
card shows only the label ("main", "second", "company") and a fixed status.
`external_ref` is `h1:` + hex HMAC-SHA256, over the integration name, a zero
byte and the identity (the trimmed, lower-cased address on Google, the account
id on Zoho), under a random 32-byte match value in
`<integration>.match` in the credential folder (0600, made once, never deleted
by a revoke or a sweep; if it is missing while a row holds an `external_ref`,
connect is refused as `match_unavailable`). The address lives in memory from
the identity read to the HMAC and is then dropped. It is a keyed HMAC, not a
plain hash, because a bare hash of an address can be guessed from a list.
`api_base` comes from the region table. Connected or not
comes from the gate and the credential row, not from this table.

Google: two accounts ("main" and "second") per Google integration, on one
Google app (one project, the same two clients). Zoho: the read scopes
`ZohoMail.messages.READ` and `ZohoMail.folders.READ` are added next to
`ZohoMail.messages.CREATE` and `ZohoMail.accounts.READ`; sends still need
approval each time.

#### 2e. Owner rulings this follows (2026-12-19, relayed by the CTO)

- **Client secrets as sealed rows in the credential store** (2b), not the
  environment.
- **One send scope:** `ZohoMail.messages.CREATE` for `zoho_mail` only, every
  send gated by the GYST-269 confirm card. Every other send scope stays
  refused.
- **Calendar write scope requested, writes still off:** `calendar.events` is
  requested now; writes stay out of the profile and behind the Off / Ask row.

#### 2f. Preview only: client pairs from an env file

The preview may take client pairs from a Jay-only env file (owner-owned, mode
`0600`, outside every git checkout, never read by agents) through
`config.secret` (`NAME` or `NAME_FILE`): `GYST_GOOGLE_CALENDAR_CLIENT_ID` /
`_SECRET`, `GYST_GOOGLE_MAIL_CLIENT_ID` / `_SECRET`, `GYST_ZOHO_CLIENT_ID` /
`_SECRET`. Config uses them only when `GYST_INSTANCE=preview`; if any of the
twelve names (six plus their `_FILE` forms) is set without it, the app refuses
to start, so production never takes a client secret from the environment. In
the preview a pair saved on the page wins. The startup summary shows only
CONFIGURED or NOT CONFIGURED. Grants are always credential rows, never in the
env file.

**Drift test exception.** `internal/config/drift_test.go` gets a named list of
these preview-only names: exempt from "forwarded in `docker-compose.yml` and
listed in `.env.example`", and asserted absent from both and read in Load only
by the preview check.

**Non-secret settings** stay in the environment: **new** `GYST_OAUTH_BASE_URL`
(section 3), `GYST_ZOHO_REGION` (default `ca`), `GYST_INSTANCE`. Only these gain
empty pass-through lines in `docker-compose.yml` and `.env.example`. A grant
with no client pair shows "Not set up" on its row, with the fields to enter it.

### 3. Connect, state and callback on the tailnet HTTPS host

- **Base URL:** `GYST_OAUTH_BASE_URL`, validated at start like the other HTTPS
  URLs in config (scheme `https`, host present, no user info, no path, port
  allowed). Connect is refused while it is unset.
- **Exact redirect URIs:** base URL + the registry's callback path, nothing
  else; never built from the request's Host or forwarded headers; registered
  verbatim at the provider, no wildcard. The URI sent at consent is stored in
  the state record and sent again, byte for byte, in the exchange. Every
  client carries both:
  - Google clients: `https://<tailnet-host>:3443/integrations/google/callback`
    and `https://<tailnet-host>:3444/integrations/google/callback`
  - Zoho client: `https://<tailnet-host>:3443/integrations/zoho/callback` and
    `https://<tailnet-host>:3444/integrations/zoho/callback`
  - `:3443` is production, `:3444` the preview.
- **Start:** **new** `POST /settings/integrations/connect` (form field
  `integration`, one of the three grants) needs a signed-in session, the
  same-origin check and the GYST password through the login throttle (19A
  secrets layout, as `integrationsPost` does). Refused on public ingress,
  while `GYST_AUTH_DISABLED` is on, while the grant's gate is not `Allowed`,
  and while the client gate holds no client secret. It creates a state record
  and answers 303 to the provider's consent page.
- **State (`oauth_state.go`, **new** `OAuthStates`):**
  - 32 random bytes, base64url, in memory only (one process; a restart means
    "try again"); the map is keyed by the SHA-256 of the state, so the raw
    value is held only by the browser;
  - **single use:** the first callback that names it removes it, whatever the
    outcome, before any other check, so a replay or a second tab always fails;
  - **session-bound:** the record holds the SHA-256 of the session token that
    started it; the callback's session must hash to the same value;
  - also bound to the grant, the provider, the redirect URI and the PKCE
    verifier; expires after 10 minutes; at most 16 records, oldest dropped.
  - **PKCE S256 required for Google** (verifier 32 random bytes, only in the
    record); for Zoho per the registry.
- **Callback:** **new** `GET /integrations/{provider}/callback`. 404 unless the
  ingress is tailnet (`classifyIngress`). Session required (the `Lax` cookie
  arrives on the top-level redirect); no same-origin check, since the provider
  is the referrer. Takes the state (single use, session hash, expiry, provider
  equal to the path segment), then re-checks both gates. A provider
  `error=access_denied` is audited `denied` and stores nothing.
- **Exchange (`oauth_token.go`):** through `golang.org/x/oauth2` (M11) with
  client authentication in the form body, and an HTTP client passed in the
  `oauth2.HTTPClient` context value whose transport allows only the registry's
  token operation (POST, exact host and path, no query) by the same
  `Profile.match` rules, reads the client gate, attaches no header, follows no
  redirect, times out after 15 s, reads at most 1 MiB and maps transport errors
  to fixed text as `internal/providers/hevy` does (a `*url.Error` prints its
  URL). The scoped transport is not used here: it attaches a bearer header,
  and a token endpoint takes none.
- **Scope check:** granted scopes must equal the registry's exactly; Google's
  granular consent can return fewer, refused as `scope_mismatch`, nothing
  stored. A present but empty `scope` is `scope_mismatch` too. A missing
  refresh or access token is `token_incomplete` (audit word
  `incomplete_answer`: the audit sanitiser redacts any detail containing
  "token"). Zoho only: a token answer with the `scope` key completely absent
  (a JSON `null` counts as absent) connects when the consent URL carried the
  registry's exact four scopes, both tokens are present and the accounts read
  returns 200 with an accountId; the audit detail is `ok scope_unreported` and
  the card says "Connected. Zoho did not list the permissions it gave." A
  passing test keeps that note; a failed test or a new connect that lists the
  scope replaces it. Any other missing `scope`, Google included, is refused as
  `scope_unreported`.
- **Store:** the refresh token goes straight into `sealbox.NewSecret` and
  `CredentialStore.Store` (kind `oauth_refresh`, new account ref, the
  registry's `scope_profile`); answer 303 to
  `/settings?integrations=connected#integrations`. Code and state are never
  logged: the request log keeps `routeLabel` only, and a test asserts it.
- **Zoho data centre:** the callback's `accounts-server` parameter must equal
  the configured region's accounts server exactly, or the exchange is refused.
  Region table (verify against Zoho's documentation before lane D merges):
  `ca` = accounts `https://accounts.zohocloud.ca`, mail API
  `https://mail.zohocloud.ca`. Zoho is asked for `access_type=offline` and
  `prompt=consent` to get a refresh token.
- **Two Google clients** (19A M18), one project: Google revokes a whole grant
  per client, so one client for both would let a mail revoke end the calendar.

### 4. Token refresh

- `oauth_token.go` gives each grant a `TokenSource` for `NewScopedClient`: it
  `Open`s the refresh token and the client secret, refreshes through the token
  client of section 3, and when the provider rotates the refresh token calls
  `CommitRefresh` (generation + 1) before the new access token is used. One
  refresh in flight per credential; the access token is cached in memory keyed
  by row uid, generation and gate epoch, and dropped by `CancelRunning`.
- `invalid_grant` is "Connect again" with no loop; an unclear answer tries the
  old token once, then "Connect again"; `ErrConnectAgain` is the one text.
- Callers get an `*http.Client` from `NewScopedClient`, never a token string.
- Network or 5xx errors: `last_error_code=provider_unreachable` in
  `integration_connections`; the next job run tries again; no tight retry.
- Provider reads run only as job kinds whose `Integration` is the grant
  (`jobs_engine.go`), plus Test; never inside an assistant turn (the c11 write
  rule, `internal/assistant/doc.go`). A revoke ends them through
  `EndJobsOfIntegration`. Freshness follows ADR 0016 and
  `internal/secretary/fresh.go`.

### 5. Connection test

**New** `POST /settings/integrations/test` (session, same-origin, at most one
per 10 s per grant) makes one read-only call and keeps no content: calendar
`GET /calendar/v3/users/me/calendarList/primary` with a minimal `fields` mask
(covered by `calendar.calendarlist.readonly`; `calendar.events` alone does not
cover it), Gmail `GET /gmail/v1/users/me/profile` with a minimal `fields` mask,
Zoho `GET /api/accounts` (the account id is read, never kept: only its HMAC is
stored, as `external_ref`).
These are the foundation's profile operations. It stores and shows one fixed
outcome (`ok`, `reconnect`, `scope_missing`, `unreachable`) with the time and
latency, and writes one audit row.

### 6. Revoke

Revoke is GYST-201's (`Integrations.RevokeAs`, route
`POST /settings/integrations/revoke`, password on the request), in its merged
order: latch set and running requests cancelled; marker file written and
synced; one transaction with the gate revoked, epoch + 1, ciphertext cleared
by the trigger and the `credential.revoked` row; every key file of the
integration deleted; `EndJobsOfIntegration`. A step that fails leaves access
off and `RetryPending` finishes it. The provider revoke is not made
(`ProviderTold` is false) **until each provider's documentation and a test show
that it ends no other grant** (19A M18). While it is off, the card says plainly
that the provider was not told and where the owner removes the access (the
provider's connected-apps page).

This ADR adds, after the key files: delete that grant's cached provider rows
in `data/sync.db` (19A M13) and clear its `display_label`. A grant revoke leaves
its client secret (own gate, 2b). Turn on again is 201's
(`POST /settings/integrations/on`). While Zoho's provider revoke is off, each
reconnect leaves the old Zoho refresh token alive at Zoho until the owner
removes it, and Zoho caps live refresh tokens per client; the card says so.

### 7. Audit

Existing names, used as merged: `credential.created` (a stored grant or
client secret, and Turn on), `credential.rotated`, `credential.revoked` (a
revoke; also a removed client secret, detail `client_removed`, written by the
handler since `Remove` writes none), `reauth.failed` (wrong password);
target `credential:<integration>`. Sends use `approval.propose`,
`approval.confirm`, `approval.dismiss`, `approval.refuse`.

**New**, added to `auditActions`: `integration.connect` (outcome of the OAuth
flow: `ok`, `ok scope_unreported`, `denied`, `scope_mismatch`,
`scope_unreported`, `incomplete_answer`, `duplicate_account`,
`match_unavailable`, `exchange_failed`, `probe_failed`, `store_failed`,
`gate_off`, `not_configured`, `state_invalid`; the two `ok` words are
`success`, `denied` is `denied`, the rest `failed`), `integration.refresh`
(status changes only), `integration.test`, `integration.permission.set` (the
Off / Ask row) and, by lane D, `zoho.mail.send`.

Detail is fixed words only: `provider=google grant=mail reason=invalid_grant`.
Never an address, display label, token, code, state, subject, event title or
message text. A test writes a made-up address such as `pat@example.com` and a
made-up title through every path and asserts that neither appears in
`audit_events` or in captured `slog` output.

### 8. Sends: approvals, confirm card and idempotency keys

Lanes C and D reuse `internal/approvals`; nothing here builds a second
proposal system.

- A send is an `approvals.Action` registered with `Service.Register`, shown
  with the confirm card (`gyst.approval-card`). The Secretary drafts; the draft
  lives in the approval payload, and only the confirmed send reaches Zoho
  (19A M9, M21). Saving drafts at Zoho is not in v1.
- `StepUp()` returns `StepUpReauth` for sends: password within the last 5
  minutes (19A M22, S23). `Confirm` refuses it today (`ErrStepUp`), so lane D
  builds the step-up check.
- Sends are not job kinds: the engine refuses `ProviderWrite` and `Approval`
  kinds. Lane D adds the apply-outside-one-transaction path that the
  `approval_requests` migration comment reserves `applying` and `failed` for.
- **Idempotency key:** the row's `idem_key` (UNIQUE). Zoho offers no
  idempotency header this ADR relies on, so GYST guarantees at most one
  provider call per key:
  1. Confirm moves `pending` to `applying` with `send_after = now + 20 s` and
     no `attempt_at` (the M22 hold; Cancel during the hold moves it to
     `dismissed`).
  2. After `send_after`, the send worker stamps `attempt_at` in a committed
     transaction (only where it is NULL), then calls Zoho once, no automatic
     retry.
  3. 2xx: `applied`, provider message id as `target_ref`. A definite refusal
     (4xx): `failed`. Timeout, 5xx or a crash after the stamp: the row stays
     `applying` with `attempt_at` set; the card says it is not known whether it
     was sent and to check Sent at the provider; nothing resends it. "Send
     again" makes a new approval (new key) and needs a new Confirm.
  4. After a restart, an `applying` row with no `attempt_at` is never sent on
     its own: GYST asks again (M22).
- **Transport (GYST-325):** the send is `POST /api/accounts/{accountId}/messages`
  on the Canadian mail host (checked against Zoho's "Send an Email" page),
  scope `ZohoMail.messages.CREATE` (already in the registry), plain text, from
  the company mailbox only (account-id HMAC check against the stored
  `external_ref`). The 2xx body and the multi-recipient separator are not
  documented by Zoho: success is 200 or 201 with a readable JSON object, and
  this version sends to exactly one recipient (no list is ever written). The row's `target_ref` stays `mail:sent`, because the call
  returns no id the engine uses.
- **Schema:** GYST-269 merged without a `held` status, so lane D adds the
  nullable columns `send_after` and `attempt_at` to `approval_requests`
  (additive `ADD COLUMN`) and keeps the hold in them.
- Lane D also builds the M22 limits (10 sends an hour, 30 a day, 5 new
  addresses a day, counted from approval rows and a keyed hash of each
  address, so no address is stored in the clear for counting).

### 9. Mail headers reach the AI under the owner's standing authorization

Owner ruling 2026-12-22 (option B, both mailboxes; standing authorization). For each connected mailbox (Zoho now, Gmail when its reader is built), GYST stores the sender, subject, received time and read state of the latest Inbox messages in data/sync.db on the GYST server (ADR 0002), and nothing else: no body, snippet, recipient, attachment or provider message id. The reader decodes only those four fields; no content endpoint is in a scoped profile. The owner's standing authorization lets the Secretary send them to the AI provider only to answer his own question about email, while the Settings mail switch is on; there is no per-question confirmation. Off reads nothing and deletes the stored headers; disconnect, reconnect, revoke and sweep purge them. A reply built from mail is never re-sent to the model. The day brief carries the unread count only. Tests pin each rule (GYST-323). Calendar titles may reach the model as untrusted text through the existing Envelope and S16 guard path (lane C). Provider caches go in `data/sync.db` per ADR 0002 and 19A C5 and M8; lane C creates it.

### 10. Preview for the owner

A separate stack beside production, for the owner to sign in and test.

- **Files** (new, in the foundation PR): `deploy/preview/compose.yml`,
  `deploy/preview/Caddyfile`, `docs/runbooks/preview.md`; changed:
  `.gitignore` (one line, `.env.preview`). Production's `docker-compose.yml`
  and `.env.example` (apart from the three non-secret names in 2f) and
  `Caddyfile` stay unchanged.
- **Compose project** `gyst-preview`: services `app` (container
  `gyst-preview-app`, built from the PR head) and `caddy` (container
  `gyst-preview-caddy`, the same `caddy:2.10.2-alpine` image as production,
  `/var/run/tailscale` mounted read-only as production does).
- **Port and network:** published only as `${GYST_TAILNET_IP}:3444:3444`. The
  Caddyfile serves `https://{$GYST_TLS_HOSTNAME}:3444` with
  `get_certificate tailscale` and proxies to `app:8080`. Own default network,
  never the external `proxy` network, so no public route. Port 3443 stays
  production's.
- **Fresh, empty database:** `/app/data` is a new named volume,
  `gyst_preview_data`; migrations create the schema. The stack never mounts
  `./data`, a backup or the QA copy. A test reads `deploy/preview/compose.yml`
  and fails if it mentions `./data`, `backups`, the `proxy` network or a port
  other than 3444.
- **Separate session cookie:** browsers scope cookies by host, not port, so a
  preview sign-in on `:3444` would replace production's `gyst_session`. So:
  - with `GYST_INSTANCE=preview` the cookie is `gyst_preview_session`
    (`sessionCookieName` in `internal/handlers/middleware.go`, a constant
    today, becomes instance-dependent; production keeps `gyst_session`);
  - the preview Caddyfile removes any `gyst_session` pair from the request's
    `Cookie` header before proxying;
  - production ignores `gyst_preview_session`.

  Tests: with `GYST_INSTANCE=preview` the cookie set at sign-in is
  `gyst_preview_session` and a request carrying only `gyst_session` is signed
  out; without it the name is `gyst_session`; a test reads
  `deploy/preview/Caddyfile` and asserts the strip rule; the user check signs
  in on `:3444` and confirms the `:3443` session still works.
- **Environment:** a Jay-only env file, mode `0600`, never read by agents,
  outside every git checkout in an owner-only directory (`0700`) named in
  `docs/runbooks/preview.md`, passed with `--env-file`. `.env.preview` is added
  to `.gitignore`, and a repo test runs `git check-ignore .env.preview`. It
  holds `GYST_INSTANCE=preview`, `GYST_TLS_HOSTNAME`, `GYST_TAILNET_IP`,
  `GYST_OAUTH_BASE_URL=https://<tailnet-host>:3444`, a preview-only
  `GYST_PASSWORD_HASH`, and optionally the client pairs (2f). Sign-in is on;
  `GYST_AUTH_DISABLED` is never set. An AI key pasted in the preview spends
  real credit.
- **Real data warning:** once the owner connects, the preview holds his own
  calendar and mail data, on his server, tailnet only.
- **Lifecycle:** agents may build, start and stop the preview. Deleting its
  containers, volume, network or image is the owner's. Ending it: revoke each
  grant in the preview, stop it, then the owner removes the volume.

## Shared pieces the lanes reuse

| Piece | Used by |
|---|---|
| GYST-201 store as merged: `sealbox`, `CredentialStore`, `integration_credentials`, gates, markers, `NewScopedClient`, revoke | Google, Zoho |
| `integration_client_secrets` and the `oauth_client` kind (2b) | Google, Zoho, the Settings card |
| `integration_connections` (2d) | Google, Zoho, the Settings card |
| Provider registry `oauth_providers.go` and the three profiles in `integration_profiles.go` | lanes C and D |
| `oauth_state.go`, `oauth_connect.go`, `oauth_token.go` | Google, Zoho |
| `internal/providers/google`, `internal/providers/zoho` readers | lanes C and D |
| Settings card `#integrations` (`integrations_page.go` + `integrations_oauth.go`) | GYST-276, on the existing card, not a second page |
| `approvals.Action`, `Service`, `idem_key`, statuses | Zoho send (lane D), later calendar writes |
| Confirm card `gyst.approval-card` | Zoho send, later calendar writes |
| Audit names of section 7 | all lanes |
| Preview stack of section 10 | the owner's test |

## Scopes

- Google calendar client (19A C2, asked at first sign-in per C17):
  `https://www.googleapis.com/auth/calendar.events` and
  `https://www.googleapis.com/auth/calendar.calendarlist.readonly`.
  Holding the write scope does not allow a write: every calendar write is an
  `approvals.Action`, gated by the card's calendar-write row (Off by default,
  or Ask every time; no auto-confirm, 19A D6), and lane C builds reads only.
- Google mail client: `https://www.googleapis.com/auth/gmail.readonly`
- Zoho: `ZohoMail.accounts.READ`, `ZohoMail.messages.CREATE`,
  `ZohoMail.messages.READ`, `ZohoMail.folders.READ`
- No `openid`, `email` or profile scope: the address is read once at connect,
  from the Gmail profile or the primary calendar-list entry, held in memory
  for the duplicate check and never stored (section 2d, rule (d)).

## Why

ADR 0002, the 19A secrets layout and GYST-201's merged store already fix where
secrets live, who holds tokens and how revoke survives a restore; this ADR
fills in only what they leave open (the client-secret kind, OAuth state and
callback, provider registry, refresh source, connection test, non-secret
details, audit names, sends, preview) with the fewest new parts: one library
already approved, two additive tables, no new service.

Rejected:

- **Rebuilding `integration_credentials` to widen its kind CHECK:** drops a
  table; migrations are additive (AGENTS.md rule 7).
- **Client secret under the grant's gate name:** every grant revoke would wipe
  it (revoke trigger, `RemoveKeyFilesOf`).
- **Token exchange through the scoped transport:** it attaches a bearer
  header; a token endpoint takes none.
- **An import ban on `services` for the Secretary:** `secretary` already
  imports `services`; the AST name test and the Reveal allowlist hold the line.
- **Refresh tokens or production client secrets in environment variables:**
  GYST must write rotated tokens, and the owner asked for the credential store.
- **A second credential store beside GYST-201's:** two sets of rules for one
  job.
- **OAuth state in a table:** a migration for a 10-minute value in a
  single-process app.
- **Redirect built from the request Host:** host-header injection could send
  codes elsewhere.
- **Callback on the public Cloudflare host:** widens the public surface.
- **One Google client for both grants:** a mail revoke would end the calendar
  (M18).
- **Hand-written OAuth on `net/http`:** M11 chose `golang.org/x/oauth2`.
- **Automatic retry of a send after a timeout:** can send the same mail twice.
- **A preview sharing production's Caddy or data directory:** would touch
  production.

## Consequences

- Easier: lanes C and D add a profile operation and a reader, not a credential
  system. Revoke and reconnect are uniform across providers.
- Harder: the repository routes one kind to a sibling table, and its tests
  cover both tables; two Google clients to set up; a backup restored elsewhere
  (without `data/credentials/`) needs every client secret re-entered and every
  grant reconnected; with provider revoke off the owner removes access at the
  provider himself; an `applying` send after a crash needs the owner to check
  Sent.
- Watch: the Google app's publishing status (next section); Zoho's region
  endpoints; that no test or screenshot carries a real address.
- Order: the 09 §D.1 exception and the rule changes it implies land with this
  ADR (folded from #379, which closes as superseded); lanes C and D start once
  GYST-277 merges.
- Size: risky (auth, a migration, secrets). Needs `jay-dev:security-engineer`
  review, `jay-dev:db` migration review and the owner's plan approval.

## Recorded decisions this follows or supersedes

- **19A C2 and C17: followed.** `calendar.events` plus
  `calendar.calendarlist.readonly`, asked at the first sign-in.
- **19A M15 and M20: superseded for Zoho.** They chose IMAP and SMTP with an
  app password. The owner's words of 2026-12-19, "prefer OAuth where
  supported", supersede them: Zoho connects with OAuth and the Zoho Mail API.
  An app password opens the whole mailbox; the four OAuth scopes do not.
- **ADR 0008, 19A secrets layout and ADR 0002 point 4: superseded for OAuth
  clients only.** The owner's decision of 2026-12-19: client IDs and secrets
  are entered on the Settings card and the secret is stored as a sealed
  `oauth_client` row under the credential store's rules (`sealbox`, own key
  file, 2b). Refresh tokens are always encrypted and access tokens stay in
  memory. The preview may read client pairs from a Jay-only `0600` file, and
  nothing else does. The merged migration's comment ("OAuth client secret has
  no kind") stays as written; this ADR adds the kind in a sibling table.
- **19A D2 and S3: followed for mail headers only**, under the owner's standing authorization and the Settings mail switch (section 9); bodies stay off.
- **19A M16: its premise does not hold for a plain Google account** (next
  section).

The client-secret change is written into `09_SECURITY_FOUNDATION.md` §D.1
(an exception paragraph, folded here from #379), the 19A secrets layout, ADR
0002 point 4, `docs/ARCHITECTURE.md` (Calendar integration and "Credential
store (GYST-201 K1)") and `docs/google-calendar-plan.md`, all in this pull
request, each citing this ADR as pending until it merges. ADR 0008 keeps its
text. The other rows above are marked in 19A by a later docs change, with a
link to this ADR.

## Google app status (facts, and how GYST handles them)

Facts (Google's OAuth documentation, "Refresh token expiration", and its
unverified-apps help page):

1. **Unverified-app screen.** A plain Google account can only use an External
   app. Until Google verifies it, consent shows "Google hasn't verified this
   app", and the owner clicks Advanced, then Go to GYST. `gmail.readonly` is a
   restricted scope, so verification would need a security assessment; for an
   app used only by its owner, GYST stays unverified. A Workspace account can
   use an Internal app, which has neither the screen nor fact 2.
2. **7-day expiry in Testing.** An External app in Testing gets refresh tokens
   that expire after 7 days for any scope beyond name, email and profile,
   which includes all of ours.
3. Unrelated to status: a refresh token unused for 6 months, or a password
   change on an account with Gmail scopes, also ends the grant. Refresh
   (section 4) turns that into "Connect again".

Options:

- **A. Stay in Testing** with the owner as the only test user. Every 7 days
  the refresh fails with `invalid_grant`, the row shows Reconnect, and a
  banner on Today and Settings asks him to reconnect.
- **B. Publish the app (In production), still unverified.** Refresh tokens no
  longer expire at 7 days; the warning shows at each connect, which is rare.

**Recommendation: A for the preview, B before production.** The weekly prompt
is a fair test of the reconnect path, which must work anyway (fact 3). Before
production gets this feature, the owner presses Publish app in the Google Auth
Platform's Audience page. Switching from A to B needs no code. The row shows
"Reconnect needed" with the date the last sync succeeded, and never guesses
from stale data (ADR 0016).

## Open

- Zoho Canada endpoints and PKCE support: verify against Zoho's documentation
  before lane D merges. GYST-325 checked the mail API paths and field names
  (accounts list: `accountId`, `primaryEmailAddress`); the multi-recipient
  separator and the success body are still undocumented, so the first real send
  stays Jay's own check (docs/jay/MY_ACTIONS.md).
- Migration name and exact trigger text for `integration_client_secrets`:
  fixed in the GYST-277 plan and its `jay-dev:db` review.
