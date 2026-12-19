# ADR 0017: Integrations foundation (OAuth credentials, callbacks, refresh, audit, revoke, sends, preview)

**Status:** Draft, 2026-12-19, for technical review. Counts as accepted when the owner merges the pull request that adds it. Supersedes ADR 0008 for OAuth clients only (see "Recorded decisions").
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

- **Credential storage is GYST-201's store, used as accepted** (its plan,
  approved by the owner, with tech-review conditions C1 to C12): the
  `sealbox` helper and `integration_credentials` table (K1), the gate,
  revoke markers, scoped transport and revoke service (K2), and the Settings
  integrations list (K3). This ADR adds no second store, key file, gate or
  transport. Where it needs something 201 does not allow, it says so in
  section 2 under "Where this ADR asks GYST-201 for more".
- `internal/integrations`: the OAuth connect and callback flow, the provider
  profiles registered in 201's registry, the connection test and the
  non-secret connection details. Subpackages `integrations/google` and
  `integrations/zoho`. Uses `golang.org/x/oauth2` (19A M11) only to build the
  consent URL and exchange the code, always with 201's scoped transport passed
  in through the `oauth2.HTTPClient` context value, so the token endpoint is
  one of the profile's listed operations.
- `internal/handlers/integrations.go`: the connect, callback and test routes in
  section 3. Revoke and Turn on again are 201's routes (K3).
- Boundary test (ADR 0002 point 3, ADR 0008): `secretary`, `assistant` and
  `approvals` never import `integrations` or 201's credential packages. The
  model never sees a token, a code, a state value or a client secret. Provider
  data reaches the Secretary only as stored rows through typed read-only
  lookups (ADR 0002).

### 2. Credentials

**From GYST-201, unchanged:**

- **Integrations**, each with its own gate (19A M18, so revoking mail never
  ends the calendar): `google_calendar`, `google_mail`, `zoho_mail`. Each
  stored refresh token is one `integration_credentials` row of kind
  `oauth_refresh`, with `account_ref` a random id, never an address.
- **One key file per credential**, `data/credentials/`, its name carrying the
  integration (201 C1), 32 random bytes, `0600`, `O_EXCL`, folder `0700`,
  fsynced before the row commits; never in the database, a backup,
  `data/sync.db`, the environment, the image or the repository. A missing,
  loose or wrong key, or a changed row, fails closed with "Connect again";
  never a new key for an existing row.
- **Associated data, nonce, generation and the `Secret` type** as 201 drafts
  them. Rows are never deleted; revoke clears the ciphertext.
- **Gate** = database on, no marker file and no in-process latch, read before
  every request (201 C2). A marker outside the database keeps an integration
  revoked after a restore, so restoring an older backup cannot bring a revoked
  grant back even when the provider was never told.
- **Scoped transport:** each integration's profile lists its exact operations
  (method, https, host, path template, query keys). Lanes C and D list theirs
  in their plans, where they are reviewed. Calendar writes are not in the
  `google_calendar` profile until a calendar-write ticket adds them.
- **Scope at connect** equals the profile's scopes exactly; more or fewer is
  refused and nothing is stored. The provider revoke that 201 makes after a
  mismatch stays off until proven (201 C6).
- **Rotation** at each connect and by `lifeops credentials rotate` with the
  server stopped (201 C5). Access tokens live in memory only.

**Added by this ADR (no secrets):** one table,
`integration_connections(integration, client_id, display_label, external_ref,
api_base, read_enabled, write_mode, last_test_at, last_test_outcome,
last_sync_at, last_error_code)`. `write_mode` is `off` (default) or `ask`
(Ask every time; no auto-confirm, 19A D6). `display_label` is the account's
address, shown on the card only; it is never copied into 201's rows, audit,
logs, tickets or prompts. `external_ref` is the Zoho account id; `api_base`
comes from the region table in section 3. Connected or not comes from 201's
gate and row, not from this table.

**Where this ADR asks GYST-201 for more** (named for the owner; each follows a
2026-12-19 instruction of his, relayed by the CTO):

