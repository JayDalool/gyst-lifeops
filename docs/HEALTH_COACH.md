# Health Coach

The Coach answers nutrition, training and "how do I use GYST" questions from
live Health data. Issue #64.

## How it works

- GYST builds a small context: stable rules, the profile you typed (More →
  Profile for the coach) and today's observed summary (including today's water: litres logged or null, taps_today, target, bottle size).
- The model can call allowlisted, **read-only** tools: today, plan, weight
  trend, training summary, recent workouts, exercise progress, Hevy routines,
  My foods and the daily checklist. That's all it can see. It can't reach
  tasks, projects, prayer, courses, settings, SQL, files, the shell or URLs.
- The model can attach one button from a fixed list of Health pages
  (`internal/healthcoach/provider.go`, `Destinations`). It can't render links of
  its own.
- Visible turns are stored in `health_coach_messages`. The last 8 go back to
  the model; **Clear chat** deletes them all. No vendor-side chat storage.

## Enable it

Set these in the server's private `.env`, then recreate the container:

```
HEALTH_AI_PROVIDER=anthropic
ANTHROPIC_API_KEY=<your key>
# optional; default claude-sonnet-5-5 (Opus only when named here or in Settings)
HEALTH_AI_MODEL=
```

For OpenAI instead:

```
HEALTH_AI_PROVIDER=openai
OPENAI_API_KEY=<your key>
# optional; default gpt-5.6-sol (GPT-5.6 flagship; gpt-6-astra is the newer, pricier option) (no verified price since 2026-11-30: refused until a dated price is added)
HEALTH_AI_MODEL=
```

Each provider uses only its own key. `HEALTH_AI_MODEL` must be a model of the
selected provider: clear it when you switch. The OpenAI adapter talks to
`https://api.openai.com/v1/responses` only (the address is fixed in code, no
environment variable changes it), follows no redirects and sends `store: false`
so OpenAI keeps no application state for the conversation.

Without both values for the chosen provider the Coach page says "AI provider
not configured", the Coach tab is hidden and the rest of Health is unchanged.

## Enable it from Settings (Issue #218)

Settings → **AI provider** sets the provider (OpenAI or Anthropic), the chat
model, the photo model (kept for the food camera) and the API key. No server
shell or restart is needed: the Coach turns on when a key is saved and off
when it is removed.

- **Write-only key.** The key is never shown again. The page says "Key saved
  on <date>" or "Not set". Saving or removing it asks for your GYST password
  again, and failed attempts share the sign-in throttle.
- **The environment wins.** If `HEALTH_AI_PROVIDER` or a provider key is set on
  the server, Settings says "Configured by the server environment" and the
  form is off; saved settings are ignored. Unset them to manage the key here.
- **Encrypted at rest.** The key is stored in the `ai_settings` table as
  AES-256-GCM ciphertext with a random 12-byte nonce (new on every save). The
  32-byte data key is a random file, `ai_settings.key`, in the same folder as
  the database (`data/` in Docker), created with mode 0600 on the first save.
  It is never logged. A key file that is missing, not 32 bytes, not a regular
  file (a symlink is refused), readable by group or other, or owned by a
  different user than the server process is treated as "no key", and a save
  fails with a fixed message. In Docker the server runs as UID/GID 10001 (the
  Dockerfile's USER line; compose sets no user), so the file must be owned by
  10001.
- **Tampering.** A ciphertext that fails authentication (or a missing key file)
  counts as not configured: the Coach stays off and Settings says the saved
  key can't be read and to enter it again.
- **Audit.** `settings.ai_key.set` and `settings.ai_key.remove`, with no
  detail. A wrong password is `reauth.failed`.
- **Backups and restore.** `lifeops backup` (VACUUM INTO) copies the database
  only, so a backup holds the ciphertext and never the data key. After a
  restore, either put the original `ai_settings.key` back beside the database
  as a regular file (not a link), mode 0600, owned by 10001 (the container's
  user: `chown 10001:10001` and `chmod 600`, as the restore runbook does for the data dir; keep a copy somewhere private, with the
  same care as the database) or enter the
  API key again in Settings. Without the key file the saved key is unreadable,
  and the next save creates a new key file. Do not copy `ai_settings.key` into
  `data/backups/` or any shared place.

## Privacy and limits

- Calls happen only on the server. The key never appears in HTML, JS,
  browser storage, logs or error messages.
- What leaves GYST per question: the rules, your profile, today's summary,
  recent visible turns and whatever tool results the model asks for (Health
  data only). Today's water is part of the summary: litres logged (null when
  nothing is logged), bottle taps, target and bottle size.
- Prompts and replies are not logged. Vendor errors are replaced by fixed
  messages.
- Anthropic's API doesn't train on API data by default. Retention follows
  your Anthropic organisation's settings.
- OpenAI: per its data-controls guide, data sent to the API isn't used to train
  models unless you opt in, and abuse-monitoring logs are kept up to 30 days.
  GYST sends `store: false`, so the 30-day Responses application state isn't
  created. Source: https://developers.openai.com/api/docs/guides/your-data
  (checked 2026-10-11). Zero Data Retention needs OpenAI approval.
