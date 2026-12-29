# GYST deploy runbook

Use this for every GYST deploy from merged master. It was written from the deploy of PR #307 (merge `1c6569722eb8`, 2026-12-07). `docs/runbooks/timezone-data.md` covers only PR #193 and is superseded for general deploys by this file.

Who does what:
- The lead may deploy only while ADR 0003 is in effect. That decision is temporary and needs the verified deploy script. Otherwise Jay deploys.
- The lead deploys once, after the PRs in the batch are merged to master.
- A database restore and any pruning are Jay's (ADR 0003). The lead never restores. If a rollback would need a restore, stop and tell Jay.

Run commands from the deploy checkout (`/srv/server/repos/gyst-lifeops`) unless a step says otherwise.

## 1. Backup first

```bash
docker compose exec -T gyst-lifeops /app/lifeops backup
```

Pass when the output shows:

- `backup written: /app/data/backups/lifeops-<UTC timestamp>.db`, where the timestamp is `YYYYMMDDTHHMMSSZ` (for example `lifeops-20261207T050314Z.db`).
- `verified: integrity_check ok`.

Record the backup filename only. Never copy or print the backup's data. If the integrity check does not say `ok`, stop and report it; do not deploy.

## 2. Record the rollback target

```bash
git rev-parse HEAD                                              # the commit running now
docker inspect gyst-lifeops --format '{{.Image}}'               # the image running now
```

Keep both values for the rollback in step 5.

## 3. Pull, build, start

```bash
git pull --ff-only origin master
git rev-parse HEAD                                              # the merged commit being deployed
docker compose build gyst-lifeops                               # runs the tzinfo check; stops on a wrong offset
docker compose up -d gyst-lifeops
```

The build also runs the `vosk` stage (GYST-293): it downloads the VX-1 voice lab files and stops on any hash mismatch, with no extra step from you. If registry.npmjs.org or alphacephei.com is unreachable the build fails and the old container keeps running; a verified copy for the pins is kept in `/srv/server/artifacts/gyst/vosk/` (check it with `scripts/vosk/vendor.sh --from`).

If the build stops at the tzinfo check, nothing has changed: the old container keeps running. Record the output and do not start the new container.

If `git pull --ff-only` refuses, stop: the deploy checkout has local commits or has diverged from master. Do not force it.

## 4. Verify

All of these must pass before the deploy counts as done. On production the agent checks only the healthz, tzinfo and log items below. Screen checks are not run by the agent; they go to Jay or a QA-path verifier (rule 6).

- `docker compose ps gyst-lifeops` shows the app `(healthy)`.
- `docker compose exec -T gyst-lifeops /app/lifeops healthcheck; echo "exit=$?"` prints `exit=0`. This is the app's own check: `/healthz` returns 200 on `127.0.0.1:8080`.
- `docker compose exec -T gyst-lifeops /app/lifeops tzinfo -check; echo "exit=$?"` prints `exit=0` and `probe: America/Winnipeg, 14 known UTC offsets ... OK`.
- `docker compose logs --tail 50 gyst-lifeops | grep 'Application timezone'` shows `Application timezone: America/Winnipeg (tzdb 2026f)`.
- The running image is the one just built: record `docker inspect gyst-lifeops --format '{{.Image}}'`. It must differ from the rollback image. (This check is skipped on a rollback, where the image is the recorded one.)
- The commit of the running image matches the merged master commit. **Until issue #311 adds an image label, this cannot be read from the container.** Then confirm from the build checkout only and say so in the deploy record.
- Main screens are not loaded by the agent. Record that the screen check is pending for Jay or a QA-path verifier. From the deploy host, the Caddy front door on port 3443 may fail the TLS handshake (`tlsv1 alert internal error`); record that too.

Record the new image ID, the merged commit, the backup filename and the time of the deploy.

## 5. Roll back (if a check fails)

Roll back at once and tell Jay and the cto. Do not wait for the cause.

```bash
git checkout <rollback commit>                                  # from step 2; leaves a detached HEAD
docker compose build gyst-lifeops
docker compose up -d gyst-lifeops
```

Then repeat the checks in step 4 against the rollback commit, skipping the "image must differ" check (the rollback image is the recorded one). Rollback is a redeploy of the recorded commit; it does not touch the database.

**Rolling back to a commit before GYST-111 (the app ran as root there):** this is Jay's step, because it touches `data/` ownership. Stop the app, `sudo chown -R 0:0 data`, then start the old image: the old image runs as root, and the key and credential files must belong to the process user (GYST-201). Before any roll-forward to the non-root image, stop the app again and `sudo chown -R 10001:10001 data` (mode stays `700`) first. Files the root image created (`-wal`, `-shm`, backups, `ai_settings.key`) are root-owned and the non-root app fails with `permission denied` or `readonly database` on them. Steps: `docs/runbooks/non-root.md`.

After the rollback checks pass, return the deploy checkout to master so the next `git pull --ff-only origin master` works:

```bash
git checkout master
```

If the rollback would need the database restored (for example, a migration already ran), stop. Do not restore. Tell Jay, with the backup filename from step 1. Restores and pruning are Jay's (ADR 0003).

## 6. Never

- Never restore the database or prune backups as part of a deploy.
- Never touch real health data beyond what the deploy itself does.
- Never deploy while a check from step 1 or step 4 is failing or unverified.
- Never force a pull or a reset of the deploy checkout.
