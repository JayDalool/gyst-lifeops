# LifeOps Architecture

## Overview

LifeOps is a local-first, server-rendered Go application. A single process owns
HTTP routing, application services, SQLite persistence, template rendering, and
static assets. The browser uses small JavaScript modules for charts, tracker
actions, theme settings, and the roadmap interaction; there is no frontend build
step.

```mermaid
flowchart LR
    Browser[Browser: HTML, CSS, small JS] -->|HTTP forms and page requests| Handlers[Go handlers]
    Handlers --> Services[Application services]
    Services --> Repository[SQLite repositories]
    Repository --> DB[(SQLite)]
    Handlers --> Templates[Go HTML templates]
    Templates --> Browser
```

## Process and routing

- `main.go` and `cmd/lifeops/main.go` are equivalent entrypoints.
- `internal/config/` is the only place that reads command-line flags and the
  environment. `config.Load(args, getenv, readFile)` returns one `Config`
  (or named errors); `internal/app/cli.go` logs its startup summary (secrets
  show only CONFIGURED / NOT CONFIGURED) and starts the HTTP server. VAPID and
  the GitHub, Jira and Slack credentials are injected into the service, not
  read at call time.
- `internal/app/app.go` opens the database, applies migrations, constructs the
  application, and registers routes.
- `internal/handlers/` handles requests and renders `web/templates/`.

Runtime paths are configured with command-line flags such as `-addr`, `-db`,
`-migrations`, `-templates`, and `-static`; `PORT` and `DB_PATH` supply the
defaults for `-addr` and `-db`. Any secret may come from `NAME_FILE` instead of
`NAME` when the binary runs directly; `docker-compose.yml` does not forward
`NAME_FILE` variables or mount secret files yet, so under Compose use `NAME`.
A test keeps `docker-compose.yml`, `.env.example` and the variables
`config.Load` reads in step. A half-set VAPID trio or Jira email/token pair, a bad `PORT` or an
invalid `GYST_TIMEZONE` stops startup with a named error;
`lifeops config` runs the same checks without opening the database; run it on
the new image after `docker compose build` and before `up -d` (an image built
before #191 has no `config` command and would start a second server). Every
variable is listed in `.env.example`, including the n8n settings
(`GYST_N8N_EVENT_TOKEN`, a secret that also accepts `_FILE`; `GYST_N8N_WORKFLOWS`;
`GYST_N8N_URL`). A short or whitespace-bearing n8n token does not stop startup:
`lifeops config` reports it as INVALID and the endpoint answers 503. Public calendar feeds are disabled
unless `ALLOW_PUBLIC_CALENDAR_FEEDS` is explicitly enabled; tokenized feeds stay
available.

## Application layers

```text
Page or form submission
        ↓
HTTP handler
        ↓
Service (recurrence, course, roadmap, calendar, or LifeOps rules)
        ↓
Repository query/update
        ↓
SQLite
```

- `internal/models/` contains data exchanged between layers.
- `internal/services/` owns recurrence, course, roadmap, calendar, quest, and
  dashboard behavior.
- `internal/repository/` owns SQLite queries and mutations.
- `internal/secretary/` owns the Secretary's read-only tool catalogue (an
  explicit allowlist), the 4 KB day brief, freshness checks and the untrusted-text
  envelope (Issue #236). It calls no AI provider, route or environment; the
  Health Coach only takes its nine Health tools.
- `migrations/` is the source of truth for schema evolution.
- `seeds/example.sql` initializes an empty development database when seeding is
  enabled.

## User interface

The UI is server-rendered from `web/templates/`. `web/templates/layout.html`
provides the shared navigation and loads one production stylesheet,
`web/static/css/styles.css`.

The current design is the restrained design-v2 system: a 960px content area,
flat surfaces, one accent color, quiet status treatments, and a full-width
Galaxy surface. Historical prototype files and design rationale live under
`docs/design/v2/`; they are references, not runtime dependencies.

Browser behavior is intentionally small:

- `web/static/js/app.js` controls tracker interactions, prayer countdown/alerts,
  route-map compatibility behavior, and minor UI interactions.
- `web/static/js/charts.js` renders static charts and handles theme and tracker
  controls.
- `web/static/js/galaxy.js` consumes `/galaxy/data` and renders the optional 3D
  project map. Three.js `0.180.0` is pinned at
  `web/static/js/vendor/three.module.js`; there is no package manager or build
  step. The adjacent project list remains the keyboard and WebGL fallback.
- The VX-1 voice lab (`/lab/voice`, GYST-293; behind the session and
  `GYST_LAB_VOICE=1`, off by default; temporary) uses vosk-browser `0.0.8`
  (commit `9408929cf175`, Apache-2.0, `dist/vosk.js` sha256
  `29504515526e974f4cb053cf08811c4de5fb2a74007c0a5a957db50eaa8d5d0c`) and the
  small English model `vosk-model-small-en-us-0.15` (zip sha256
  `30f26242c4eb449f948e42cb302dd7a686cb29a3423a8367f99ff41780942498`), both
  served from this origin under `/static/lab/vosk/` with `Cache-Control:
  no-store`. The two binaries are not in git: `scripts/vosk/vendor.sh` fetches
  them (npm, GitHub, alphacephei.com) and fails on any hash mismatch, run by the
  `vosk` stage of the Dockerfile, with the pins in `web/lab_static/vosk/`
  (`SHA256SUMS`, `PROVENANCE`). Licences: `web/lab_static/licenses/vosk-browser.txt`.
  Only that page gets `'wasm-unsafe-eval' 'unsafe-eval'`, `worker-src blob:` and
  `microphone=(self)`; every other response keeps the global policies.

## Data

SQLite data lives in `data/lifeops.db` by default and is excluded from Git.
Migrations currently cover the base task/project/goal system, trackers, AI
roadmaps, quests, multiple roadmaps, courses, application settings, and manual
external work-item references.

Recurring task occurrences are calculated by services instead of being copied
into the task table. Per-date completion records preserve occurrence history.
Stable UUID, sync version, timestamp, and device fields prepare records for a
future client sync layer without implementing that layer today.

## Application timezone and local days

GYST has one application timezone, set by `GYST_TIMEZONE` and defaulting to
`America/Winnipeg` (GYST-VN-003). `internal/clock` is the only source of "now"
and of the local calendar day; `services.Service` embeds it, so `s.Now()`,
`s.Today()`, `s.TodayString()` and `s.Location()` are available everywhere a
service is.

- Every stored calendar day (`YYYY-MM-DD`: task due and occurrence dates,
  tracker and prayer check-ins, reminders, goal progress, learning blocks,
  the Health day) is the day in the application timezone, never the process
  (container, UTC) day.
- Prayer times, the Health day, the ICS feed and quick capture's
  Today/Tomorrow chips read the same clock. The prayer timezone in Settings is
  a read-only display of the application timezone; old `prayer.timezone`
  rows are ignored, not deleted.
- Browser-supplied dates must be canonical `YYYY-MM-DD`; a malformed value is
  rejected with HTTP 400 before anything is written. An empty value becomes
  the local Today where the form defines a default.
- `app.New` resolves the timezone before opening the database, so an invalid
  explicit `GYST_TIMEZONE` stops startup without creating or migrating it.
- Zones come only from GYST's pinned IANA database, `internal/tzdb` (Issue
  #193): a `zoneinfo.zip` built by `scripts/tzdb/update.sh` with Go's own
  recipe from a signed IANA release, with `PROVENANCE` pinning the release,
  source hashes and zip SHA-256. The host's `/usr/share/zoneinfo`,
  `$ZONEINFO` and the Go toolchain's copy are never used, so production, CI
  and developer machines compute the same local times, and the image needs
  no zone files. Manitoba is on permanent UTC-05 from 2026-11-01 (tzdb
  2026e); `clock.DefaultZoneProbes` and `lifeops tzinfo -check` fail on
  stale data. Refreshing it: [`runbooks/timezone-data.md`](runbooks/timezone-data.md).
- `internal/clock/guard_test.go` fails the build if code outside
  `internal/clock` and `internal/db` uses `time.Now`, `time.Local`,
  `time.LoadLocation` or the zone name, or derives a day from a `Now()` call
  without `.In(location)`. Deliberate instants carry `//gyst:instant <reason>`.

```mermaid
flowchart LR
    Env[GYST_TIMEZONE] --> Clock[internal/clock]
    TZDB[internal/tzdb: pinned IANA tzdb] --> Clock
    Clock --> Service[services.Service]
    Service --> Days[Tasks, trackers, prayer, Health, reminders, courses]
    Service --> Handlers[Handlers: date defaults and validation]
    Handlers --> Palette[Quick capture data-today / data-tomorrow]
```

Rows written before this change may carry the UTC day for evening entries;
their remediation is a separate decision (GYST-VN-011).

### Stored instants (GYST-VN-004)

- New instant columns are `TEXT NOT NULL` with no SQL default. The app writes
  them from `Clock.Now()` through `clock.FormatInstant`, which is always UTC
  with a fixed 9-digit fraction (`2026-09-27T14:03:00.000000000Z`, 30 chars).
  The fixed width keeps SQL TEXT comparison and `ORDER BY` chronological.
- Read them with `clock.ParseInstant` (RFC 3339, Z or numeric offset).
- Day buckets stay explicit local `YYYY-MM-DD` values (see above); never
  derive a day by slicing an instant string.
- Display goes through `Clock.InLocal`.
- A test (`internal/db/instant_guard_test.go`) fails if a migration added after
  `20261007010000_health_water.sql` uses `CURRENT_TIMESTAMP`, `CURRENT_DATE`,
  `CURRENT_TIME` or `'now'` in a date function.
- Legacy formats, not migrated: `CURRENT_TIMESTAMP` text (`YYYY-MM-DD HH:MM:SS`,
  no offset) in most tables including `health_water_log`,
  `health_coach_messages` and the checklist-food tables; RFC3339Nano (trimmed
  fraction) in `training_snapshots.synced_at` and the daily snapshot
  `last_synced_at`; the 9-digit layout in sessions and weight `measured_at`.

## External work references

Tasks, projects, and project missions can hold compact links to Jira, GitHub,
Slack, Linear, Asana, Notion, or another web system. The browser posts a URL and
summary to the handler; the external-link service validates and classifies the
URL without making a network request; the repository stores it in the additive
`external_links` table.

```mermaid
flowchart LR
    DetailPage[Task or project detail] --> LinkHandler[External-link handler]
    LinkHandler --> Classifier[URL validation and provider classification]
    Classifier --> ExternalLinks[(external_links)]
```

External links are context, not evidence. They are not stored in proof fields,
do not complete tasks or missions, and are absent from all XP and achievement
queries.

GitHub, Jira, and Slack links may refresh their stored title/status snapshots
through `internal/services/providers/`. Page rendering never performs remote
I/O. GitHub can use `GITHUB_TOKEN`; Jira requires `JIRA_EMAIL`,
`JIRA_API_TOKEN` and `JIRA_BASE_URL` (an https URL; credentials are sent only to
links on exactly that host, requests are built from it, and redirects are not
followed); Slack requires `SLACK_BOT_TOKEN`. Missing credentials leave
the manual snapshot unchanged.

## Calendar integration

Calendar output is an HTTP boundary over the existing project, course, and task
data. Detailed behavior and security decisions are documented in
`google-calendar-plan.md` and `calendar-course-integration.md`.

Calendar input from connected Google and Microsoft accounts is planned, not
built. The chosen calendars will be synced into a second SQLite file,
`data/sync.db`, which is not backed up. GYST writes event changes to the
provider first and then re-syncs, so the provider stays the source of truth.
The Secretary reads the synced copy and never holds a provider token. OAuth
client secrets are entered on the Integrations card in Settings and stored as
sealed `oauth_client` rows under the credential store's rules (see "Credential
store (GYST-201 K1)"), client IDs in plain form with the connection (only the
preview instance may read them from a Jay-only `0600` file); each account's
refresh token is an `integration_credentials` row, never kept in an
environment variable ([ADR 0017](adr/0017-integrations-foundation.md), pending;
09 §D.1 exception). Decisions: [19A](audit/vnext/19A_CONNECTED_DATA_DECISIONS.md);
design: [ADR 0002](adr/0002-secretary-reads-synced-store.md).