- One request at a time, at least 3 s apart, at most 40 an hour.
- Cost: each question is one to six API calls on the configured provider's
  model at effort `low`.
- General guidance only, not medical advice.

## Food photo analysis (service only, Issue #217)

`POST /health/nutrition/photo/analyze` (multipart field `photo`, session plus
same-origin) identifies foods in a meal photo and saves no meal. It does write one AI spend
row: the spend meter reserves the worst-case cost before the provider call
(`internal/spendmeter/meter.go:184`, insert at `internal/spendmeter/ledger.go:139`)
and settles it after the reply (`meter.go:233-249`), so a discarded meal still
leaves its spend row. The review
screen shows the result; saving a reviewed meal is described in
`docs/HEALTH_CORE.md` ("Photo meals").

- Review screen (GYST-193): a nutrient the owner types keeps its exact text when the portion or grams return to where it was typed, and a small positive value keeps two significant digits (0.028), never 0; the server saves what is posted.
- `POST /health/nutrition/photo/foods` is the review's catalogue search for Swap
  and Add. It needs a session; a cross-site request gets 403; the answer is
  `Cache-Control: no-store`; any method but POST gets 405 with `Allow: POST`.
  The body is `{"q": "..."}`. The handler wraps the body in a 1 KiB reader and
  decodes one JSON value (`internal/handlers/food_camera.go:571-572`); it gets
  413 only if decoding reaches that limit, and bytes after the first value may
  not be read. `q` is lower-cased
  and its spaces collapsed, then must be 1 to 80 characters (400). It reads up
  to 20 catalogue foods and returns at most 8, only those that scale per 100 g.
  No AI is called and nothing is written; the search text is never logged (a
  failed search logs a fixed line with the request id only). It is a POST so the search
  text never lands in a URL, a proxy log or the browser history. The review
  script drops an answer that is older than the newest request.

