# Google Calendar Integration — Plan

Status: **ICS export shipped; OAuth not built.** This documents what works today
and the staged path to deeper Google integration. No Google OAuth, secrets, or
third-party SDK is added in this pass.

## What works now (shipped)

GYST exports every dated item as a standard iCalendar feed:

| Route | Contents |
|-------|----------|
| `/calendar.ics` | Unified: everything below |
| `/courses/calendar.ics` | All course learning blocks |
| `/courses/{id}/calendar.ics` | One course |
| `/projects/calendar.ics` | Project target dates, task due dates, mission-item due dates, roadmap milestone due dates |

**Deadline sources in the unified feed** (every model that carries a date):
- Course learning blocks / deadlines — `block-<uuid>@gyst`
- Project target dates — `project-<uuid>@gyst`
- One-time task due dates — `task-<uuid>@gyst`
- Project mission-item due dates — `item-<uuid>@gyst`
- Roadmap milestone due dates — `milestone-<uuid>@gyst`
- Standalone reminders with a date — `reminder-<uuid>@gyst`

**Privacy rule:** projects marked Private or Local only (or under such a parent, at any depth), with their missions and milestones, never appear in any feed. They are left out, not shown as "Busy". Privacy is checked on every request, so making a project public restores its events.

**Reminders — included, but only standalone ones.** The `reminders` table holds
two kinds (verified against `syncTaskReminder`): *task-derived* rows, which the
app auto-creates with `reminder_date = the task's due_date`, and *standalone*
rows (`source_type != 'task'`) a user sets independently. Task-derived reminders
are **not** emitted because their date is identical to the task's due-date event
already in the feed — emitting both would show the item twice. Standalone
reminders **are** emitted (with their own date/time). Goals have no due-date
field (only start/end ranges) and are intentionally excluded. No date field is
invented for any model.