## Personal agents

Planned, not built: two personal agents, the Secretary and the Coach. They **reuse
GYST's existing services, SQLite, AI provider interface and tool layer; there is no
new agent framework**, service or database server. The pieces they reuse are
`internal/services/`, SQLite, the `Provider` interface in
`internal/healthcoach/provider.go` and the tool catalogue, freshness checks and
untrusted-text envelope in `internal/secretary/`. Decisions (GYST agents A1 to A13;
the plan is not in this repository):

| Plan ID | ADR |
|---|---|
| A1 | [0004 One agent engine, two identities](adr/0004-agents-one-engine-two-identities.md) |
| A2 | [0005 Durable jobs and safe side effects in SQLite](adr/0005-agents-durable-jobs-outbox.md) |
| A3 | [0006 Responsibilities, acknowledgement and resolution](adr/0006-agents-responsibilities.md) |
| A4 | [0007 Explicit action authorization](adr/0007-agents-action-authorization.md) |
| A5 | [0008 Credential isolation](adr/0008-agents-credential-isolation.md) |
| A6 | [0009 Prompt-injection defence](adr/0009-agents-prompt-injection.md) |
| A7 | [0010 Channels](adr/0010-agents-channels.md) |
| A8 | [0011 Conversational voice](adr/0011-agents-conversational-voice.md) |
| A9 | [0012 Model routing and budgets enforced before the call](adr/0012-agents-model-routing-budgets.md) |
| A10 | [0013 Secretary to CTO messages](adr/0013-agents-secretary-cto-bridge.md) |
| A11 | [0014 Quiet hours with exceptions](adr/0014-agents-quiet-hours.md) |
| A12 | [0015 The Secretary acts on GYST through services](adr/0015-agents-secretary-acts-through-services.md) |
| A13 | [0016 Integration health and Command Center events](adr/0016-agents-integration-health-cc-events.md) |

Where an ADR differs from a row of [19A](audit/vnext/19A_CONNECTED_DATA_DECISIONS.md)
or another decision record that is not marked superseded, the stricter rule holds, or
neither is built, until the owner rules on it; the rows are listed in 19A section 2.

## Prayer calculation

Prayer times are calculated locally in `internal/services/prayer.go` using solar
coordinates and the configured calculation method. Settings are read through
the existing `app_settings` repository; missing or invalid values fall back to
Winnipeg, ISNA, and Shafi defaults. The prayer timezone is the application
timezone (see above). The engine makes no network request and has
no cache table. Timezone conversion occurs after each astronomical event is
calculated in UTC, which preserves the correct offset on DST transition days.

## Deployment