- Provider: OpenAI or Anthropic, whichever is selected in Settings (both
  implement the optional `FoodPhotoAnalyzer` capability, #243). OpenAI model:
  `gpt-6.1-sol`, or `HEALTH_AI_VISION_MODEL` when set. Anthropic model: the
  photo model saved in Settings (or `HEALTH_AI_VISION_MODEL`), otherwise
  `claude-sonnet-5-5`. The variable must also be passed through
  `docker-compose.yml` to reach the container. When switching provider, clear
  a photo model saved for the other one.
- The upload is held in memory only: no temp file, no disk. The type is sniffed
  from the bytes (JPEG and PNG only; HEIC and WebP get a fixed "use JPEG or PNG,
  set the iPhone camera to Most Compatible" message), dimensions are checked before decoding (at most 40 MP), the image
  is re-encoded as JPEG at 1024 px or less, which drops EXIF, GPS and anything
  appended to the file. Orientation is applied to the pixels first.
- Sent to OpenAI as `input_image` (base64 data URL) with strict structured
  output and `store: false`. GYST keeps nothing after the response.
- Sent to Anthropic as one base64 `image/jpeg` block through the Messages API
  with `output_config.format` (JSON schema) and effort `low`. The request holds
  only model, max_tokens, system, messages and output_config: no tools, beta
  header, fallbacks, metadata or diary data. A `refusal` or `max_tokens` stop
  reason never reaches the parser and gives the "unreadable" message.
- Anthropic money failures (Coach and camera, shown with status 502, never
  retried): 402 `billing_error` gives "The AI credit has run out. Add credit in
  the Anthropic Console, or switch provider in Settings."; the 400 "You have
  reached your specified API usage limits" and the 429 `enforced_spend_limit_reached`
  give "The monthly AI spend limit is reached. Raise it in the Anthropic Console,
  or switch provider in Settings." The 400 "Your credit balance is too low to
  access the Anthropic API" (prepaid balance used up) also gives the credit
  sentence; it is matched on status, error type and message prefix together.
- Browser checks: `go build -tags browsercheck` adds `GYST_BROWSERCHECK_ANTHROPIC_URL`
  (only `http://127.0.0.1:<port>/`, otherwise the program refuses to start) and
  `cmd/fakeanthropic`, a loopback fake (`-mode=ok|credit|spend`) that echoes the
  requested model (up to 64 bytes, else `fake`). Since GYST-305 the tagged build
  also gives the spend meter exactly two routes for that URL (`/v1/messages` and
  `?beta=true`, `http://127.0.0.1:<port>` only, port 1-65535, else start-up stops)
  and no real provider route; every other meter check still runs. The plain
  build keeps the three real routes. The Dockerfile, Makefile, compose file and
  CI never use the tag, so the tagged tests (`go test -tags browsercheck
  ./internal/spendmeter/ ./internal/healthcoach/ ./cmd/fakeanthropic/`) are run
  by hand on each head.
- The model identifies and, since GYST-180, estimates calories, protein, carbs
  and fat for the grams it gives (`est_kcal`, `est_protein_g`, `est_carbs_g`,
  `est_fat_g`, each a number or null, same pattern as `est_grams`). Only the
  instruction and the schema changed: the model, the one photo and the user
  sentence are the same, pinned by request goldens for both adapters
  (`internal/healthcoach/testdata`). Items are validated (roles, 0-3000 g,
  confidence 0-1, at most 15 items, string lengths); invalid items are dropped.
  An estimate is dropped, and the item kept, when `est_grams` is null, any of
  the four is missing, not a number or negative, calories exceed 100,000 or a
  macro 10,000 g, protein+carbs+fat outweigh the grams by more than 1 g, or
  calories are more than 50% (plus 25) away from 4p+4c+9f. Unknown fields are
  ignored. A food that matches GYST's own data takes the database values and the
  AI's macros are discarded; an unmatched food shows the estimate prefilled,
  labelled "AI estimate" and editable, and it is held server-side per review.
  Saving it unedited stores `ai_est_*` and nutrition provenance `ai_estimate`;
  any edit makes the item `user` and leaves `ai_est_*` as the AI gave them. A
  per-value decision stored at confirmation (`ai_kept_*`, GYST-195) comes first;
  rows without one use the rule. The
  disclosure is per value (`models.EstimateHolds`, one rule for the day total,
  the diary rows and the review): a value that still equals the estimate scaled
  to the saved grams (rounded to 0.1 like the script) is still an estimate. An
  item counts in `DayIntake.Estimated` while any of its four values is; the kcal
  and protein subtotals take only the values that are, so editing only protein
  keeps the calories labelled; re-entering all four removes the item. The day
  total and its estimated share are read in one snapshot. An estimate with no
  positive `est_grams` is dropped, and each estimate number is read on its own,
  so an out-of-range one never fails the reply.
  Roughly 60% more output tokens per photo (about +30 tokens per item); the
  model setting is unchanged.
- Rate limit: one at a time, 3 s apart, 40 an hour (separate from the Coach).
- Coach and Secretary context (GYST-180): when today's counted food includes
  AI photo estimates, `get_health_today` carries `calories_kcal.ai_estimated`
  `{items, kcal, protein_g, note}` and the day brief `health.food.ai_estimated`;
  both are absent when there are none. They are aggregates of values already in
  the totals, with no food names, photos, ids or dates, and the note tells the
  model to treat the totals as approximate. The note names only the figures that
  include an estimate (GYST-334). `get_daily_checklist` carries the
  same `ai_estimated` (`items`, `kcal`, `protein_g`, `note`: counts and sums
  only) when its measured protein row still includes AI estimates, and omits it
  otherwise.
- Failures log a fixed category only, never the image, prompt or output.

## Dev-only scripted Secretary (GYST-339)

For checking the Secretary's screens with no AI account. It is a build option, not
a setting: the code exists only in a binary built with `-tags devscripted`, and the
production Docker build never uses that tag.

- Off unless the build has the tag and `GYST_DEV_SCRIPTED_SECRETARY` is exactly `1`.
  A normal build that finds the variable set, to any value, refuses to start. The
  variable is not in `docker-compose.yml` or `.env.example`, and tests keep it out.
- It answers in the app: no network, no model, and nothing leaves the app. The reply
  goes through the real Secretary adapter, spend meter, content check, send
  boundary, taint rule and Confirm cards, so those protections are really exercised.
  Every other AI send (Coach, meal photos) is refused while it is on.
- It refuses to start next to any real AI provider setting (Anthropic or OpenAI
  credentials, their `_FILE` forms, `HEALTH_AI_PROVIDER`, the browser-check URL).
- Every reply starts with `Scripted reply (dev build):`. It answers the four starter
  prompts, `scripted: suggest a task`, `scripted: draft a mail to <address>`,
  `scripted: brief then mail to <address>` (shows the taint refusal) and
  `scripted: withheld` (shows the content check), and `scripted: list my mail`
  (GYST-323: reads three made-up mail headers from an in-memory fixture that
  exists only in this build and replaces the real mail source; it needs the
  Settings mail switch On, and Off drops the rows). Anything else gets a help line.
- What it cannot show: a real model's answer quality, tool choices, prompt
  adherence, real API errors, latency or cost. A live-model check stays separate.

Hard rule: a tagged devscripted build is run only on a fresh synthetic database
created for that run. Never run it on a copy of live data, and never on any
database that has a Zoho or other mail sign-in. Reason: a tagged build can still
send real mail if its database has a mail sign-in and someone taps Confirm, so
this rule keeps real mail out of the run.

Run recipe for a user check, on a fresh synthetic database (never a real one):

    go build -tags devscripted -o lifeops-dev .
    GYST_DEV_SCRIPTED_SECRETARY=1 ./lifeops-dev -db /tmp/gyst-dev/dev.db

Then switch the Secretary on in Settings and open `/assistant`.
