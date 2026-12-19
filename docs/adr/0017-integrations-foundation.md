# ADR 0017: Integrations foundation (OAuth credentials, callbacks, refresh, audit, revoke, sends, preview)

**Status:** Draft, 2026-12-19, for technical review. Counts as accepted when the owner merges the pull request that adds it.
**Source:** CTO directive of 2026-12-19 (lane B of the Secretary sign-in push), Command Center ticket GYST-277. Builds on [ADR 0002](0002-secretary-reads-synced-store.md), [ADR 0007](0007-agents-action-authorization.md), [ADR 0008](0008-agents-credential-isolation.md), [ADR 0015](0015-agents-secretary-acts-through-services.md), [ADR 0016](0016-agents-integration-health-cc-events.md) and the secrets layout in [`19A`](../audit/vnext/19A_CONNECTED_DATA_DECISIONS.md) §3.

Every host, address and value below is a placeholder. `<tailnet-host>` is the
value of `GYST_TLS_HOSTNAME` on the server; it is never written into the
repository.

## Context

The owner wants to sign in to Google (Calendar, Gmail) and Zoho Mail and try
the Secretary on a preview the same day. Three lanes build on one base: Google
read (lane C), Zoho draft and send (lane D) and the confirm card (GYST-269).
Without a shared base each lane would invent its own token storage, callback,
refresh loop and audit names.

What exists on master today: the AI key is stored with AES-256-GCM and a data
key in a `0600` file beside the database (`internal/services/ai_settings.go`);
secrets come from `NAME` or `NAME_FILE` (`internal/config/config.go`); every
audit row goes through `RecordAudit` with a fixed action list
(`internal/services/audit.go`); requests are classed tailnet or public by Host
(`internal/handlers/client_ingress.go`, `classifyIngress`); the session cookie
is `SameSite=Lax` (`internal/handlers/auth.go`), so it reaches a top-level GET
redirect back from a provider. There is no OAuth code, no `data/sync.db` and no
`golang.org/x/oauth2` in `go.mod`; 19A M11 already approves that library.

## Decision

### 1. Packages and boundary

- `internal/credstore`: the data-key file and seal/open of one secret per
  account. Imports only `repository`, `clock` and the standard library.
- `internal/integrations`: providers, the connect and callback flow, token
  refresh, connection test and revoke. Subpackages `integrations/google` and
  `integrations/zoho` implement one interface:
  `Provider{Name; Grants; AuthURL(state, verifier); Exchange; Refresh; Revoke; Test}`.
  Uses `golang.org/x/oauth2` (19A M11) for the code exchange and refresh.
- `internal/handlers/integrations.go`: the routes in section 3.
- Boundary test (ADR 0002 point 3, ADR 0008): `secretary`, `assistant` and
  `approvals` never import `credstore` or `integrations`. The model never sees a
  token, a code, a state value or a client secret. Provider data reaches the
  Secretary only as stored rows through typed read-only lookups (ADR 0002).

### 2. Credential store

- **Table** (main database, backed up; one additive migration):
  `integration_accounts(id, provider, grant_kind, status, display_label,
  external_ref, api_base, scopes, read_enabled, send_enabled, secret_ct,
  secret_nonce, key_id, connected_at, last_refresh_at, last_test_at,
  last_test_outcome, last_sync_at, last_error_code)`.
  `provider` is `google` or `zoho`; `grant_kind` is `calendar` or `mail`;
  `status` is `connected` or `needs_reconnect`. Provider, grant, status and
  error codes are Go lists (like `auditActions`), not SQL CHECKs, so later
  providers need no table rebuild. v1 allows one account per provider and
  grant; the service enforces that, not a UNIQUE index.
- **What is encrypted:** the refresh token only. Access tokens stay in memory
  (19A secrets layout). `display_label` (the account's address, shown on the
  card only) and `external_ref` (Zoho account id) are plain columns in the
  owner's own database and never appear in audit, logs, tickets or prompts.
- **Encryption:** AES-256-GCM, random 12-byte nonce per write, AAD
  `gyst:cred:v1:<provider>:<grant>:<row id>` so a ciphertext copied to another
  row fails to open.