- **OAuth client secrets in the vault.** 201 keeps them in the environment
  (09 D.1 and `docs/ARCHITECTURE.md` are stricter). The owner asked for
  credentials to live in the vault, so in production each client secret is
  stored as kind `oauth_client` under 201's key-file, associated-data and gate
  rules, entered on the Integrations page: write-only, the GYST password
  through the login throttle, the same-origin check, never returned, rendered
  or logged (the page shows "Saved", the date and the last 4 characters of the
  client ID). The client ID is not a secret and sits in
  `integration_connections`.
  **201's K1 stays inside its accepted plan and does not add this kind.**
  GYST-277 adds `oauth_client` later in its own migration, with migration
  review (`jay-dev:db`) and security review. Because 201's kind list is a SQL
  CHECK, that migration either rebuilds the table with the wider CHECK or adds
  a sibling table under the same `sealbox`, key-file and associated-data
  rules; its review picks one. Until it lands, client pairs exist only in the
  preview's env file (below), so production cannot connect.
  The 09 D.1 line that allows this goes first, as its own docs PR (#379).
- **One send scope.** 201 refuses any profile with a send scope (M1, M3, M20)
  until the owner rules. His 2026-12-19 directive ("Zoho: OAuth plus drafting
  and sending, every send gated by the GYST-269 confirm card") is that ruling
  for the `zoho_mail` profile only (`ZohoMail.messages.CREATE`). Every other
  send scope stays refused.
- **Calendar write scope requested, writes still off.** 201's review keeps
  C1 to C3 and C17 read-only until ruled. The CTO records the owner's
  2026-12-19 words as settling C2, so `calendar.events` is requested now;
  writes stay out of the transport profile and behind the Off / Ask row.
- **Preview-only client pairs from an env file** (next point).

**Preview only, client pairs from an env file.** The preview may take the
client pairs from a Jay-only env file (owner-owned, mode `0600`, outside every
git checkout, never read by agents) through `config.secret` (`NAME` or
`NAME_FILE`): `GYST_GOOGLE_CALENDAR_CLIENT_ID` / `_SECRET`,
`GYST_GOOGLE_MAIL_CLIENT_ID` / `_SECRET`, `GYST_ZOHO_CLIENT_ID` / `_SECRET`.
Config uses them only when `GYST_INSTANCE=preview`; if any of the twelve names
(six plus their `_FILE` forms) is set without it, the app refuses to start, so
production never takes a client secret from the environment. In the preview a
pair saved on the page wins. The startup summary shows only CONFIGURED or NOT
CONFIGURED. User grants are always 201 rows, in both instances, never in the
env file.

**Drift test exception.** The refuse-start check makes `config.Load` read the
twelve names in production too. `internal/config/drift_test.go` gets a named
list of preview-only names: they are exempt from the rule that every name Load
reads is forwarded in `docker-compose.yml` and listed in `.env.example`, and the
test asserts the opposite for them: absent from both, and read in Load only by
the preview check.

**Non-secret settings** stay in the environment: `GYST_OAUTH_BASE_URL`
(section 3), `GYST_ZOHO_REGION` (default `ca`), `GYST_INSTANCE`. Only these gain
empty pass-through lines in `docker-compose.yml` and `.env.example`; that is a
file change, not a production deploy. A client with no pair shows "Not set up"
on its card, with the fields to enter it.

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
  `*url.Error` prints its URL). Checks that the granted scopes equal the
  profile's (section 2); Google's granular consent can return less, which is
  refused with reason `scope_mismatch` and stores nothing. Then hands the
  refresh token to GYST-201's store (its key file, row and audit), and answers
  303 to `/settings/integrations` with a fixed flag. A provider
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

- GYST-201's refresh rules apply as accepted: one refresh in flight per
  credential; the new refresh token is sealed and committed (generation + 1,
  compared on generation, epoch and state) before the new access token is
  used; 0 rows means both tokens are dropped and no provider revoke is made
  unless the gate or row is revoked (201 C5); an unclear answer tries the old
  token once, then "Connect again"; `invalid_grant` is "Connect again" with no
  loop.
- Callers get an `*http.Client` from 201's registry, never a token string.
- Network or 5xx errors: `last_error_code=provider_unreachable` in
  `integration_connections`, the next loop tick tries again; no tight retry.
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

Revoke is GYST-201's, in its order and with its step-up (the GYST password on
the request, same-origin): (1) marker file, fsynced; (2) one transaction: gate
revoked, epoch + 1, ciphertext cleared, audit row; (3) running requests
cancelled, cached clients dropped; (4) every key file of that integration
deleted (201 C1); (5) the provider revoke call, **off for each provider until
its documentation and a test show that it ends no other grant** (201 C6,
19A M18). While it is off, the page says plainly that the provider was not
told and where the owner removes the access himself (the provider's
connected-apps page). A failure there never undoes or delays the local revoke.

This ADR adds, after step 4: delete that integration's cached provider rows
in `data/sync.db` (19A M13) and clear its `display_label`. Turn on again is
201's (password, epoch + 1 committed first). While Zoho's provider revoke is
off, each reconnect leaves the old Zoho refresh token alive at Zoho until the
owner removes it, and Zoho caps live refresh tokens per client; the page says
so.

### 7. Audit