Docker Compose runs the Go app on the private Compose network and Caddy on
HTTPS port 3443, published only on the host's Tailscale IPv4 address (not on LAN
or all interfaces); see docs/runbooks/tailnet-bind.md. Caddy terminates TLS and reverse-proxies to the private Compose
service. VAPID private keys, the Hevy and AI-provider API keys, the Health sync
token and link-provider tokens (GitHub, Jira, Slack) enter through environment
variables and are never written to `app_settings` or committed. An AI-provider
key may instead be saved in Settings, encrypted in `ai_settings`.

The app container has a Docker healthcheck (GYST-VN-016): every 30 s it runs
`/app/lifeops healthcheck`, which GETs `http://127.0.0.1:8080/healthz` with a
3 s timeout, follows no redirects and exits 0 only on HTTP 200 (the slim image
has no curl). Docker only marks the container unhealthy; it does not restart
it. Both containers use the `json-file` log driver capped at 10 MB x 5 files.

The app container runs as fixed UID/GID 10001 (GYST-111; `USER 10001:10001` in
the Dockerfile, no host account). It owns only `data/` (mode 700); the binary,
`web`, migrations and seeds stay root-owned and read-only to it. Compose and
Caddy set no `user:`. Runbook: docs/runbooks/non-root.md.

The root-scoped service worker caches the application shell and handles prayer
push payloads. `push_subscriptions` stores browser endpoints/keys, while the
unique `push_deliveries` key prevents duplicate sends across scheduler ticks and
restarts. Invalid or expired endpoints are removed on HTTP 404/410 responses.

## Browser security headers (GYST-VN-075)

`handlers.SecurityHeaders` wraps the root mux, so every response (pages, static
files, `/healthz`, `/api/*`, errors, redirects) carries `X-Frame-Options: DENY`,
`X-Content-Type-Options: nosniff`, `Referrer-Policy: same-origin`,
`Permissions-Policy` and the CSP. The CSP is sent as
`Content-Security-Policy-Report-Only` until enforced (one-line change to
`cspHeader` in `middleware.go`). `script-src` is `'self'` only, so templates
must not contain inline scripts or `on*=` attributes; use `data-autosubmit`,
`data-confirm` and `data-copy-target`, handled by delegated listeners in
`app.js` (a test scans the templates). `style-src` keeps `'unsafe-inline'`
because templates use `style=` attributes. There is no report endpoint yet.

## Login throttling (GYST-VN-006)

`POST /login` is throttled by `internal/authlimit` (no HTTP dependency), called
from `login()` in `internal/handlers/auth.go` after the same-origin, form-parse
and "password configured" checks and **before** the password is compared. A
refusal therefore never depends on whether the password was right.

```mermaid
flowchart LR
    Req[POST /login] --> Key[loginClient: bucket + key]
    Key --> Admit{Limiter.Admit}
    Admit -- refused --> R429[429 fixed message]
    Admit -- allowed --> Pw[VerifyPassword]
    Pw -- wrong --> Fail[Fail: 401 unchanged]
    Pw -- right --> OK[Succeed: session + 303]
```

**Limits (code constants in `authlimit.DefaultPolicy`; no environment
variables):**

| Layer | Rule |
|---|---|
| Per key | One password check in flight. After failure 1, 2, 3, 4 the next attempt is not admitted for 1 s, 2 s, 4 s, 8 s (a "not before" timestamp, never a sleep). The 5th failure inside 15 min blocks the key for 15 min. |
| Per ingress bucket (`public`, `tailnet`) | Once 50 failures are inside the last hour (in-flight attempts count), admissions must be at least 75 s apart. The gate applies to every login in that bucket, including the correct password. |
| Memory | At most 10,000 keys. Expired keys are pruned lazily (no goroutine). When full of blocked or in-flight keys, new keys are refused (fail closed). |

All windows are half-open: a failure counts while `now - window < t <= now`. A
success clears only its own key, never the bucket. Refused requests are not
counted and never extend a block. A refusal is HTTP 429 with the fixed text
"Too many sign-in attempts. Try again later." and no counts, times or
`Retry-After`. The 401 text is unchanged. A nil limiter fails closed.

**Client key.** The app only ever sees Caddy as its peer. Caddy replaces any
client `X-Forwarded-For` with its immediate peer (verified by probe P1 against
`caddy:2.10.2` with the committed Caddyfile), so the rightmost
`X-Forwarded-For` element is the address Caddy saw. `CF-Connecting-IP` passes
through Caddy unchanged on both sites, so it is trusted **only** when the
normalised `Host` is exactly `gyst.zaylolabs.com` (the public Caddy site).
Hosts ending in a `.ts.net` label use the tailnet bucket; every other or empty
Host is treated as public (fail safe). Keys: `pub|<cf ip>` (IPv6 grouped by
/64), `pub-peer|<ip>`, `ts|<ip>`, or `<bucket>|unknown` (one shared key per bucket). The key is for
rate limiting only, never authorisation.

**State is in memory and is lost on restart or deploy**, which gives an
attacker a fresh budget. This is accepted for a single process.

**If public sign-in is blocked, in order:**

1. An existing session keeps working. Throttling only affects new sign-ins.
2. Use the tailnet URL. It has its own buckets and its own (host-only) cookie.
3. Restart the container (resets all throttle state; needs host access).
4. `GYST_AUTH_DISABLED=1` is the emergency hatch (see
   `docs/tasks/A4-application-auth.md`; pages are then answered only on the
   recovery listener, see `docs/runbooks/auth-disabled-recovery.md`). Unset it
   immediately afterwards.

There is no bypass: no IP allowlist, header, cookie, query parameter or
tailnet exemption.

**Residuals (accepted, decision D1):**

- A container on the shared `proxy` Docker network, or a misconfigured Nginx
  Proxy Manager host pointed at `gyst-caddy:8081`, can forge `CF-Connecting-IP`.
  That can evade the per-client limit (still bounded by the bucket gate) or
  target a known IP for a 15-minute block. It is never an authentication
  bypass. Tracked through the dual-listener / network-hardening work (for
  example GYST-VN-073).
- Under a sustained attack the public gate never disengages, so new public
  sign-ins are effectively unavailable (use the recovery order above).
- Shared keys (`pub-peer`, `unknown`, and `ts` if tailnet source addresses are
  not preserved) mean one client's success resets the key for everyone on it.
- A refused attempt answers faster than a checked one (no bcrypt). That reveals
  only "throttled", never password correctness.
- Local development has no Caddy in front: the rightmost `X-Forwarded-For` is
  client-controlled there, and `localhost` classifies as public keyed by peer.
- Throttle logs carry only transitions (key blocked, gate engaged/disengaged,
  limiter missing), with IPs truncated to /24 (IPv4) or /48 (IPv6); a refused
  attempt writes no log line, so an attacker cannot grow the log. They go through
  the structured logger described in "Application logging" below. A wrong
  password that was actually checked writes one `login.failed` auth line.
  Audit rows (GYST-VN-007): every checked wrong password writes a
  `login.failed` row (bounded by the limiter); a refusal writes one
  `throttled` row per key per 15 minutes at most. See "Audit events".

## Application logging (GYST-VN-015)

The server logs JSON lines to stdout through `log/slog`. `app.Run` installs the
handler as the default, so the remaining `log.Printf` lines use the same format.
`app.New` never changes global logging; `Config.Logger` (nil means the default)
lets tests capture it.

- **Request id.** `handlers.RequestLog` wraps the session-protected handler
  (not `/healthz`, `/static/`, the manifest, the service worker or the
  favicon). Each request gets 16 hex characters from `crypto/rand`, returned in
  the `X-Request-Id` header and in error text as `Reference: <id>`. A client
  supplied `X-Request-Id` is ignored.
