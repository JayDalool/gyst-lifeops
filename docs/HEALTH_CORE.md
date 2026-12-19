# Health Core — Milestone 2

This milestone provides storage, deterministic calculations, a secure sync API,
and a server-rendered cycle form. It does not construct an Apple Shortcut or
connect any provider. All Summary cards remain demo values; targets and received
snapshots can be inspected through the plan form and authenticated API.

Migration `018_health_core.sql` follows `017_activity_events.sql` in the combined
migration sequence. Health SQL is unchanged by this numbering correction.

## Configuration and access

Set `GYST_HEALTH_SYNC_TOKEN` to a private, randomly generated secret in the server
environment. Docker Compose passes this variable through; an untracked `.env`
can supply it. Both Health endpoints require `Authorization: Bearer <token>`.
There is no default credential, query-token support, or token in rendered HTML.
Missing server configuration returns 503; missing/wrong credentials return 401.
The comparison uses constant-time comparison of fixed-length SHA-256 digests.
Use HTTPS. No additional public Health read endpoint exists.

`/health/plan` follows the existing private application's web access model, like
other forms, and rejects cross-site browser submissions. API authentication does
not introduce site-wide login. API and plan responses use `Cache-Control:
no-store`; the service worker bypasses them and all authenticated requests.

## Sync contract

`POST /api/health/sync` accepts `Content-Type: application/json`, a single JSON
object, and at most 16 KiB. Unknown fields, malformed JSON, extra documents,
invalid dates, unsupported sources, and negative/non-finite numbers are rejected.
The allowed source in M2 is `apple_shortcuts`. Dates must be valid `YYYY-MM-DD`
calendar dates. At least one numeric metric is required.

Synthetic payload illustrating the contract (never automatically seeded):

```json
{
  "date": "2026-09-10",
  "source": "apple_shortcuts",
  "dietary_calories": 130,
  "protein_g": 8,
  "carbs_g": 13,
  "fat_g": 6,
  "fiber_g": 1,
  "steps_watch": 1195,
  "steps_phone": 1302,
  "active_energy_kcal": 211,
  "resting_energy_kcal": 1318.596,
  "exercise_minutes": 0
}
```

All metric fields are optional, nullable numbers; step fields must be integers.
All numeric inputs and cycle targets have a generous 1 billion upper validation
bound to reject unreasonable magnitudes and keep arithmetic finite. This bound
is an input safeguard, not a health recommendation.

- Omitted fields and explicit JSON `null` mean no new measurement and preserve
  stored values. A new row retains NULL for metrics never received.
- Explicit numeric `0` is stored as zero.
- There is no metric-clearing operation in M2.
- Each received number replaces that date's aggregate for that metric; it is
  **not** added as a delta. Repeating a payload does not duplicate records.
- Success returns HTTP 200 with the merged snapshot. `last_synced_at` records the
  server receipt time in UTC and refreshes on successful retries.
- Snapshot and source sync state commit together or both roll back.
- **Date window.** Only today and the previous 7 local days are accepted (app
  clock, `GYST_TIMEZONE`; constants `HealthSyncPastDays = 7`,
  `HealthSyncFutureDays = 0`). Any other well-formed date, including a future
  date, gets HTTP 422 `date must be between <earliest> and <latest>` and nothing
  is written. Older backfill is refused; a backfill tool is out of scope. A
  malformed date is still 400, and a wrong token is still 401 before the window
  is checked. Each refusal logs one `SECURITY: health sync refused: date outside
  window` line (date and bounds only). A `health.sync_refused` audit row is
  written at most once per client per 15 minutes, so a burst cannot grow the
  audit table.
- Watch and phone steps remain independent; neither is labeled a reconciled
  total and they are never added together.

Errors are JSON objects with an `error` string. Other statuses are 400 for invalid
input, 404 for unknown Health endpoints, 405 for incorrect methods (with `Allow`),
413 for oversized JSON, 415 for incorrect media type, and 500 for storage errors.
Storage errors do not disclose SQL or private data in API responses.

## Today and observed energy