Each `VEVENT` has a stable `UID` (from the row's `uuid`), `DTSTAMP`, `SUMMARY`,
a `DESCRIPTION` that links back to GYST, and either a timed `DTSTART/DTEND`
(blocks with a start time, floating local wall-clock) or an all-day
`DTSTART;VALUE=DATE` (due-date-only items). Output is CRLF-terminated
`text/calendar`.

### Two ways to use it
1. **Download / import** — open the `.ics` once; the events are copied into your
   calendar (a snapshot, not live).
2. **Subscribe to the URL** — Apple Calendar ("New Calendar Subscription") or
   Google Calendar ("Other calendars → From URL") poll the feed and stay in
   sync as you add items. This is the recommended path.

## Private tokenized feed (shipped)

If GYST is put behind **Cloudflare Access** (or any auth gateway), Google's and
Apple's calendar fetchers **cannot** load a gated `.ics` URL — they aren't logged
in, so the gateway returns the login page instead of calendar data and the
subscription silently shows nothing.

The fix is a **tokenized feed**: an unguessable per-install secret embedded in
the URL so the feed route can be allowed through Access while the rest of the app
stays gated.

| Tokenized route | Contents |
|-----------------|----------|
| `/calendar/feed/{token}.ics` | Unified |
| `/calendar/feed/{token}/courses.ics` | Courses |
| `/calendar/feed/{token}/projects.ics` | Projects + tasks + items + milestones |

- Make, replace (**New links**) or turn off the feed under **Settings → Calendar
  feed**. Each needs your GYST password and writes one audit row
  (`settings.calendar_feed.create`, `.replace` or `.revoke`) in the same
  transaction as the change (GYST-220).
- The token is 32 random bytes (64 hex chars) from `crypto/rand`. Only its
  SHA-256 is stored, in `app_settings` (`calendar_feed_sha256`), so the links
  are **shown once**, on the page that made them, and never again: to add a
  calendar later, make new links (the old ones stop working). The token is
  never logged. The check hashes the token in the URL and compares the digests
  in constant time; a wrong token returns `404`. Feed answers send
  `Referrer-Policy: no-referrer` and `Cache-Control: no-store`.
- Builds before GYST-220 kept the token itself under `calendar_token`. That row
  is ignored, so its old links `404`; its bytes leave the database file only in
  GYST-220's second part (startup cleanup and `lifeops scrub`).
- Projects marked Private or Local only (or under such a parent), with their missions and milestones, never appear in any feed.
- **Anyone with the URL can read the feed** (that's how unauthenticated calendar
  fetchers work) — the Settings page warns about this. Make new links to
  invalidate a leaked one.
- GYST keeps the feed token out of its own logs, pages, referrers, audit rows
  and errors, but the public path also runs through Cloudflare and the tunnel,
  which GYST cannot see or test, so Jay checks once that no request log,
  Logpush job, Security (WAF) event or debug tunnel log level keeps full feed
  URLs (`docs/jay/MY_ACTIONS.md`, GYST-220); calendar apps keep the URL by
  design.
- Restoring a backup made before a revoke brings back the feed links it held;
  after any restore, turn the feed off in Settings or make new links.
- To use behind Cloudflare Access: add a **Bypass / Service Auth** policy for the
  path `"/calendar/feed/*"` so only that route skips the login wall.

### Plain feeds are off by default

The unauthenticated `/calendar.ics`, `/courses/calendar.ics`,
`/courses/{id}/calendar.ics`, and `/projects/calendar.ics` routes are **disabled
by default** and return `404`. They only serve content when the app is started
with:

```
ALLOW_PUBLIC_CALENDAR_FEEDS=true
```

Leave this unset (or `false`) in production: an external calendar should use a
tokenized `/calendar/feed/{token}` URL, not a plain route. Enable it only for
local/dev convenience. When the flag is off, the Courses page hides the plain
`.ics` buttons and points to **Settings** for a private feed URL instead.

A future alternative is **Google OAuth** (below) so GYST pushes events out
instead of a calendar pulling them in — no public feed needed.

## Future: Google Calendar OAuth (not now)

> **Superseded on 2026-11-18.** Connected calendars are now decided in
> [19A](audit/vnext/19A_CONNECTED_DATA_DECISIONS.md) and designed in
> [ADR 0002](adr/0002-secretary-reads-synced-store.md): GYST signs in to Google
> and Microsoft, syncs the chosen calendars into a separate store, and creates,
> edits and deletes events at the provider, which stays the source of truth
> (C1, C11, C18). Provider events are never re-exported into GYST's `.ics`
> feeds (C12). The sketch below is kept for history, with the secrets line
> corrected.

When two-way sync is worth the cost:
- Connect a Google account via OAuth 2.0 (offline access for a refresh token).
- Create/update events from GYST (course deadlines, project targets) keyed by the
  same stable UIDs so re-syncs upsert instead of duplicating.
- Read Google events/reminders back and surface them in Today.
- Sync Google reminders into GYST tasks.
- The OAuth **client secret** is entered on the Integrations card in Settings
  and stored as a sealed `oauth_client` row under the credential store's rules
  (`internal/sealbox`); the **client ID** is stored in plain form with the
  connection; only the preview instance may read them from a Jay-only `0600`
  file; never in the repo. Each account's **refresh token is an
  `integration_credentials` row**; it is never kept in environment variables or
  the repo (19A, Secrets layout, amended 2026-12-19; 09 §D.1; ADR 0017,
  pending).
- Handle token refresh + revocation; degrade gracefully to ICS export if a token
  is missing or revoked.

### Future: Apple Calendar / CalDAV
Only if subscribe-via-ICS proves insufficient. CalDAV is heavier (app-specific
passwords, PROPFIND/REPORT); defer until there is real demand.

## Sequencing
1. ICS export + subscribe — **done.**
2. Tokenized feed URL (unblocks Cloudflare Access subscribers) — **done.**
3. Google OAuth push — larger; now planned as connected calendars (19A).
4. CalDAV — last, demand-driven.