- **Errors.** `serverError(w, err)` answers 500 with "Something went wrong."
  plus the reference. The error goes to the middleware, which writes exactly
  one ERROR line per response that is a 5xx or carries an error: `time`,
  `level`, `msg`, `request_id`, `method`, `route`, `status`, `error` (capped at
  300 characters). 2xx and 3xx responses are not logged.
- **User-safe text.** Only a `services.UserError` (fixed text written in this
  repository) or a named sentinel may be shown to the browser. Anything else
  gets the generic message and the reference; the detail goes to the log only.
  Never wrap text from the database, the environment or a provider.
- **Route.** The `route` field is sanitised: numeric segments become `:id`,
  `/calendar/feed/<token>` becomes `/calendar/feed/:token`, and any segment that
  is not a short lowercase word becomes `:param`. The query string is never
  logged.
- **Auth events** (`msg: auth`): `login.succeeded` (INFO), `login.failed`
  (WARN, a checked wrong password), `logout` (INFO, only when a live session was
  revoked). Fields: `event`, `ingress`, `client` (/24 or /48 label) and
  `request_id`. Lockouts come from the throttle (`event: lockout`).
- **Provider failures** (`event: provider.failed`, WARN): Hevy with its fixed
  text; external links with the provider and a capped error; web push with the
  status and subscription id, never the endpoint URL; Health Coach with a fixed
  category only, because the vendor error can echo health values.
- **Never logged:** request or response bodies, form values, query strings,
  cookies, the `Authorization` header or any other header value, session tokens
  or hashes, environment values.
- **Panics (GYST-218).** A panic in a request answers 500 with the normal error
  text and reference (the styled page for a signed-in page view), from
  `RequestLog` or, for the routes outside it, the outer `PanicGuard`. The line
  (`request failed`) holds `request_id`, `method`, `route`, `status`,
  `panic_type` and `panic_at` (function, file base name, line); never the value,
  an error noted earlier, or the stack. Two places may hold request text, by
  decision: the path (no query) in the crash page's Try again and Go back
  links, and the path reduced to the route label in the log. After the answer
  started the line also has `aborted: true` and the connection is closed;
  `http.ErrAbortHandler` keeps its meaning and logs nothing. A panic in a
  background loop logs `background loop panicked` (`loop`, `panic_type`,
  `panic_at`) and restarts after 1 minute, doubling to at most 1 hour, back to
  1 minute after a run that lasted as long as its delay. A loop that returns
  before shutdown logs `background loop ended` once and is not restarted; push
  does this at every start without push config.
- **Not here:** log shipping, rotation (GYST-VN-016), a log viewer and 2xx
  access logs.

## Sessions

Sessions roll for 30 days from last use (`sessionLifetime`) but never past
90 days from creation (`sessionAbsoluteLifetime`, 10A D-S5): every write of
`expires_at` is `min(now+30d, created_at+90d)`, `CheckSession` refuses and
deletes a row once `now >= created_at+90d`, and the renewed cookie carries the
capped expiry. `created_at` is written from the service clock; older rows hold
the SQLite `YYYY-MM-DD HH:MM:SS` UTC default and are read as such. An
unparseable `created_at` makes the check return an error, which the middleware
treats as unauthenticated (fail closed). Lapsed rows are
removed by `Service.RunSessionSweeper`, started in `app.New` on the context
`App.Close` cancels: one sweep at start, then hourly. The cutoff is the
service clock (`s.Now`), the DELETE is scoped to `expires_at <= now`, and the
log line carries only a count. Validation never depends on the sweep.

Two things end every session at once (GYST-VN-078), both through
`Repository.DeleteAllSessions`. **Sign out everywhere** is
`POST /settings/sessions/revoke-all` (Settings, Security): behind the session
guard and the same-origin guard (`postGuard`), never auth-exempt, GET is 405.
It clears the browser's cookie, redirects 303 to `/login`, logs `session.revoked_all`
with reason `user` and a count, and writes a `session.revoked_all` audit row (actor
`human`, no token or hash). **Password change:** `app.New` calls
`Service.RevokeSessionsOnPasswordChange` after the timezone is set and before any
goroutine or listener. It compares a fingerprint (hex SHA-256 of a fixed prefix plus
the trimmed hash) with `app_settings` key `auth.password_fingerprint`. Stored and
different: delete all sessions, then store the new value, log
`SECURITY: GYST_PASSWORD_HASH changed; session.revoked_all, N sessions` and write an
audit row (actor `system`). Nothing stored (first start): record it, sign nobody out.
An empty hash has its own fingerprint, so removing the hash revokes. Any error stops
startup (fail closed). The fingerprint is never logged or rendered.

## Password hashing (GYST-VN-080)

Every password hash comes from `services.HashPassword` at bcrypt cost 12
(`services.PasswordHashCost`), used by `lifeops passwordhash`,
`lifeops -passwordhash` and `cmd/passwordhash`. Verification reads the cost from
the stored hash, so older hashes keep working until regenerated.

## Audit events (GYST-VN-005)

`audit_events` (migration `20261010010000_audit_events.sql`) is a minimal
append-only store from `docs/audit/vnext/09_SECURITY_FOUNDATION.md` section M.
Sign-in and sign-out write to it (GYST-VN-007, below); there is no UI,
retention or export (GYST-115).

Columns: `id`, `at`, `actor_type`, `actor_ref`, `ingress`, `action`,
`target_ref`, `outcome`, `detail`, `request_id`. `at` is written by the app as
`clock.FormatInstant(Clock.Now())` (30 chars, UTC, `Z`); there is no SQL
default. SQL CHECKs fix `at`'s shape, the enums (`actor_type` human | machine |
system; `ingress` public | tailnet | internal | job; `outcome` success | denied |
failed) and the length limits (action 1-64, actor_ref 120, target_ref 200,
detail 200, request_id 32). There are no foreign keys.

The saved-food edit page is `GET`/`POST /health/foods/saved/{id}` (GYST-241,
`internal/handlers/food_saved.go`): same-origin and 8 KiB limits from
`postGuard`, a 404 for any row that is not the owner's current photo food, and a
409 for a page that is out of date; it is a different route and table from
`/health/foods/{id}` (My foods, `health_foods`).