`Service.HealthToday()` returns `date`, nullable `snapshot`, nullable
`health_cycle`, and `observed`. It is a service-layer call with no HTTP
endpoint: the Health API is write-only, and the server-rendered dashboard will
call this directly rather than going through an API. The date uses the existing
configured local timezone
(`prayer.timezone`, default America/Winnipeg). Incoming sync dates are stored
literally, without timezone conversion. Weight timestamps include timezone and
are normalized to UTC; weight is always stored in kilograms.

Observed fields are:

```text
observed_total_burn     = resting_energy_kcal + active_energy_kcal
observed_energy_balance = dietary_calories - observed_total_burn
food_remaining         = daily_calorie_target - dietary_calories
```

Each result is null if a required input is absent. Zero inputs remain valid.
Negative food remaining represents consumption over target and is not clamped.
The API makes no claim that observed afternoon burn is final daily burn. Steps,
exercise minutes, and target deficit never add calories to observed burn.
There is no projected burn, final deficit forecast, or burn recommendation.

## Cycles and weight

`GET /health/plan` edits the current cycle when present, otherwise opens a new
form. `?new=1` starts a new cycle; `?id=<id>` edits a selected cycle. POST to the
same route validates and saves, then redirects to the saved cycle. Failed
validation returns 400 and retains entered values for correction.

Cycles require title, primary goal, and end date after start date. Targets are
non-negative. Dates include both endpoints, so the next cycle must begin after
the previous end date. No status or fixed 90-day duration is imposed: date ranges
define active periods. The default end date is 12 weeks after the start, editable
by the user. Overlap is rejected by the service and guarded atomically by SQL.

Weight entries support multiple measurements, retain their source and timestamp,
and store positive kilograms. Repository and service operations exist; there is
no weight-entry UI or API in this milestone. Weight source can be `manual` or
`apple_shortcuts`; the daily sync API does not accept weight.

## Deferred

- M3: construct and validate the actual Apple Shortcut.
- M4: live Health dashboard and replacement of demonstration cards.
- Later: Hevy, food/nutrition databases, recipes, historical charts, AI, source
  reconciliation for steps, and justified daily energy projections.

Tests use temporary databases only. Deployment and migration of the personal
production database are separate from this milestone's commit/push workflow.

## Food diary (Issue #207)

Migration `20261116120000_nutrition_diary.sql` adds three generic tables.
`nutrition_foods` holds immutable, versioned catalogue rows: only `archived_at`
may change, and `superseded_at` is set once when a new version is inserted.
Values are per 100 g (`per_100g`) or per serving (`per_serving`); My foods
(`health_foods`) are mirrored, when one is logged, as provider `user`, id `health_food:<id>`, per
serving with no gram weight, and get a new version only when the food changed.
`nutrition_meals` carry `local_date`, `meal_slot`, `created_via` and a unique
32-hex `idempotency_key`. `nutrition_meal_items` snapshot the name, unit
(`g` or `serving`), amount and nutrients at log time, so later catalogue edits
never change history. A removed item keeps its row with `archived_at` set.

**One counted intake source per day** (`services.ResolveDayIntake`, the only
place the rule lives): a day with at least one live item counts the GYST total
(`gyst`); otherwise any synced dietary value counts as `apple_health`;
otherwise the day has no intake (`none`, nil values). The sources are never
added. On a GYST day the synced total is `DayIntake.Reference`, shown as "not
counted". A nutrient that some live item lacks is summed over the others and
flagged in `DayIntake.Missing` (partial). Today, the Health home, the Nutrition
week and the Coach all read `DayIntake`; `HealthToday().Observed` takes eaten
kcal from `Intake.Counted`. `POST /api/health/sync` and its COALESCE upsert are
unchanged.

