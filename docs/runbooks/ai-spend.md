# AI spend guard: rollback, roll forward, restore (GYST-199)

What it is: every AI send (Coach chat, meal photo) goes through one meter. It
writes one row per send to the `ai_spend_ledger` table before the request
leaves, and settles it from the reply. Warning at US$15 a month, questions and
photos refused above US$20, all AI refused above US$30. Alerts such as the
prayer push never use AI and are not affected.

The Anthropic Console monthly limit is the only stop outside GYST. It resets
00:00 UTC on the 1st; GYST's month follows the app timezone, so the two months
differ by a few hours. Other users of the same key or workspace are not seen by
GYST.

## Roll back to an older binary

An older binary has no meter: it spends unmetered, defaults to Opus, and uses the
old fallback and retry. So the order matters.

1. AI off first, before the older binary starts. Settings, AI provider: remove
   the key. If the environment manages the provider (the Settings form is off),
   unset `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` (and `HEALTH_AI_PROVIDER`) in the
   environment instead and recreate the container.
2. Check Coach and the camera say AI is not set up.
3. Start the older binary.

The tables stay. The older binary ignores `ai_spend_ledger`; no down migration
exists and none is run. Do not delete the table or its migration row.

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
  the 1st (app timezone). A held (unclear) row counts at its worst case until it
  is corrected.
- "has no verified price": the model is not in the price table (for example
  `gpt-5.6-sol`, whose published price ended 2026-11-30). Choose a priced model in
  Settings. Prices are added by a change to `internal/spendmeter/prices.go`, with
  the date read; every ledger row stores `price_date` and `price_rev`.
- "the spending record could not be read": the ledger is locked, missing or
  damaged. Nothing is sent. Check the database file, then retry.

## What to check by hand

- Ledger is append-only (triggers refuse DELETE and rewrites). Do not edit rows.
- Sums: `SELECT state, COUNT(*), SUM(reserved_micro), SUM(settled_micro) FROM ai_spend_ledger GROUP BY state;`
  (micro-USD: 1,000,000 = US$1).
