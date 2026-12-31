# Restore runbook (GYST-VN-013, Issue #112)

**Operator: Jay only** (`risk:not-agent-eligible`). An agent prepared this
document and rehearsed the commands on a fictional scratch database built from
`seeds/example.sql`. No agent has run any of it against `data/` or production.

Two procedures:

- **Part A, the drill.** Restores a backup into a scratch directory only and
  checks it. It never targets `data/lifeops.db`. Run it once now, then monthly.
- **Part B, a real restore.** Replaces the live database. Use it only when the
  live database is lost or damaged, or Jay decides to go back in time.

**Rules that apply to both** (`docs/RULES.md` §3.1):

- Never back up or restore with `cp` of the *live* `data/lifeops.db`. In WAL
  mode the real data can sit in the `-wal` file, and the copy looks fine.
- A file made by `lifeops backup` is different: it is one self-contained
  `journal_mode=delete` file with no `-wal` companion (`internal/db/backup.go`,
  `VACUUM INTO`). Copying *that* file is safe.
- Nothing is deleted in a real restore. Files are moved aside.
- Do not auto-repair foreign-key problems. Record them and stop.
- Put no real values (titles, health numbers, hostnames, keys) in a PR, an
  Issue or the record below. Counts and pass/fail only.

## Before you start

Run everything from the repo root on the host (`/srv/server/repos/gyst-lifeops`).
Once VN-009 makes `data/` mode `700`, and GYST-111 makes it owned by UID/GID
10001, commands that read it need `sudo`; they are written with `sudo`. Check the one tool this needs:

```bash
command -v sqlite3 && docker compose ps gyst-lifeops
```

Both must succeed. (`sqlite3` is already relied on by OPS1; nothing new to install.)

Two helpers used by both parts. Paste them into your shell first:

```bash
# counts FILE: one "table|rows" line for every table in FILE (counts only, no values).
# $SQ is the sqlite3 command to use; each part sets it.
counts() { $SQ "$1" "SELECT 'SELECT ''' || name || ''', count(*) FROM \"' || name || '\";' FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name;" | $SQ "$1"; }

# The image the app container actually runs. The drill and the migration check use it.
IMG=$(docker inspect -f '{{.Image}}' gyst-lifeops)
```

## Part A. The drill (scratch path only)

Everything here happens in `/srv/server/artifacts/gyst/restore-drill`. **No
command in Part A names `data/lifeops.db`.** The only thing read from `data/` is
a finished backup file, copied with `sudo`.

### A1. Start the clock and make the scratch directory

```bash
S=/srv/server/artifacts/gyst/restore-drill
SQ="sqlite3 -readonly"
T0=$(date -u +%s); echo "start $(date -u -d @$T0 +%FT%TZ)"
sudo install -d -m 700 -o "$(id -u)" -g "$(id -g)" "$S" "$S/data"
```

### A2. Take a fresh backup and copy it into the scratch directory

```bash
docker compose exec -T gyst-lifeops /app/lifeops backup
BK=$(sudo sh -c 'ls -1t data/backups/lifeops-*.db | head -1'); echo "$BK"
sudo install -m 600 -o "$(id -u)" -g "$(id -g)" "$BK" "${S:?}/source.db"
cp "${S:?}/source.db" "${S:?}/data/lifeops.db"
```

`lifeops backup` prints `verified: integrity_check ok`. To drill an older backup
instead, set `BK` to that file by hand and note its age in the record.

### A3. Check the copy

```bash
$SQ "${S:?}/data/lifeops.db" 'PRAGMA integrity_check;'
$SQ "${S:?}/data/lifeops.db" 'PRAGMA foreign_key_check;' | wc -l
$SQ "${S:?}/data/lifeops.db" 'SELECT count(*) FROM schema_migrations;'
counts "${S:?}/source.db" > "${S:?}/counts-source.txt"
counts "${S:?}/data/lifeops.db" > "${S:?}/counts-copy.txt"
diff "${S:?}/counts-source.txt" "${S:?}/counts-copy.txt" && echo "counts identical"
wc -l < "${S:?}/counts-copy.txt"
```

| Check | Pass |
|---|---|
| `integrity_check` | prints exactly `ok` |
| `foreign_key_check`, line count | `0` |
| `diff` | no output, then `counts identical` |
| last line | number of tables compared (write it in the record) |

If foreign-key rows appear, do not repair anything. Record "fail" and the number
of rows only, and tell Claude.

### A4. Boot check (no network, no keys, no ports)

The image runs as UID/GID 10001 (GYST-111), so the scratch `data` must be owned
by it first, mode staying `700`:

```bash
sudo chown -R 10001:10001 "${S:?}/data"
docker run --rm -d --name gyst-restore-drill --network none -v "${S:?}/data:/app/data" "${IMG:?}"
sleep 5
docker logs gyst-restore-drill 2>&1 | grep -E 'Application timezone|running at'
docker stop gyst-restore-drill
```