The only writer is `Service.RecordAudit` (`internal/services/audit.go`). It
rejects anything outside the Go action allowlist (`login.failed`,
`login.succeeded`, `logout`, `session.revoked_all`, `reauth.succeeded`,
`reauth.failed`, `access.denied`, `health.sync_refused`, `nutrition.meal.create`,
`nutrition.meal.update`, `nutrition.meal.archive`, `nutrition.food.update`,
`nutrition.food.archive`) with `ErrAuditInvalid` and writes nothing. The two
`nutrition.food.*` rows (GYST-241, the saved-food edit page) have target
`food:<row id>` (the row that is current after the write) and the fixed details
"saved food changed", "saved food made inactive" and "saved food made active":
never a name or a value. One post that changes values and Status writes both. The three `nutrition.meal.*` rows (Issue #207) are written after
the change commits, with a fixed `detail` word ("item added", "amount changed",
"item removed", "item restored") and target `meal:<id>`: never a food name, an
amount or a nutrient value. A repeated idempotency key writes no row.
`actor_ref` and `target_ref` allow only `[A-Za-z0-9:._/#@+-]`; `request_id`
only `[a-f0-9]`. `agent.*`, `github.*` and `server.*` actions are owned by
Command Center and are not added here; `automation.*` is not added yet. A new
action is a one-line allowlist change, no migration.

`detail` is sanitised in this order: control, format (zero-width, bidi
override) and other non-graphic characters are removed from what is stored.
For matching only, the text is also percent-decoded once (each valid `%XX`
is decoded even if the text holds a stray or invalid `%`), fullwidth forms
(U+FF01-U+FF5E) are folded to ASCII and it is lower-cased. The whole detail is
replaced by `redacted` if the matching form contains password, passwd, pwd,
secret, token, bearer, basic, authorization, cookie, set-cookie, session,
gyst_session, api_key, api-key, apikey, x-api-key, private_key, private-key or
a bcrypt prefix, or if it has a secret-looking value shape: a run of 32 or more
characters from `[A-Za-z0-9+/=_.-]`, a JWT (`eyJ` in any case), a `sk-`, `ghp_`, `gho_`,
`github_pat_` or `xox[abp]-` prefix, a bcrypt hash or 40+ hex digits. Otherwise
it is cut to 200 runes. This is a best-effort filter, not a guarantee: callers
should still pass only short fixed reasons, never raw input.
`SessionActorRef` gives `session:` plus the first 8 hex characters of the
stored token hash. **Never logged (09 section M):** passwords, tokens (only
credential names and ids), cookie values, environment values, request bodies,
raw command output, log contents.

Write-failure rule: the insert ignores request cancellation. Callers log a
failed `RecordAudit` and continue; an audit failure never changes an auth
decision.

Rollback: deploy the older binary and leave the table, index and
`schema_migrations` row in place. The old binary ignores the table. Since
GYST-202 R0 (`migrations/20261231100000_run_clock.sql`) the table also carries
triggers, and they stay in force under any older binary: no audit row can be
updated, replaced, or stored with an id of 0 or less, and every insert reads
`run_marks` (so does every Coach message). If `run_marks` is lost, every audit
insert and every Coach message fails. That includes every `RecordAuditTx` action
(approvals, mail send, Secretary confirm), not only agents: it fails closed
(GYST-369 L1). The counter's step adds at most 900 s per statement, not per unit
of time, so code with SQL write access could raise it in a loop; no agent tool
may run raw SQL (GYST-369 L2). Repair it with
`docs/runbooks/run-marks-repair.sql` (below). A binary from before R0 does not
tick the counter and prunes by date alone, as it did; the counter stands still
while it runs, which only makes deletion later after the next upgrade.

### Retention (GYST-VN-084, GYST-202 R0)

`Service.PruneAuditAtStart` (synchronous, in `internal/app/app.go`) prunes
once at startup, then `go Service.RunAuditPruneLoop` repeats every 24 hours
until `App.Close` cancels it. Security rows (every action not in
`lifecycleActions`) are kept 365 days, lifecycle rows 180 days;
`lifecycleActions` is empty today, so only the 365-day rule runs. A day is 24
hours, so a calendar year with a leap day is one day longer than the rule.

The age of a row is not taken from the wall clock alone (GYST-202 R0, migration
`20261231100000_run_clock.sql`):

- `run_clock` holds one counter: the seconds the app has run, summed from
  monotonic differences inside one process (`clock.Monotonic`), never from the
  wall clock. The app ticks it once at start, before the first prune, then every
  5 minutes. One tick adds at most 15 minutes (a trigger enforces it), so a
  suspended host or a stopped process can't push it ahead. Each write changes a
  random nonce, and a process adds its time only if the nonce is the one it saw
  last, so two processes on one file never count the same time.
- `run_marks` records, at most once per counted day, the highest `audit_events`
  and `health_coach_messages` id together with the counter at that moment. A
  row stored later under an id a mark already covers lowers that mark.
- A row goes when the counter has grown by its retention since a mark covered
  its id, or by the retention less 7 days while `at` is also past the date
  cutoff. Under any wall clock error a row therefore goes at most 7 days (8
  with a day's mark spacing) early; a date that is garbage, empty or in the
  future goes by the counter alone at the full retention.
- Later only: by downtime, a suspended host, a restore, a counter that can't
  be read, and restarts. There is no tick at shutdown (the server has no
  signal handling, so a stop never reaches `App.Close`): each restart loses up
  to 5 minutes, and a process that restarts more often than every 5 minutes
  never counts at all.
- No credit for rows from before R0: every row that exists when R0 first starts
  gets the first mark, so the prune deletes nothing for about 173 days
  (lifecycle, 180 less 7) and about 358 days (security, 365 less 7) after R0
  first starts.
- With no usable counter (row missing, doubled or not an integer) nothing is
  deleted and the run logs one ERROR; a lost counter row comes back on the next
  tick no higher than the newest mark.

The old clock-jump guard stays in front: the cutoff of the shortest retention
in use is compared with the newest row, and if it is later (a clock far in the
future) the whole run is skipped before any DELETE and logs one ERROR; an empty
table is a no-op. A row exactly at the cutoff is kept.

Deletes run in batches of 2,000 ids, one write transaction each. A writer that
goes through the write queue (GYST-207) gets a turn after a batch or two. The
sign-in and other audit rows (`InsertAuditEvent`) run through that queue too
(GYST-369 L5): a bare insert waited only on SQLite's unordered busy timer and
could lose a row to SQLITE_BUSY between two batches. The worst-case audit
write wait is about 15 s (10 s in the queue plus the 5 s `busy_timeout`); past
the queue deadline the insert returns `ErrWriteQueueTimeout` and writes
nothing, and `RecordAudit` logs and carries on by design
(`internal/services/audit.go:251-252`). Each run logs one INFO line
with `deleted_security` and `deleted_lifecycle` counts only; a failure logs one
ERROR line and the next tick retries. Backups include `audit_events`, so pruned
rows can still exist in older backups until those backups are deleted (nothing
on this server deletes them).

Settings > Data > Running time shows the counted time and when it last moved,
warns "Stopped" when it has not grown for a day of running time, and says "Not
readable" when the last tick failed; otherwise the rule would fail late and
silently.

Repair of a lost or damaged `run_marks`: with the app stopped (restore.md B3),
`sudo sqlite3 -bail <data folder>/lifeops.db < docs/runbooks/run-marks-repair.sql`,
then start the app and check the Running time row. The file puts the table back
empty with the migration's own table, indexes and triggers
(`TestRunMarksRepairStep` runs it). Empty marks are late, never early. The
migration's header points at this file too; the table is not restored from a backup, because a backup's marks are right only for that file's
own ids. A full restore of the database (restore.md) is also consistent.

### Sign-in and sign-out rows (GYST-VN-007)

`login`/`logout` in `internal/handlers/auth.go` call `Handler.audit`
(`auth_audit.go`) after the decision and before the response; no response
depends on the write. A failed write logs one ERROR `audit write failed` with
`action` and `request_id` only and the login or logout carries on.

| Event | actor_ref | outcome | detail |
|---|---|---|---|
| Wrong password (checked) | `client:<label>` | failed | `wrong-credentials` |
| Throttled refusal | `client:<label>` | denied | `throttled` |
| Sign-in | `SessionActorRef(new token)` | success | empty |
| Sign-out of a live session | `SessionActorRef(cookie token)` | success | empty |

`<label>` is the /24 (IPv4) or /48 (IPv6) from `logLabel`, never the full
address. `target_ref` is the fixed `account:owner` (GYST has no username) and
`ingress` is `public` or `tailnet`. The wrong-password detail is not
`wrong-password` because the `detail` filter redacts the word "password".
The 403 cross-site, 400 unreadable form and 503 no-password paths write
nothing. A logout with no cookie or an unknown token writes nothing.

Throttled refusals cost an attacker no bcrypt, so they are recorded at most
once per (bucket, key) per 15 minutes (`authlimit.DefaultPolicy.KeyBlock`) on
the app clock, by an in-memory gate of at most 1,000 keys. When full it drops
expired keys; if still full the row is skipped (the limiter's lockout log line
still records the attack). Like the throttle state, the gate is lost on
restart. A throttled refusal writes no auth log line, as before; the other
rows each have one auth line with the same `request_id`.

## Automation events (GYST-VN-110)

n8n reports workflow runs to `POST /api/automation/events`. The endpoint
records and derives status; it never acts on an event and never returns
stored data.

**Contract.** Bearer token `GYST_N8N_EVENT_TOKEN` (compared as SHA-256 digests,
constant time). JSON object, at most 16 KiB, unknown fields rejected:
`event_id` (1-128 printable ASCII), `workflow_id` (1-64 of `A-Za-z0-9_-`),
`status` (`started`, `succeeded`, `failed`), `occurred_at` (RFC 3339, within
5 minutes of server time in either direction), optional `error_summary`
(control characters stripped, 200 runes). Responses: `200 {"status":"applied"}`,
`200 {"status":"duplicate"}` (same `event_id`, nothing changes),
`202 {"status":"ignored"}` (workflow not registered, nothing stored), `400`,
`401` with `WWW-Authenticate: Bearer` (missing or wrong bearer, the Health
token, or a session cookie alone), `405`, `413`, `415`, `429` (more than 60
events a minute, fixed window). The Health token does not work here and this
token does not work on `/api/health/sync`.

**Fails closed.** The endpoint answers `503 ... not configured` unless
`GYST_N8N_EVENT_TOKEN` is at least 32 bytes and differs from
`GYST_HEALTH_SYNC_TOKEN`, and `GYST_N8N_WORKFLOWS` parses. The list is
`id:name,id:name`; a bad id, a missing name, a repeated id or an empty list
disables the endpoint. Startup logs the name of the offending variable only.
`GYST_N8N_URL` is carried for later display and unused now.

**Token handling.** `config.Load` reads the three `GYST_N8N_*` settings; the token is shown only as CONFIGURED, INVALID or NOT CONFIGURED. Generate the token with `openssl rand -hex 32`; a token
containing whitespace also disables the endpoint (it could never match a
bearer header). n8n posts over https only, never plain http. The server's
settings file holding the token must be mode 0600 before the token goes in.

**Storage.** Table `automation_events`; `event_id` is the primary key, which is
the deduplication; with the 5 minute window it replaces the dropped
`processed_events` store (VN-083) for this source. Rows older than 30 days are
deleted when a new event is stored (best effort: a failed prune is logged and
the event still counts as stored; `occurred_at` is indexed for it). Instants
are stored as fixed-width UTC text with nine fractional digits, so sub-second
order is kept. State per workflow is derived on read from
`occurred_at`, never arrival order. Events at the same `occurred_at` order
as: finishes after starts, a failure after a success, then `event_id`
ascending, independent of delivery order. States: Failed, Running (a start in the last 2
hours with no later finish), Healthy, or No events. Consecutive failures: 1 or
2 is a warning, 3 or more is critical. No Attention items are created; the
future Attention service (VN-066) and the GYST-132 view read these statuses.

**Reachability (deviation from 09 section F.1).** 09 put n8n ingress on an
internal-only network. That listener (VN-073) is dropped, so Jay decided on
2026-10-11 that events arrive on the public hostname, protected by the bearer
alone, like Health sync. The session middleware exempts exactly
`/api/automation/events`. If Cloudflare Access is added later (D-S1), this
path joins its bypass inventory. Dropped dependencies, replaced as above:
VN-073 (internal listener), VN-081 (machine credentials: one env token),
VN-083 (idempotency store), VN-067 (Attention storage).

**Audit.** Until the audit service covers machine ingress, an ignored event
writes one sanitised log line (`automation.ignored`, workflow id and request id
only; never the body, token or error summary).

## Jobs and outbox (GYST-200)

A small job engine inside the Go binary and the SQLite file: no new service.
Tables `jobs`, `job_effects`, `job_webhook_events`, `job_state` (migration
`20261221100000_jobs.sql`). Rows hold code words, ids, hashes, counters and
instants only, never a title, text, address, amount, key or provider error text.

- **Job states:** ready, running (token and 30 s lease, renewed every 10 s),
  done, failed, unknown, held, expired. A claim, and only a claim, adds an
  attempt. The database refuses a step that is not on the list (triggers; a test
  drops each one and a case turns red).
- **External effects are at most once.** An effect is committed as `sending`,
  then its number is written to `data/jobs.mark` (temp file, fsync, rename,
  folder fsync, under a flock), then the adapter gets a single-use `Permit`
  (package `jobpermit`) and calls the provider. A crash, timeout, 3xx/4xx/5xx,
  reset or cancel after that leaves `unknown`. An unknown effect is asked of the
  provider if the adapter has a query (at 1, 5, 30 minutes, then each six-hour
  slot for 24 hours; the runner's tick makes a query job when one is due, so the
  1, 5 and 30 minute checks do not wait for a slot), else only listed. It is never sent again blind. Only
  `not_connected` (nothing left the machine) allows one new attempt with the
  same client key. Unknown beats expired, failed and the try limit.
- **Restore.** The start check reads the mark file under its flock, then the
  database, and holds once when the file is ahead, belongs to another database
  or a settled send sits above it. A missing or foreign-folder file closes
  sends (DB-only work still runs) until `lifeops jobs adopt`. The file also
  records the inodes of its lock file and folder, so a copy of the folder
  opens closed. Limits: a freed inode number can be reused (tmpfs), and an
  in-place folder or VM rollback is only caught by the runbook step
  (docs/runbooks/restore.md Part E).
- **Failures.** A reported error or panic is a failure: retry after 1 m, 5 m,
  30 m, 2 h, 6 h, the sixth ends the job. A lost lease is not a failure; it is
  counted as an attempt, spaced 10 minutes from the 20th and failed at the 50th.
- **Writers.** The engine writes only through `immediateTx` (the GYST-207 FIFO).
  Plain `Exec` writers and a second process stay outside the FIFO; the 60 s
  claim bound holds while the service is the only steady writer and its
  transactions stay at 200 ms or less. A write transaction that holds the lock
  longer is logged (`db.slow_tx`, fixed text and a millisecond count, never SQL).
- **Lanes (J2).** `critical` (4 workers), `normal` (2) and `ai` (2) claim only
  their own jobs and only kinds this binary registered; a tick is 5 s. The lane
  code imports no AI, meter or HTTP client package (a test scans the imports),
  so a critical notification goes out while every AI worker is blocked. A
  kind has a maximum run time (push 30 s, AI 2 min, sync and steps 5 min):
  the context is cancelled, renewal stops, the lease ends 30 s later. A worker
  whose code ignores the cancel is replaced once, logged and counted. A panic in
  the scheduler or a worker is logged (type and place only) and that goroutine
  starts again after a second. `Close`
  returns within 5 s. Lanes start only after the listener is bound
  (`net.Listen`, `App.Start`, `Serve`) and only while the process holds
  `data/jobs.run.lock`; a subcommand or a taken port starts none.
- **Six-hour job (J2).** Slots 00, 06, 12 and 18 in the application zone; the
  key is the civil date and hour. After downtime only the newest missed slot is
  made, once, with the number it stands in for; the slot's end and its three
  steps (effect checks, training sync, stored-data freshness) commit together.
  It sends no message and reads no mail. Finished jobs are pruned daily (done and
  expired after 30 days, failed after 180, webhook ids after 30; open, unknown
  and held rows and the newest slot stay).
- **Push adapter (J4).** `jobs_push.go` is an adapter for web push on the
  engine: one job and one effect per message and device, no redirect, 10 s
  timeout, no idempotency header, 2xx sent, 404 and 410 `rejected`, every other
  status, timeout, reset or cancel unknown, `not_connected` only when the HTTP
  trace shows a connection was asked for and none came. It has no query, so an
  unknown push is only listed. It is tested on a loopback server and is NOT
  wired into the app (Jay's R1 A: no live critical kind until he sets the daily
  limit). Today's prayer push (`push.go`) is unchanged (R2 A) and is not covered
  by c2, c4 or c5.
- **Not here:** a route for the webhook inbox (J3 is
  the function only, and needs an age limit before its first route), the pause
  switch, the credential store, mail, calendar and Slack adapters. The admin
  list is `/settings/jobs` (J5).

## Mail send engine (GYST-322)

The Secretary only drafts a mail (`propose_mail`, recipients must be in Jay's own question). A send lives in `lifeops.db` (`approval_requests`, `audit_events`), never in the sync cache.

- Confirm needs the GYST password checked in the same request (the handler sets `Actor.PasswordChecked` after the login throttle); the row then moves `pending -> applying` with `send_after = now + 20 s` (`approvals.Deferred`). Cancel works until `send_after`.
- A separate worker (`Service.RunMailWorker`, outside jobs and assistant turns) makes the one guarded `UPDATE ... SET attempt_at` (`StampSendAttemptTx`), commits, and only then calls `MailSender` once. It never retries: an accepted send is `applied`, a definite refusal `failed`, anything else stays `applying` with `attempt_at` ("not known whether sent").
- A row confirmed before this process started and not yet attempted is never sent on its own; the card asks again.
- Limits: 10 sends an hour, 30 a day, 5 new addresses a day (rolling windows, counted on attempts; new addresses by keyed HMAC in `mail_send_addresses`, key in a 0600 file beside the database, never the environment). Body up to 3000 bytes, plain text; the canonical payload must fit the row's 4096-byte CHECK.
- Audit: one `zoho.mail.send` row per decision or attempt, detail `result=<sent|refused|unknown|changed|gate_off|cap> recipients=<n>`; never an address, subject, body, credential or host.
- **Transport (GYST-325).** `internal/providers/zohosend` makes the two Zoho Mail API calls and holds no credential: one `GET /api/accounts` and one plain-text (`mailFormat` set to `plaintext`) `POST /api/accounts/{accountId}/messages` to exactly one recipient, accepting 200 or 201, through the scoped client with `ZohoMailSendProfile` (exactly those two operations, fixed Canadian host, no query names, no redirects). TLS is Go's default verification with the system roots; `internal/guard/tls_verify_test.go` fails on any `InsecureSkipVerify`, `tls.Config` or `TLSClientConfig` in production code. The credential is the existing `zoho_mail` refresh row of the `company` account in the credential vault: no new credential, environment name or migration.
- The sender (`services.ZohoMailSender`) sends only from the mailbox whose account id, read from Zoho's own accounts answer, has the HMAC stored as the company account's `external_ref`; `fromAddress` is that answer's primary address and never comes from the payload. Everything before the POST is a definite refusal; a failure at or after the POST is "unknown" unless the scoped client stopped the request before it left. The access value never leaves the transport; no body of a request or answer is logged or stored.
- The gate (`ZohoMailSender.Allowed`) is open only while the grant is on, the company account has a live sign-in that is not asking to reconnect or missing a permission, and its `write_mode` is `ask`. Settings > Integrations sets it (`POST /settings/integrations/write`, password on that request, `ask` refused on the public address, one `integration.permission.set` audit row). A connect that swaps the account behind the label puts it back to `off`. `app.New` builds the OAuth connector before `handlers.New` so the mail kind is registered.

## Designed for later

The data model supports a future mobile sync client. AI roadmap and quest logic
is kept in services and repositories; a future coding-agent execution subsystem
should remain separate from the LifeOps task/project domain and communicate
through a provider/session boundary.

## Health dashboard foundation (Milestone 1)

The shared shell uses Today, Projects (linking to Galaxy), Health, Courses, and
More. On mobile these become a persistent bottom bar with safe-area padding;
desktop keeps header navigation. Add and command search stay in the header.
All existing routes remain available, including project lists and roadmaps.

Health is still rendered by the existing handler and repository queries for
habits, goals, and tasks. Its new summary cards contain explicitly labeled
static samples and empty states, with no health records or schema additions.
`health.js` only switches presentation periods; it makes no requests and saves
nothing. Nutrition and Training link to preview cards, Progress and Plan to
empty-state sections. Meal and workout actions are disabled until implemented.
Milestone 2 replaces the Plan link with `/health/plan`; Summary samples remain unchanged.

## Health Core (Milestone 2)

```mermaid
flowchart TD
    Shortcut[Apple Shortcut - future M3] --> API[POST /api/health/sync]
    API --> Auth[Bearer authentication and JSON validation]
    Auth --> Health[Health service]
    Plan[Server-rendered /health/plan] --> Health
    Health --> Repository[Health repository]
    Repository --> SQLite[(SQLite)]
```

`internal/models/health.go`, `internal/repository/health.go`, and
`internal/services/health.go` contain the Health domain. Migration
`018_health_core.sql` only creates four tables and their indexes: `health_cycles`,
`daily_health_snapshots`, `health_weight_entries`, and `health_sync_states`.
It changes no existing application rows or tables and seeds no health records.

`health_api.go` handles only `/api/health/*`; push API routing is unchanged.
`GYST_HEALTH_SYNC_TOKEN` is injected through app configuration and required for
both reads and writes. Fixed-length SHA-256 digests are compared in constant
time. Tokens never enter templates. API responses use `no-store`; the service
worker bypasses Health APIs, authenticated requests, and the plan page.

Sync uses an atomic partial upsert and a transaction covering snapshot plus sync
state. Omitted or null metrics preserve existing values; explicit zero replaces
them. Steps from Watch and phone are stored separately. The service validates
cycles and overlap, backed by conditional SQL writes that prevent races.
`/health/plan` uses the existing private web-app access model, with cross-site
browser POST rejection. It does not require or expose the API token.

Observed energy is deterministic arithmetic on received metrics. No projections,
step-to-calorie calculations, or extra workout calories are introduced. Health
Summary remains the M1 preview. See [the contract](HEALTH_CORE.md) for details.

## AI provider settings (GYST-169, Issue #218)

`ai_settings` (one row) holds the provider, the chat and photo model names, and
the API key as AES-256-GCM ciphertext and nonce. The provider is the AAD, so a
ciphertext can't be moved to another provider. The 32-byte data key lives in
`ai_settings.key` beside the SQLite file (a regular file, never a link, 0600,
owned by the server's user, UID 10001 in Docker; created O_EXCL on first save, the
file and folder fsynced), not in the database, so backups carry ciphertext only. `Handler.coach()`
resolves the Coach provider on each request: the environment (`Handler.Coach`,
`AIEnvManaged`) wins, otherwise `Service.AIEffective()` decrypts the saved key.
Save and remove go through `POST /settings/ai` with the password re-entered,
the same-origin guard, a 16 KB body cap and the sign-in throttle. Details and
the restore steps are in `docs/HEALTH_COACH.md`.

## Credential store (GYST-201 K1)

Tokens GYST stores for integrations (OAuth refresh tokens, later the AI
key) live in `integration_credentials`, with one
`integration_gates` row per integration (state `on` or `revoked`, an epoch that
only goes up by one). Rows are never deleted. Server tokens that stay in the
environment (Hevy, GitHub, Jira, Slack, push) have no kind and can't be rows.

OAuth client secrets (rule from [ADR 0017](adr/0017-integrations-foundation.md),
pending, and the 09 §D.1 exception; replaces "client secrets stay in the
environment"): kind `oauth_client`, sealed with `sealbox` under the same key-file,
associated-data and gate rules, on their own `<grant>_client` gate so a grant
revoke leaves them. The merged kind CHECK allows only `oauth_refresh` and
`ai_key`, so GYST-277 adds them in an additive sibling table; until then none is
stored. Only the preview may read a client pair from a Jay-only `0600` file.

- **One key file per credential:** `data/credentials/<integration>.<key_id>.key`,
  32 random bytes, 0600, `O_EXCL`, the file and then the folder fsynced before
  the row commits. The folder is 0700, ours, not a link. The key is never in
  the database, a backup, the image, the environment or the repo, so a backup
  holds ciphertext without a key. Missing, short, loose, linked or wrong key, a
  changed blob or row, a loose folder: fail closed ("Connect again"); a key is
  never made for a row that exists.
- **Sealing:** AES-256-GCM (`internal/sealbox`, stdlib only), random 12-byte
  nonce per seal, associated data = length-prefixed `gyst:credential:v1`, uid,
  integration, kind, account, scope profile, key id, then the generation. A
  `sealbox.Secret` prints `[redacted]` through fmt, JSON, slog and errors;
  only four production files may call `Reveal` (`TestOnlyTheStoreRevealsASecret`,
  `internal/guard/secret_guard_test.go`): `sealbox/sealbox.go`,
  `services/credentials.go` (seal and rotate), `services/scoped_transport.go`
  (attaches the token to an allowed request) and `services/ai_key_move.go`
  (`aiKeyText`, the saved AI key handed to the provider client).
- **Revoke is final** because deleting the key file is final: the gate
  statement clears every ciphertext of the integration in SQL (trigger), and
  every key file named for that integration is then deleted by name
  (`RemoveKeyFilesOf`). A later restore of an older database brings back
  ciphertext with no key. Not covered: a copy of the whole data folder taken
  earlier, and disk remnants. Only the provider's own revoke ends those.
- **Refresh** commits generation +1 under the same key before the new access
  token is used; zero rows updated (a revoke or another writer won) drops it.
  **Rotation** re-seals under a new key file, then deletes the old one; run it
  with the server stopped.
- **Built after K1:** the gate, markers, scoped transport and revoke service
  (K2, next section), the Settings page (K3), the job engine's gate (K4) and the
  AI key move (K5). The AI key's own file (`ai_settings.key`) shares the file
  rules of `internal/sealbox`.

### The gate, the markers and the scoped transport (GYST-201 K2)

An integration may make a request only while ALL hold, read fresh each time
(`Integrations.Allowed`): its `integration_gates` row says `on`; its marker file
`data/credentials/<integration>.revoked` does not exist (a restored older
database can say `on` again, a file outside the database can't be restored by a
backup); no in-process latch is set; and, while it holds stored credentials, the
key folder is trusted. Any read error refuses (fail closed). `Revoked` is the
narrower question: true only for a real revoke (latch, marker or a `revoked`
row), and a failed read is an error, never a verdict.

`Revoke` order: latch and cancel the tracked requests, write and fsync the
marker, ONE transaction (gate row, credential rows, audit row), then delete the
key files. A step that fails leaves access off and the revoke pending;
`RetryPending` (every 5 s, and at start) finishes it. The provider is never told
(provider revoke stays off until a provider's page and a test show it ends no
other grant). Turning on again commits the gate change first, removes the marker
after, clears the latch last, and re-opens nothing that was ended.

The scoped transport (`ScopedTransport`) is the client that attaches a stored
token to a request for the integrations on it (Hevy today). The one other place
a stored token leaves its `Secret` type is the AI key: `aiKeyText` hands the
saved key (kind `ai_key` only) to the AI provider client through `AIEffective`,
after the gate was asked. The scoped transport matches the request against a fixed list of operations (method,
host, path template, query keys, header) per integration, tracks the request
BEFORE it reads the gate (so a revoke between the two cancels it), follows no
redirect, and fails when its integration is empty or not in the registry. No
profile may name a send scope or an app password.

### Jobs of a switched-off integration (GYST-201 K4)

A job kind may name one integration (`JobKind.Integration`; a code map, so the
jobs table has no new column). The engine accepts such a kind only when it has
the gate (`SetIntegrations`) and the name is in the registry. The gate is read at
five places: the claim (a closed kind is not claimed), the start of `Process`,
before each send, at every lease renewal (only a real revoke cancels the work
and stops renewing; a failed read keeps renewing), and in `Permit.Use`
(`ErrTooLate`). Reconciliation of effects in
doubt asks a provider only while the adapter's integration is on, and does not
count the check meanwhile.

The jobs end in a SECOND transaction, never inside the revoke (`EndJobsOfKinds`,
run by `Revoke` after the gate commit, again by `RetryPending`, and before every
claim for any integration that is really revoked, which also covers a revoke made
by another process or a restored database). It sets ready, retry-waiting and
idle running jobs to `held` (code `gate_closed`), their planned effects to
`not_sent` `held` (the effect table's SQL allows only expired, cancelled or held
there), and a running job whose effect is already unknown to `unknown`. A running
job with an effect `sending` is left alone: it loses renewal, its lease ends
within one lease (30 s), and recovery makes the effect `unknown`; it is never
sent again. A gate read that FAILS refuses the claim but ends nothing: only
`Revoked` true ends jobs, so a disk hiccup can't throw away a live integration's
work. A claimed job that meets a failed read at the start of `Process` or between
effects goes back to `ready`, due one 5 s tick later, with no failure counted
(`ReleaseJob`); the claim's own +1 on `attempts` stays. Held jobs stay held after Turn on again.

### The AI key in the store, and the credentials command (GYST-201 K5)

The saved AI key is one `ai_key` row per provider (the integration is the
provider name, the account is empty). `ai_settings` keeps only the provider and
the two model names. At start `Service.MoveAIKey` moves a key saved by an older
binary: open the old ciphertext in memory, write and fsync the new key file,
then in ONE transaction insert the new row and NULL the old columns, then delete
`ai_settings.key`. A crash before the transaction leaves the old copy working;
after it, the new row works and the next start deletes the old file. A revoke
marker or a revoked gate wins: nothing is copied and the old columns are
cleared. A key that can't be opened (file missing or damaged) is left alone and
Settings says it can't be read. An older binary after the move shows AI off and
asks for the key again.

Reading the key: the Settings page asks only whether a row exists and its saved
date (`hasStoredAIKey`, `aiKeyOpen`, which asks the gate first and refuses a
switched-off provider). The key text leaves the `Secret` type in one place,
`aiKeyText` in `ai_key_move.go`, on its way to the provider client through
`AIEffective`.

Remove deletes the row and its key file but does not touch the gate; Revoke is
the final step. `lifeops credentials list` shows gate state, marker and the
count of stored credentials (no secret, read-only). `lifeops credentials rotate
<integration>` re-seals each active credential under a new key file; it takes an
exclusive lock that the running server holds shared, so it refuses while the
server runs, and it refuses a revoked integration.