Storing, rotating, revoking and refusing a credential (client secrets
included) are GYST-201's audit rows: `credential.created`, `.rotated`,
`.revoked`, `.denied`. This ADR adds to the `auditActions` list only:
`integration.connect` (the OAuth flow's outcome: `ok`, `denied`,
`scope_mismatch`, `state_invalid`), `integration.refresh` (status changes
only), `integration.test` and `integration.permission.set`.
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
  `deploy/preview/Caddyfile`, `docs/runbooks/preview.md`; changed:
  `.gitignore` (one line, `.env.preview`). Production's `docker-compose.yml`
  and `.env.example` (apart from the three non-secret names in section 2) and
  `Caddyfile` stay unchanged.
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
- **Separate session cookie:** browsers scope cookies by host and ignore the
  port, so a preview sign-in on `:3444` would replace production's
  `gyst_session` from `:3443`, signing the owner out of production, and the
  production session value would reach the unmerged preview build. So:
  - with `GYST_INSTANCE=preview` the app names its session cookie
    `gyst_preview_session` (`sessionCookieName` in
    `internal/handlers/middleware.go` becomes instance-dependent; production
    keeps `gyst_session` unchanged);
  - the preview Caddyfile removes any `gyst_session` pair from the request's
    `Cookie` header before proxying (`header_up Cookie` regex replace), so the
    production session never reaches the preview app even if the browser
    sends it;
  - production ignores `gyst_preview_session`, an unknown cookie to it.

  Tests: with `GYST_INSTANCE=preview` the cookie set at sign-in is
  `gyst_preview_session` and a request carrying only `gyst_session` is signed
  out; without it the name is `gyst_session`; a test reads
  `deploy/preview/Caddyfile` and asserts the strip rule; the user check signs
  in on `:3444` and confirms the `:3443` session still works.
- **Environment:** a Jay-only env file the owner writes on the server, mode
  `0600`, never read by agents. It lives outside every git checkout, in an
  owner-only directory (`0700`) named in `docs/runbooks/preview.md`, and
  compose gets it with `--env-file`. As a second guard, `.env.preview` is
  added to `.gitignore` (today it lists only `.env`), and a repo test runs
  `git check-ignore .env.preview` and fails if it is not ignored. It holds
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
| GYST-201 store: key files, `integration_credentials`, gate, markers, scoped transport, revoke | Google, Zoho, client secrets |
| `integration_connections` (non-secret details) | Google, Zoho, the Integrations page |
| `integrations` (connect, callback, Test, provider profiles) | Google, Zoho, the Integrations page (GYST-276, on 201's K3 list, not a second page) |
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

ADR 0002, the 19A secrets layout and GYST-201's accepted store already fix
where secrets live, who holds tokens and how revoke survives a restore; this
ADR only fills in what they leave open (OAuth state, callback, connection
test, non-secret connection details, audit names, sends, preview) with the
fewest new parts: one library already approved, one non-secret table, no new
service.

Rejected:

- **Refresh tokens in environment variables:** GYST must write them when a
  provider rotates them, and a leaked env file would expose every account
  (ADR 0002).
- **Client secrets in the environment in production:** the owner asked for the
  vault; an env file is a second, unencrypted copy outside GYST's audit.
- **One shared key file for all credentials** (this ADR's first draft): restoring an older backup brings back a revoked grant whenever the provider revoke failed (probed in GYST-201).
- **A second credential store beside GYST-201's:** two sets of rules for one job.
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
  `data/credentials/`) needs every client secret re-entered and every account
  reconnected; with provider revoke off (201 C6) the owner removes access at
  the provider himself; an `applying` send after a crash needs the owner to
  check Sent.
- Watch: the Google app's publishing status (section "Google app status");
  Zoho's region endpoints; that no test or screenshot carries a real address.
- Order: Google and Zoho connect only through GYST-201's K1 and K2a (store,
  gate, scoped transport); the preview can sign in only once those have
  merged, or with their branches in the preview build.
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
- **ADR 0008, 19A secrets layout and ADR 0002 point 4: superseded for OAuth
  clients only.** ADR 0008 keeps the 19A secrets layout unchanged, and that
  layout and ADR 0002 point 4 put OAuth client IDs and secrets in the
  environment file. The owner's decision of 2026-12-19: client IDs and secrets
  for connected accounts are entered on the Integrations page and stored
  encrypted in the vault (section 2). Refresh tokens are always encrypted and
  access tokens stay in memory, as before. The preview may read client pairs
  from a Jay-only file with mode `0600`, and nothing else does. Everything
  else in ADR 0008 is unchanged.
- **19A D2 and S3: held back for Gmail.** Section 9 keeps Gmail content away
  from the AI until the owner decides residency.
- **19A M16: its premise does not hold for a plain Google account.** See the
  next section.

The client-secret change is written into the documents that stated the old rule,
in the same pull request as this ADR: `09_SECURITY_FOUNDATION.md` §D.1 (an
exception paragraph), the 19A secrets layout, ADR 0002 point 4,
`docs/ARCHITECTURE.md` (Calendar integration) and `docs/google-calendar-plan.md`.
ADR 0008 keeps its text; this ADR supersedes it for OAuth clients only. The
other rows above (C2/C17 followed; M15, M20, D2, S3, M16) are marked in 19A by
a later docs change, with a link to this ADR.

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