Pass: both lines print (an `Application timezone: ...` line and a
`LifeOps Tracker running at ...` line). A `SECURITY: GYST_PASSWORD_HASH is not
set` line is expected: this container has no environment on purpose, so it cannot
send pushes, call Hevy or an AI provider, or be reached from outside. `--rm`
removes the container when it stops. Do not add `-p`, `--env-file` or `-e`.

### A5. Stop the clock, record, clean up

```bash
T1=$(date -u +%s); echo "end $(date -u -d @$T1 +%FT%TZ), minutes taken: $(( (T1 - T0 + 59) / 60 ))"
```

Fill in the record (Part D). Then remove the scratch directory, and only that
directory:

```bash
sudo rm -r "${S:?}"
```

The boot check wrote files into `$S/data` as UID 10001, which is why this needs `sudo`.

## Part B. A real restore (only when needed)

This replaces the live database. The app is down during it. Do not skip steps.
Stay in one shell for B1 to B7, and write down the `$OLD` line B4 prints (Part C
needs it if the shell is closed).

**AI spend guard (GYST-199).** The AI spend ledger is in the database, so a restore
replaces it too: spend and corrections made after the backup are forgotten, and
GYST may allow that money again up to its line. Turn AI off before B3 (remove the
key in Settings, or unset it in the environment when that manages it) and leave it
off until you have read the month's figure in the Anthropic Console (see
`docs/runbooks/ai-spend.md`). Only the Console limit protects meanwhile.

```bash
cd /srv/server/repos/gyst-lifeops
```

### B1. Choose and check the backup

```bash
SQ="sudo sqlite3 -readonly"
sudo sh -c 'ls -1t data/backups/lifeops-*.db | head -5'
```

Now set `BK` to the file you chose from that list. Replace the empty value (it is
empty on purpose: the checks below refuse to run until it names a real file):

```bash
BK=      # example: BK=data/backups/lifeops-20260101T000000Z.db
( set -eu
  : "${BK:?set BK to the chosen backup file}"
  sudo test -f "$BK" || { echo "STOP: $BK is not a file"; exit 1; }
  $SQ "$BK" 'PRAGMA integrity_check;'
  $SQ "$BK" 'PRAGMA foreign_key_check;' | wc -l
)
```

Expect `ok` and `0`.

**An older backup on newer code is fine; a newer backup on older code is not.**
On start the app runs any migrations the backup is missing
(`internal/app/app.go`). It cannot cope with a backup that has migrations the
deployed code lacks. This must print `migrations ok` and nothing else (any
error, empty list or missing variable prints STOP or a message and fails):

```bash
( set -euo pipefail
  : "${BK:?}" "${IMG:?}"
  sudo test -f "$BK" || { echo "STOP: $BK is not a file"; exit 1; }
  have=$($SQ "$BK" 'SELECT filename FROM schema_migrations;' | sort)
  code=$(docker run --rm --network none "$IMG" ls /app/migrations | sort)
  if [ -z "$have" ] || [ -z "$code" ]; then echo "STOP: could not read the migration lists"; exit 1; fi
  extra=$(comm -23 <(echo "$have") <(echo "$code"))
  if [ -n "$extra" ]; then echo "STOP: the backup has migrations the code lacks:"; echo "$extra"; exit 1; fi
  echo "migrations ok"
)
```

If it prints filenames (STOP), the backup is newer than the running code. Either deploy
code that includes those migrations first, then restore, or choose an older
backup and repeat B1. Do not continue with this backup on this code.

### B2. Take a fresh backup of what is there now (if the database still opens)

```bash
docker compose exec -T gyst-lifeops /app/lifeops backup
```

If this fails because the database is damaged, carry on: the files are moved
aside in B4, not deleted.

### B3. Stop only the app

```bash
docker compose stop gyst-lifeops
docker inspect -f '{{.State.Status}}' gyst-lifeops
```

The second command must print `exited`. If it does not, stop here. Not `down`,
and not Caddy or any other service. (`docker compose ps` without `-a` hides
stopped containers, so it is not used as the check.)

### B4. Move the live files aside (never delete)

