# Non-root container: rollback permissions (GYST-111)

The app container runs as the fixed UID/GID 10001 (no host account). Only
`data/` is writable by it; `/app/lifeops`, `/app/web`, `/app/migrations`,
`/app/migrations_sync`, `/app/seeds` and the CA bundle stay root-owned.
`docker-compose.yml` has no `user:` override and bind-mounts `./data:/app/data`,
so the owner of host `data/` decides whether the app can start.

Jay runs everything below on the host, with the app stopped and a backup taken
first (RULES 3.1). Agents do not run these steps.

## Roll forward to the non-root image

1. `getent passwd 10001` prints nothing (no host account uses the id).
2. `lifeops backup`; `docker tag <current image> gyst-lifeops:rollback-<sha>`.
3. `docker compose build gyst-lifeops && docker compose stop gyst-lifeops`.
4. `sudo stat -c '%u:%g %a %n' data data/*` (record "before").
5. `sudo chown -R 10001:10001 data && sudo chmod 700 data`.
6. `docker compose up -d gyst-lifeops`; check `id -u` is 10001, the container is
   healthy, backup says `integrity_check ok`, logs have no `permission denied`
   or `readonly database`; `stat` again (record "after").

Deploying the image before step 5 crash-loops the app (a root-owned `data/`
cannot be written by 10001). It never falls back to root.

## Roll back to the root image

1. `docker compose stop gyst-lifeops`.
2. Start the recorded `gyst-lifeops:rollback-<sha>` image (or rebuild the old
   commit as in `deploy.md` step 5). Root can read 10001-owned files, so no
   chown is needed to roll back.
3. While it runs as root, new files it creates (`lifeops.db-wal`, `-shm`, new
   backups, `ai_settings.key`) are owned by root.

## Before any roll-forward after a rollback

Stop the app, then `sudo chown -R 10001:10001 data && sudo chmod 700 data`
before starting the non-root image. Skipping this fails with `permission
denied` / `readonly database` on the root-owned `-wal`/`-shm`, backups or key.

## Fresh host and restore

A new `data/` (fresh host or restore scratch dir) must be created
`chown 10001:10001`, mode 700, before the container starts. `restore.md` A4 and
the B4/B5 fallback (`OWN=10001:10001 MODE=600`) follow this.

## Checks

- Local (agent, done): steps read against `Dockerfile` (runtime stage creates
  `/app/data` root-owned today; the 10001 `USER`/chown lands with the Dockerfile
  change) and `docker-compose.yml` (bind mount, no `user:`). A local build of the
  image started with `--user 10001:10001`, `--network none`, an empty
  world-writable scratch dir and no env: `id -u` printed 10001 and
  `lifeops healthcheck` exited 0. CI job `image-smoke` repeats this with a
  10001-owned 700 dir.
- Live host (PENDING Jay): the `stat` before/after in the steps above on the
  real `data/`, and the roll back / roll forward round trip. Not run by an agent.