- **Key location:** a separate 32-byte data key, `integrations.key`, in the
  same directory as the database, created with `O_EXCL` and mode `0600`, with
  the same checks as the AI key file (regular file, exact size, no group or
  other bits). It is separate from the AI key so either can be replaced alone.
  `lifeops backup` copies only the database, so a backup alone cannot reach any
  mailbox; a restore on a new host means reconnecting, which is intended.
- **Key id and rotation:** each row stores `key_id` = first 8 hex characters of
  SHA-256 of the key. A row whose key id does not match, or that fails to open,
  is shown as `needs_reconnect`, never a crash and never a partial value.
  v1 rotation is the safe path that always works: revoke every account,
  the owner deletes the key file, a new one is made on the next save; he then
  re-enters the client secrets and reconnects.
  An in-place re-key command (`lifeops integrations rekey`, re-seal every row
  in one transaction, keep the old file for the owner to delete) is a
  follow-up ticket; `key_id` lets it land without a migration.
- **OAuth client credentials live in the vault** (the owner, 2026-12-19).
  - **Production:** the client ID and client secret for each client
    (`google_calendar`, `google_mail`, `zoho`) are entered on the Integrations
    page and stored in a second table, `integration_clients(name, client_id,
    secret_ct, secret_nonce, key_id, updated_at)`. The secret is sealed with
    the same key and AAD scheme (`gyst:cred:v1:client:<name>`). Same rules as
    the AI key: write-only (never returned, rendered or logged; the page shows
    "Saved" with the date and the last 4 characters of the client ID only),
    same-origin, the GYST password through the login throttle, and one audit
    row `integration.client.set` or `.remove` with no value. Removing a client
    first revokes and deletes its accounts. The client ID is stored plain
    because it is not a secret; it still never goes to audit, logs or prompts.
  - **Preview only:** the client pairs may come from a Jay-only env file
    (owner-owned, mode `0600`, git-ignored, never read by agents), through
    `config.secret` (`NAME` or `NAME_FILE`): `GYST_GOOGLE_CALENDAR_CLIENT_ID` /
    `_SECRET`, `GYST_GOOGLE_MAIL_CLIENT_ID` / `_SECRET`, `GYST_ZOHO_CLIENT_ID`
    / `_SECRET`. Config reads them only when `GYST_INSTANCE=preview`; if any
    is set without it, the app refuses to start, so production can never
    pick up a client secret from the environment. In the preview a pair saved
    on the page wins over the env pair. The startup summary shows only
    CONFIGURED or NOT CONFIGURED.
  - **User grants** (refresh tokens) are always encrypted in
    `integration_accounts`, in both instances; never in the env file.
  - Non-secret settings stay in the environment: `GYST_OAUTH_BASE_URL`
    (section 3), `GYST_ZOHO_REGION` (default `ca`), `GYST_INSTANCE`. Only these
    gain empty pass-through lines in `docker-compose.yml` (the config drift
    test needs them); that is a file change, not a production deploy.
  - A client with no pair shows "Not set up" on its card, with the fields to
    enter it.

### 3. Connect and callback on the tailnet HTTPS host

- **Base URL:** `GYST_OAUTH_BASE_URL`, validated at start like the other
  HTTPS URLs in config (scheme `https`, host present, no user info, no path,
  port allowed). Redirect URIs are built only from it, never from the request's
  Host or forwarded headers.
- **Redirect URIs** (exact strings; every client carries both its production
  and its preview URI now, so production needs no new setup):
  - Both Google clients: `https://<tailnet-host>:3443/integrations/google/callback`
    and `https://<tailnet-host>:3444/integrations/google/callback`
  - Zoho client: `https://<tailnet-host>:3443/integrations/zoho/callback`
    and `https://<tailnet-host>:3444/integrations/zoho/callback`
  - `GYST_OAUTH_BASE_URL` picks which one an instance uses: `:3443` in
    production, `:3444` in the preview.
- **Start:** `POST /integrations/{provider}/{grant}/connect` needs a signed-in
  session, the same-origin check and the GYST password through the login
  throttle (19A secrets layout: connecting, reconnecting and removing need the
  password again; same as the AI key handler). Refused while
  `GYST_AUTH_DISABLED` is on. It creates a state record and answers 303 to the
  provider's consent page.