```bash
if [ "$(docker inspect -f '{{.State.Status}}' gyst-lifeops)" != exited ]; then
  echo "STOP: gyst-lifeops is not stopped. Do B3 first."
elif ! sudo test -f data/lifeops.db; then
  echo "STOP: data/lifeops.db is absent. B4 may already have run. Existing pre-restore directories:"
  sudo sh -c 'ls -d data/backups/pre-restore-*'
  echo "Do not run B4 again. If the live database was lost (no live file ever), set OWN=10001:10001 MODE=600 and go to B5."
else
  T=$(date -u +%Y%m%dT%H%M%SZ)
  OLD=data/backups/pre-restore-$T
  OWN=$(sudo stat -c '%u:%g' data/lifeops.db)
  MODE=$(sudo stat -c '%a' data/lifeops.db)
  echo "$OLD owner $OWN mode $MODE"
  sudo install -d -m 700 "$OLD"
  for f in lifeops.db lifeops.db-wal lifeops.db-shm sync.db sync.db-wal sync.db-shm; do
    if sudo test -e "data/$f"; then sudo mv "data/$f" "$OLD/"; fi
  done
  sudo ls "$OLD"
  sudo ls data
fi
```

All six files must leave `data/`: `sudo ls data` must show no `lifeops.db*` and no
`sync.db*`. A stale `-wal` or `-shm` left beside a restored file can be replayed
onto it and corrupt it.

`data/sync.db` is the Secretary's stored copy of calendar events (ADR 0002,
GYST-270) and of the unread mail count (GYST-308: a number and a time, no mail
text). It is not in the backup and is not restored: it is moved aside with the
main database and made again, empty, when the app starts. Restore means re-sync:
the calendar fills again at the next 15-minute sync and the mail count at the
next 3-minute sync. A `sync.broken-*.db` file in
`data/` is a copy the app set aside by itself; it holds no secret and may be
deleted by hand.

### B5. Install the backup with the original owner and mode

```bash
( set -eu
  : "${BK:?}" "${OWN:?}" "${MODE:?}"
  sudo test -f "$BK" || { echo "STOP: $BK is not a file"; exit 1; }
  if ! sudo test ! -e data/lifeops.db -a ! -e data/lifeops.db-wal -a ! -e data/lifeops.db-shm \
       -a ! -e data/sync.db -a ! -e data/sync.db-wal -a ! -e data/sync.db-shm; then
    echo "STOP: a lifeops.db* or sync.db* file is still in data/. Go back to B4."; exit 1
  fi
  sudo install -m "$MODE" -o "${OWN%:*}" -g "${OWN#*:}" "$BK" data/lifeops.db
  sudo stat -c '%u:%g %a' data/lifeops.db
)
```

The output must match the owner and mode printed in B4. (If the live file never existed, use `OWN=10001:10001 MODE=600`.)

### B6. Check before you start

```bash
C=$(mktemp -d)
$SQ data/lifeops.db 'PRAGMA integrity_check;'
$SQ data/lifeops.db 'PRAGMA foreign_key_check;' | wc -l
counts "$BK" > "$C/bk.txt"
counts data/lifeops.db > "$C/live.txt"
diff "$C/bk.txt" "$C/live.txt" && echo "counts identical"
rm -r "${C:?}"
```

Expect `ok`, `0`, `counts identical`. `mktemp -d` makes a private (mode 700)
directory; the count files hold table names and numbers only. If anything
differs, go to Part C.

Also check the AI ledger came back with the backup: it should list rows up to
the backup's date and no later. Do not turn AI on yet (see the note above Part B).

### B7. Start and verify

```bash
docker compose start gyst-lifeops
sleep 5
docker compose ps gyst-lifeops
docker compose logs --tail 20 gyst-lifeops | grep -E 'Application timezone|running at'
```

Then check health through Caddy. Set `H` to the app's full Tailscale hostname
(the `GYST_TLS_HOSTNAME` value; empty on purpose, so the check refuses until set):

```bash
H=      # example: H=host.tailnet-name.ts.net
: "${H:?set H}" && curl -fsS -o /dev/null -w '%{http_code}\n' "https://$H:3443/healthz"
```

Pass: the container is `running`, both log lines print, and `/healthz` prints
`200`. Then sign in and open Today in the browser. Finally take one more backup,
which also proves the restored database is healthy:

```bash
docker compose exec -T gyst-lifeops /app/lifeops backup
```

It must print `verified: integrity_check ok`. The files in `$OLD` stay where they
are until Jay removes them by hand, later.

Then the calendar feed (GYST-220): restoring a backup made before a revoke
brings back the feed links it held; after any restore, turn the feed off in
Settings or make new links. Before rolling back to a build older than GYST-220,
turn the feed off first: an older build shows the feed as off and cannot
remove the digest a newer build stored, so its links work again once a newer
build runs.

## Part C. Rollback of a real restore

Use this if B6 or B7 fails. It works in a fresh shell. It refuses to run, and
starts nothing, unless the files you set aside in B4 are still there: starting
the app on an empty `data/` would silently create a fake example database.

```bash
cd /srv/server/repos/gyst-lifeops
sudo sh -c 'ls -d data/backups/pre-restore-*'
```

Set `OLD` to the directory from B4 (the newest one, unless you know better).
It is empty on purpose:

