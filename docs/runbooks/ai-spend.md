# AI spend guard: rollback, roll forward, restore (GYST-199)

What it is: every AI send (Coach chat, meal photo) goes through one meter. It
writes one row per send to the `ai_spend_ledger` table before the request
leaves, and settles it from the reply. Jay's corrections are separate rows in
`ai_spend_corrections`; counted spend reads both tables. Warning at US$15 a month, questions and
photos refused above US$20, all AI refused above US$30. Alerts such as the
prayer push never use AI and are not affected.

The Anthropic Console monthly limit is the only stop outside GYST. It resets
00:00 UTC on the 1st; GYST's month follows the app timezone, so the two months
differ by a few hours. Other users of the same key or workspace are not seen by
GYST.

## Before deploying: refuse the deploy unless all of this is confirmed

The lead does not request the deploy, and nobody runs it, until each of these is
confirmed by Jay or checked and written down. A deploy of the meter without them
is rejected:

1. Settings and the correction form (PR B) are in the same deploy as the wiring
   (PR A2). The wiring alone would hold money with no way to correct it.
2. The Anthropic Console monthly spend limit is set (the line in
   `docs/jay/MY_ACTIONS.md`). Jay confirms it; no amount or key goes in a ticket.
3. The saved chat and photo models are read in Settings and confirmed, so a saved
   Opus id is a choice and not a surprise. Each has a price row, or AI for it is
   refused.
4. The reset offsets are known: the Console resets 00:00 UTC on the 1st, GYST's
   month follows the app timezone (currently UTC-5 in winter), so for a few hours
   the two months differ. Spend near the turn of the month is counted by GYST in
   the old month while the Console already counts it in the new one.

## Roll back to an older binary

An older binary has no meter: it spends unmetered, defaults to Opus, and uses the
old fallback and retry. So the order matters.

1. AI off first, before the older binary starts. Settings, AI provider: remove
   the key. If the environment manages the provider (the Settings form is off),
   unset `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` (and `HEALTH_AI_PROVIDER`) in the
   environment instead and recreate the container.
2. Check Coach and the camera say AI is not set up.
3. Start the older binary.

The tables stay. The older binary ignores `ai_spend_ledger` and
`ai_spend_corrections`; no down migration
exists and none is run. Do not delete the tables or their migration row.

## Roll forward again

1. Start the new binary with AI still off.
2. Check Settings opens and `/healthz` is ok.
3. AI on last: put the key back in Settings (or the environment).

## After a restore of an older database copy

A restored copy forgets spend and corrections made since that backup, so GYST can
allow that money again up to the line. Keep AI off until you have read the month's
figure in the Anthropic Console. Until then only the Console limit protects.

## A paused or refused answer

- "AI is paused because several recent answers could not be confirmed. Nothing was sent. Try again later.": three or more sends in a row
  ended with an unclear bill (a timeout, a busy answer, a reply that could not be
  read). The pause grows 15 min, 1 h, 6 h, 24 h and lets one probe through after
  each. It is read from the ledger, so a restart does not clear it. A good answer
  clears it; so will the correction form when it ships.
- "The AI budget for this month is used up": over US$20 counted. It opens again on
  the 1st (app timezone). An unclear or held row counts at its worst case until it
  is corrected.
- "This request is larger than what is left of this month's AI budget": counted spend is
  below the line, but this one request's worst case would pass it. A shorter question
  or a smaller photo may still go; Settings shows the room left.
- A reservation whose answer never came (a crash, a kill) stays counted at its worst
  case and is listed under "Amounts held" in Settings after 10 minutes, so it can be
  corrected without sending anything. Each row's month is fixed when it is reserved
  (app timezone), so a later zone change or a settlement after midnight moves nothing.
- "has no verified price": the model is not in the price table (for example
  `gpt-5.6-sol`, whose published price ended 2026-11-30). Choose a priced model in
  Settings. Prices are added by a change to `internal/spendmeter/prices.go`, with
  the date read; every ledger row stores `price_date` and `price_rev`.
- "the spending record could not be read": the ledger is locked, missing or
  damaged. Nothing is sent. Check the database file, then retry.

## What to check by hand

- `ai_spend_ledger` and `ai_spend_corrections` are append-only (triggers refuse DELETE and rewrites). Do not edit rows.
- Sums: `SELECT l.state, COUNT(*), SUM(l.reserved_micro), SUM(l.settled_micro), SUM(c.corrected_micro) FROM ai_spend_ledger l LEFT JOIN ai_spend_corrections c ON c.ledger_id = l.id GROUP BY l.state;`
  (micro-USD: 1,000,000 = US$1).

## Clarification of plan P3 and P4 (for the PR B reviewer)

- Held rows. A row is held at its worst case until Jay corrects it. Two states
  hold: `unclear` (billing could not be confirmed) and `held` (the provider named a
  dated version of the requested model, for example `gpt-6.1-sol-2026-11-01` or
  `claude-sonnet-5-5-20261101`). Only `unclear` and `expired` rows count toward the
  three-in-a-row pause (P3). `held` rows do not, because the answer was readable
  and the model was the one asked for; they still count at their worst case in
  spend and can be corrected like an unclear row.
- Dated names (P4). A served model counts as the requested id only if it is exactly
  that id plus a date suffix in the provider's own form (OpenAI `-YYYY-MM-DD`,
  Anthropic `-YYYYMMDD`), the requested id has a verified price, and the date is
  real. The named fallback `claude-sonnet-5` follows the same rule at its own
  price. Another family, `-mini`, `-latest` or a bad date stays `unclear`.
- Source. No provider page read on 2026-12-13 says a dated snapshot and its alias
  are billed the same (Anthropic's model-ids page says current IDs are dateless
  pinned snapshots; OpenAI's pricing and model pages say nothing on snapshots). So
  `datedSnapshotsBilledAsBase` in `internal/spendmeter/meter.go` is false: a dated
  name is held, not settled. Set it true only on a page that says so; the settle
  tests for both providers already cover that case.
- Corrections (P3). A correction is its own append-only row in
  `ai_spend_corrections`, written with its audit record in one transaction. It
  never changes or deletes a ledger row, only lowers a held amount, and cannot
  touch a settled row.