- **State:** 32 random bytes, held in memory only (one process; a restart just
  means "try again"), single use, expires after 10 minutes, bound to the
  SHA-256 of the session token that started it, to the provider and to the
  grant. PKCE S256 for Google; for Zoho if its documentation confirms support,
  otherwise state alone.
- **Callback:** `GET /integrations/{provider}/callback`. Answers 404 unless the
  request is tailnet ingress (`classifyIngress`), so the public site never
  serves it. Needs a valid session whose hash matches the state. Exchanges the
  code (15 s timeout, no redirects, 1 MiB response limit, transport errors
  mapped to fixed text as `internal/providers/hevy` does, because a
  `*url.Error` prints its URL). Checks the granted scopes: every required
  scope present, nothing outside the requested list; Google's granular consent
  can return less, which is refused with reason `scope_missing`. Then seals the
  refresh token and writes the row and its audit row in one transaction, and
  answers 303 to `/settings/integrations` with a fixed flag. A provider
  `error=access_denied` is audited as `denied`. The code and state are never
  logged: the request log records the route label only (`routeLabel`), and a
  test asserts it.
- **Zoho data centre:** the callback's `accounts-server` parameter must equal
  the configured region's accounts server exactly, or the exchange is refused,
  so a code is never sent to a host GYST did not choose. Region table (to
  verify against Zoho's documentation before lane D merges):
  `ca` = accounts `https://accounts.zohocloud.ca`, mail API
  `https://mail.zohocloud.ca`. Zoho is asked for `access_type=offline` and
  `prompt=consent` to get a refresh token.
- **Two Google clients** (19A M18): one OAuth client for calendar, one for
  mail, in one Google Cloud project. Google revokes a whole grant per client,
  so one client for both would let a mail revoke end the calendar.

### 4. Token refresh

- `integrations.Service.Client(ctx, accountID)` returns an `*http.Client` whose
  token source is per account and guarded by a mutex (one refresh at a time).
  It refreshes when fewer than 60 seconds remain.
- If the provider returns a new refresh token, it is re-sealed and stored in
  one statement before the new access token is used.
- `invalid_grant` or `unauthorized_client`: status becomes `needs_reconnect`,
  one audit row on the change only, and that account's loops stop until the
  owner reconnects. Network or 5xx errors: status unchanged,
  `last_error_code=provider_unreachable`, the next loop tick tries again; no
  tight retry.
- Refresh and provider calls run only in sync loops, Test and Sync now; never
  inside an assistant turn (the c11 write rule, `internal/assistant/doc.go`).
  Freshness follows ADR 0016 and `internal/secretary/fresh.go`.

### 5. Connection test

`POST /integrations/{id}/test` (session, same-origin, at most one per 10 s per
account) makes one read-only call and keeps no content:
calendar `GET calendar/v3/users/me/calendarList/primary` with a minimal
`fields` mask (covered by `calendar.calendarlist.readonly`; `calendar.events`
alone does not cover `calendars.get`),
Gmail `GET gmail/v1/users/me/profile` with a minimal `fields` mask, Zoho
`GET /api/accounts` (only the account id is kept, as `external_ref`). It stores
and shows one fixed outcome (`ok`, `reconnect`, `scope_missing`,
`unreachable`) with the time and latency, and writes one audit row.

### 6. Revoke

`POST /integrations/{id}/revoke` (session, same-origin, GYST password, as
connect) does, in order: call the provider's revoke endpoint once with a 10 s
timeout (Google `https://oauth2.googleapis.com/revoke`, Zoho
`<accounts server>/oauth/v2/token/revoke`); whatever the result, delete the
row (secret included), drop the in-memory token, stop the account's loops and
delete its cached provider rows (19A M13); write one audit row with
`provider_revoke=ok|failed`. If the provider call failed, the page tells the
owner where to remove access at the provider. Reconnecting Zoho first revokes
the old token, since Zoho caps live refresh tokens per client.

### 7. Audit

New actions in the `auditActions` list: `integration.connect`,
`integration.refresh` (status changes and failures only),
`integration.test`, `integration.revoke`, `integration.permission.set`,
`integration.client.set`, `integration.client.remove`.
Detail is fixed words only: `provider=google grant=mail account=3
reason=invalid_grant`. Never an address, display label, token, code, state,
subject, event title or message text. A test writes a made-up address such as
`pat@example.com` and a made-up title through every path and asserts that
neither appears in `audit_events` or in captured `slog` output. Send audit
rows are the approvals rows from GYST-269 plus the lane's own action name
(section 8).

### 8. Sends: approvals, confirm card and idempotency keys

Lanes C and D reuse GYST-269's `internal/approvals`; nothing here builds a
second proposal system.

- A send is an `approvals.Action` registered with `approvals.Service`
  (`Register`, `Propose`, `Confirm`, `Dismiss`, `Cards`), shown with the
  GYST-269 confirm card (`gyst.approval-card`). The Secretary drafts; the draft
  lives in the approval payload, and only the confirmed send reaches Zoho
  (19A M9, M21). Saving drafts at Zoho is not in v1.
- `StepUp()` returns a level for sends: password within the last 5 minutes
  (19A M22, S23). GYST-269's `Confirm` refuses any step-up level until it is
  built, so lane D builds the step-up check.
- **Idempotency key:** the approval row's `idem_key` (UNIQUE, SHA-256 of the
  approval id and payload hash, from the GYST-269 schema). Zoho offers no
  idempotency header that this ADR relies on, so GYST guarantees at most one
  provider call per key:
  1. Confirm claims `pending` to `held` with `send_after = now + 20 s` (M22
     hold; Cancel during the hold moves it to `dismissed`).
  2. The send worker claims `held` to `applying` and stamps `attempt_at` in a
     committed transaction, then calls Zoho once, with no automatic retry.
  3. 2xx: `applied`, the provider message id stored as `target_ref`.
     A definite refusal before acceptance (4xx): `failed`.
     Timeout, 5xx or a crash after the claim: the row stays `applying`, the
     card says it is not known whether it was sent and to check Sent at the
     provider, and nothing resends it. "Send again" makes a new approval (new
     key) and needs a new Confirm.
  4. After a restart, a `held` row is never sent on its own: GYST asks again
     (M22).