```bash
OLD=      # example: OLD=data/backups/pre-restore-20260101T000000Z
( set -eu
  : "${OLD:?set OLD to the pre-restore directory}"
  if ! sudo test -f "$OLD/lifeops.db"; then
    echo "STOP: $OLD/lifeops.db not found. Nothing was changed or started."; exit 1
  fi
  T=${OLD##*pre-restore-}
  docker compose stop gyst-lifeops
  sudo install -d -m 700 "data/backups/failed-restore-$T"
  for f in lifeops.db lifeops.db-wal lifeops.db-shm sync.db sync.db-wal sync.db-shm; do
    if sudo test -e "data/$f"; then sudo mv "data/$f" "data/backups/failed-restore-$T/"; fi
  done
  for f in lifeops.db lifeops.db-wal lifeops.db-shm sync.db sync.db-wal sync.db-shm; do
    if sudo test -e "$OLD/$f"; then sudo mv "$OLD/$f" "data/$f"; fi
  done
  if ! sudo test -f data/lifeops.db; then
    echo "STOP: data/lifeops.db is missing after moving files back. NOT starting the app."; exit 1
  fi
  docker compose start gyst-lifeops
)
```

`mv` keeps the original owner and mode. Verify as in B7. The ledger is now the
one from before the restore, which is newer than the backup: still keep AI off
until the Console's month figure has been read, then turn it on.

## Part D. Verification record

Copy this block into a comment on Issue #112 (or the Records section below, in a
small PR). Pass/fail, times and counts only. Per-table counts stay in the
scratch directory and are deleted with it. Nothing else goes in.

```text
Restore drill record
Date (UTC):
Backup age at drill (hours):
integrity_check = ok:            pass / fail
foreign_key_check rows = 0:      pass / fail
schema_migrations rows:
Tables compared / identical:     N / yes / no
Boot check (timezone + running): pass / fail
Start / end (UTC):
Minutes taken:
Scratch directory removed:       yes / no
Notes (no values):
```

Repeat Part A **monthly**. It is a manual step; the MY_ACTIONS line tracks it.

## Part E. The jobs mark (GYST-200)

`data/jobs.mark` (with `data/jobs.mark.lock`) records the highest number of
external send the job engine has handed out. It is how GYST notices that the
database went back in time and sends nothing twice. Rules, in order:

1. **Never copy `jobs.mark`, `jobs.mark.lock` or `jobs.run.lock` into a drill
   or scratch directory.** Part A copies the database only. A copy of the whole
   `data/` folder opens with sends closed (new inodes); do not "fix" that by
   copying the file again.
2. **Part B (restore a database backup in place):** leave `jobs.mark` where it
   is. The restored database is behind the file, so the next start holds every
   open effect job once (listed as held or unknown on `/settings/jobs`) and
   then runs normally. Nothing to do.
3. **A folder, disk or VM rollback (the whole `data/` goes back):** the file
   goes back with it and nothing notices. Before starting the server, move
   `data/jobs.mark` aside (`sudo mv data/jobs.mark data/jobs.mark.old-<date>`,
   never delete). The next start then opens with sends closed, and the step
   below adopts the database.
4. **`lifeops jobs adopt`** is the one step only Jay runs. With the server
   stopped: `docker compose run --rm gyst-lifeops /app/lifeops jobs adopt`.
   It is needed once at the first deploy of the job runner, after a host move,
   and after rule 3. It writes a new mark and holds every open effect job, so
   nothing sends twice. It refuses while a server runs. The page
   `/settings/jobs` says "sends closed" and names this step until it is done.

Never delete rows from the job tables and never delete `jobs.mark` to "make it
work": a deleted mark closes sends, which is the safe way to fail.

## Later changes to this runbook

- Done in GYST-111 (non-root container): A4 chowns the scratch `$S/data` to
  10001:10001 before the boot check, and the B4/B5 fallback owner is 10001:10001.
- After GYST-071 (healthcheck command), the A4 boot check can call
  `/app/lifeops healthcheck` instead of reading log lines.
- After GYST-069 (off-host backups), an off-host copy is decrypted on a trusted
  device first, then copied in as `$S/source.db`.

- After GYST-201 K1 (credential store): `data/credentials/` holds one key file per
  stored integration credential (`<integration>.<key_id>.key`, 0600, folder 0700).
  It is NEVER part of a backup bundle, and never copied off the server: a restore
  brings back database rows without keys, and each connection shows "Connect
  again". A restore must not copy the folder from an older state over a newer one
  (a revoked key could come back). Key files named by no row are listed by
  `Sweep`, never deleted by hand. Rollback to an older binary leaves both tables,
  the folder and any marker in place; remove an environment variable first for
  anything revoked.

## Records

(None yet. The first drill is Issue #112.)