**AI estimates are labelled from one field** (GYST-180). `DayIntake.Estimated`
`{Items, Kcal, ProteinG}` is the part of a GYST day's total that comes from
values the photo AI estimated (Apple Health and empty days have none). The
decision made at confirmation comes first (GYST-195): `ai_kept_kcal`,
`ai_kept_protein_g`, `ai_kept_carbs_g`, `ai_kept_fat_g` (NULL, 0 or 1) are
written by the camera confirm only, from a review script that posts what it
displays (marker `review-1`); 1 labels, 0 on a `user` row unlabels, anything
else uses the rule. `models.ItemEstimated` is the one reader. The rule
is per value (`models.EstimateHolds`): a saved value is still an estimate while
it equals the AI's estimate scaled to the saved grams and rounded to 0.1, so a
partly edited item (provenance `user`, `ai_est_*` kept) still counts for the
values that are still estimated; an item counts while any of its four values is,
and the kcal and protein subtotals take only those. `NutritionDayTotals` is the
only place that counts it (in the same read snapshot as the totals); it is a
subset of `Counted`, never added to it. Every screen that shows the total (Nutrition, Health ring and
macros, the Health checklist's protein row, the diary rows per value, the Last 7
days bar, the plan comparison, the Today tile)
says "Includes AI estimates: n items, about x kcal" from `HealthTodayView.Estimated`,
and the Coach and the Secretary's brief read the same field as aggregates only
(counts and sums, no names, photos, ids or dates), present only when
`items > 0`. A test fails when a new reader of `DayIntake` does not carry it.

**Photo meals: what the AI said, and how far the saved meal is from it**
(GYST-179, GYST-180). `nutrition_meal_items` keeps the AI's own numbers next to
the saved ones: `ai_est_grams` and `ai_est_kcal`, `ai_est_protein_g`,
`ai_est_carbs_g`, `ai_est_fat_g`, all REAL, NULL or within the range of the item
column they mirror (grams and kcal up to 100,000; protein, carbs and fat up to
10,000). They are NULL for hand-added items and for rows saved before the
columns existed. `AddCameraMeal` is the only writer; it takes them from the
estimate the server held for that review, never from a value the browser posts,
and keeps them as the AI gave them whatever the owner edits afterwards.
`Repository.AIAccuracyByWeek(from, to)` reads the live items of camera meals that
have `ai_est_grams`, groups them by the Monday of the meal's `local_date`, and
returns for grams, kcal, protein, carbs and fat the paired count, the bias (mean
of saved minus estimate) and the mean absolute error; an average is nil, not 0,
when no item that week has both numbers. It compares a saved value with the AI
figure at the AI's own grams, so a grams edit also shows in the nutrient gaps.
Nothing calls it yet; the tests are its only reader. `POST
/health/nutrition/photo/confirm` takes an optional `portion` (the whole-meal
slider: x0.5 to x2 in 5% steps; absent means x1; anything else is a 400). The
grams it receives are already scaled by the page and the server does not scale
them again; a portion other than x1 only stops the item's quantity provenance
from being `ai_estimate`.

**Saved photo foods and the AI mask** (GYST-241, part A of GYST-236). A food the
owner saved from a photo review is a catalogue row of provider `user` with
`provider_id` `photo:...`. Its AI numbers are named in `dataset_version`:
`models.FoodAIMask` is the only writer (`ai:` plus the AI value names in the
fixed order kcal, protein_g, carbs_g, fat_g; empty when none; 15 forms, at
most 31 characters) and `models.FoodEstimated` the only parser. Only an
`ai_estimate` row labels, only the writer's own forms narrow the label, and any
other text labels every present value (an over-label is safe, an under-label
is not). A diary row that points at a food is decided by that food alone
(`ItemEstimated` link argument), never by its own numbers, so a number that
merely equals the photo's estimate is not an estimate, and one that is the
food's AI number stays one through Add, Swap, the photo match and an amount
edit. One reader, `diaryItemSelect` and `addEstimated` joining the food version,
feeds every surface. A saved food whose version was changed or made Inactive
while a review was open still links to the version the review showed; a row
that matched an AI food and arrives with no link is refused (400) and nothing
is saved. The edit page `/health/foods/saved/{id}` has its own form and
parser: values shown at full precision in text boxes, a value left alone keeps
its number and its AI label, a changed value is the owner's, a cleared value is
NULL, and a stale page is refused (409). **Rollback floor:** below this change a
saved food logged by Add, Swap or the photo match is unlabelled, so once part B
(the writer) is live, the build to go back to is this one.

Writes (`services/nutrition_diary.go`) are transactional, act on today's items
only, and write an audit row after commit (see ARCHITECTURE.md, Audit events).
Restoring a removed item works within 10 minutes. Rollback: deploy the older
binary and leave the tables; it counts Apple Health for every day.