- **Schema request to GYST-269 before it merges:** add `held` to the
  `approval_requests.status` CHECK list now. Adding it later means rebuilding
  the table, which is not an additive migration. If GYST-269 has merged
  without it, lane D adds the columns `send_after` and `attempt_at` instead
  (additive) and keeps the held state in them.
- Lane D also builds the M22 limits (10 sends an hour, 30 a day, 5 new
  addresses a day, counted from approval rows and a keyed hash of each address,
  so no address is stored in the clear for counting) and its audit name
  (`zoho.mail.send`, no addresses).

### 9. Gmail content to the AI stays off

Until the owner decides data residency, nothing read from Gmail reaches the
model: no subject, sender, body, snippet or attachment, and no Gmail reader is
wired into the Secretary's catalogue. It is a code constant, not a setting, so
turning it on needs the owner's decision and its own ticket. A test asserts the
catalogue has no Gmail-backed reader. Calendar titles may reach the model as
untrusted text through the existing Envelope and S16 guard path (lane C).
Provider caches go in `data/sync.db` per ADR 0002 and 19A C5 and M8; lane C
creates it.

### 10. Preview for the owner

A separate stack beside production, for the owner to sign in and test.

- **Files** (new, in the foundation PR): `deploy/preview/compose.yml`,
  `deploy/preview/Caddyfile`, `docs/runbooks/preview.md`. Production's
  `docker-compose.yml` (apart from the empty pass-through lines in section 2)
  and `Caddyfile` stay unchanged.
- **Compose project** `gyst-preview`: services `app`
  (container `gyst-preview-app`, built from the PR head) and `caddy`
  (container `gyst-preview-caddy`, the same `caddy:2.10.2-alpine` image as
  production, `/var/run/tailscale` mounted read-only as production does).
- **Port and network:** published only as
  `${GYST_TAILNET_IP}:3444:3444`. The Caddyfile serves
  `https://{$GYST_TLS_HOSTNAME}:3444` with `get_certificate tailscale` and
  proxies to `app:8080`. The stack uses its own default network and never
  joins the external `proxy` network, so there is no public route. Port 3443
  stays production's.
- **Fresh, empty database:** the app's `/app/data` is a new named volume,
  `gyst_preview_data`, empty at first start; migrations create the schema. The
  stack never mounts `./data`, a backup or the QA copy, and never imports one.
  A test reads `deploy/preview/compose.yml` and fails if it mentions `./data`,
  `backups`, the `proxy` network or a port other than 3444.
- **Environment:** a Jay-only env file the owner writes on the server
  (`.env.preview`, mode `0600`, git-ignored, never read by agents) with
  `GYST_INSTANCE=preview`, `GYST_TLS_HOSTNAME`, `GYST_TAILNET_IP`,
  `GYST_OAUTH_BASE_URL=https://<tailnet-host>:3444`, a preview-only
  `GYST_PASSWORD_HASH`, and, for the preview only, the client pairs (section
  2). He may instead enter the pairs on the preview's Integrations page. Sign-in is on;
  `GYST_AUTH_DISABLED` is never set in the preview. The owner pastes an AI key
  in the preview's Settings if he wants the Secretary to answer; that spends
  real credit.
- **Real data warning:** the database starts empty, but once the owner
  connects, the preview holds his own calendar and mail data from the
  providers. It is his data on his server, tailnet only, as production will be.
- **Lifecycle:** agents may build, start and stop the preview. Deleting its
  containers, volume, network or image is the owner's (the QA rule of
  2026-12-19: create, use, stop, list; the owner deletes). Ending the preview:
  revoke each account in the preview, stop it, then the owner removes the
  volume.

## Shared pieces the lanes reuse

| Piece | Used by |
|---|---|
| `credstore` (key file, seal/open, `integration_accounts`, `integration_clients`) | Google, Zoho |
| `integrations.Service` (connect, callback, `Client`, Test, Revoke) | Google, Zoho, the Settings > Integrations page |
| `integrations/google`, `integrations/zoho` providers | lanes C and D |
| `approvals.Action`, `approvals.Service`, `idem_key`, statuses | Zoho send (lane D), later calendar writes |
| GYST-269 confirm card `gyst.approval-card` | Zoho send, later calendar writes |
| Audit actions of section 7 | all lanes |
| Preview stack of section 10 | the owner's test today |

## Scopes

- Google calendar client (19A C2, asked at first sign-in per C17):
  `https://www.googleapis.com/auth/calendar.events` and
  `https://www.googleapis.com/auth/calendar.calendarlist.readonly`.
  Asking for write now avoids a second consent when booking, rescheduling and
  cancelling arrive. Holding the scope does not allow a write: every calendar
  write is an `approvals.Action`, gated by the card's calendar-write row
  (Off by default, or Ask every time; no auto-confirm, 19A D6), and lane C
  builds reads only.
- Google mail client: `https://www.googleapis.com/auth/gmail.readonly`
- Zoho: `ZohoMail.accounts.READ`, `ZohoMail.messages.CREATE`
- No `openid`, `email` or profile scope: the card's address comes from the
  Gmail profile or the primary calendar-list entry, read in the connection
  test.

## Why

The secrets layout, the AI-key pattern and ADR 0002 already fix where secrets
live and who holds tokens; this ADR only fills in the parts they leave open
(state, callback, refresh, revoke, audit names, sends, preview) with the
fewest new parts: one library already approved, two tables in one migration, one key file, no
new service.

Rejected:

- **Refresh tokens in environment variables:** GYST must write them when a
  provider rotates them, and a leaked env file would expose every account
  (ADR 0002).
- **Client secrets in the environment in production:** the owner asked for the
  vault; an env file is a second, unencrypted copy outside GYST's audit.
- **Reusing the AI key file:** one compromise or rotation would hit both.
- **OAuth state in a table:** a migration for a 10-minute value in a
  single-process app; memory is enough.
- **Redirect built from the request Host:** host-header injection could send
  codes elsewhere.
- **Callback on the public Cloudflare host:** widens the public surface; the
  owner asked for tailnet only.
- **One Google client for both grants:** a mail revoke would end the calendar
  (M18).
- **Hand-written OAuth on `net/http`:** M11 chose `golang.org/x/oauth2`.
- **Automatic retry of a send after a timeout:** can send the same mail twice;
  the owner decides instead.
- **A preview sharing production's Caddy or data directory:** would touch
  production.

## Consequences

- Easier: lanes C and D add a provider and a reader, not a credential system.
  Revoke and reconnect are uniform across providers.
- Harder: two Google clients to set up; a backup restored elsewhere (without
  the key file) needs every client secret re-entered and every account
  reconnected; an `applying` send after a crash needs the owner to
  check Sent.
- Watch: the Google app's publishing status (section "Google app status");
  Zoho's region endpoints; that no test or screenshot carries a real address.
- Size: risky (auth, a migration, secrets). Needs `jay-dev:security-engineer`
  review and the owner's plan approval under the flow.

## Recorded decisions this follows or supersedes

- **19A C2 and C17: followed.** `calendar.events` plus
  `calendar.calendarlist.readonly`, asked at the first sign-in. Writes stay
  behind the Off / Ask-every-time row and the confirm card (Scopes above).
- **19A M15 and M20: superseded for Zoho.** They chose IMAP and SMTP with an
  app password. The owner's words of 2026-12-19, "prefer OAuth where
  supported", supersede them: Zoho connects with OAuth and the Zoho Mail API.
  An app password opens the whole mailbox; the two OAuth scopes do not.
- **19A secrets layout and ADR 0002 point 4: superseded for OAuth client
  credentials.** They put client IDs and secrets in the environment file. The
  owner asked on 2026-12-19 for credentials to live in GYST's credential vault:
  in production the client ID and secret are entered on the Integrations page
  and stored encrypted (section 2). Refresh tokens stay encrypted in the main
  database and access tokens in memory, as before. The env file is allowed for
  the preview instance only.
- **19A D2 and S3: held back for Gmail.** Section 9 keeps Gmail content away
  from the AI until the owner decides residency.
- **19A M16: its premise does not hold for a plain Google account.** See the
  next section.

19A and ADR 0002 are not edited here; a later docs change marks these rows as
superseded, with a link to this ADR.

## Google app status (facts, and how GYST handles them)

Facts (Google's OAuth documentation, "Refresh token expiration", and its
unverified-apps help page):

1. **Unverified-app screen.** A plain Google account (not Workspace) can only
   use an External app. Until Google verifies it, the consent page shows
   "Google hasn't verified this app", and the owner clicks Advanced, then Go to
   GYST. `gmail.readonly` is a restricted scope, so verification would need a
   security assessment; for an app used only by its owner, GYST stays
   unverified and the screen stays. A Workspace account can use an Internal
   app, which has neither the screen nor fact 2.
2. **7-day expiry in Testing.** An External app whose publishing status is
   Testing gets refresh tokens that expire after 7 days for any scope beyond
   name, email and profile, which includes all of ours. That means signing in
   again every week.
3. Unrelated to status: a refresh token unused for 6 months, or a password
   change on an account with Gmail scopes, also ends the grant. Refresh
   (section 4) already turns that into `needs_reconnect`.

Options:

- **A. Stay in Testing** with the owner as the only test user. Every 7 days
  the refresh fails with `invalid_grant`, the card shows Reconnect, and a
  banner on Today and Settings asks him to reconnect (one consent per grant,
  password step-up as in section 3). Nothing else breaks; sync pauses until
  he reconnects.
- **B. Publish the app (In production), still unverified.** Refresh tokens no
  longer expire at 7 days. The warning screen shows at each connect or
  reconnect, which is rare. The 100-user cap for unverified apps does not
  matter for one user.

**Recommendation: A for today's preview, B before production.** A needs no
extra click today, and the weekly prompt is a fair test of the reconnect path,
which must work anyway (fact 3). Before production gets this feature, the owner
presses Publish app in the Google Auth Platform's Audience page so the Secretary
does not lose calendar and mail every week. Either way GYST builds the same
reconnect path (section 4), so switching from A to B needs no code. The card
shows "Reconnect needed" with the date the last sync succeeded, and never
guesses from stale data (ADR 0016).

## Open

- Zoho Canada endpoints and PKCE support: verify against Zoho's documentation
  before lane D merges.
- GitHub Issue for this foundation: the lead files it (Command Center ticket
  GYST-277).
