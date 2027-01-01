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
2. `docker compose exec -T gyst-lifeops /app/lifeops backup`; then
   `docker tag <current image> gyst-lifeops:rollback-<sha>`.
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
2. `sudo chown -R 0:0 data`. Root can read 10001-owned files, but the key and
   credential files must belong to the process user (GYST-201), so a root image
   on 10001-owned files loses the AI key, mail key and connection credentials.
3. Start the recorded image: `img=$(docker compose config --images gyst-lifeops)`
   (name the service: without it the command also prints the caddy image), then
   `docker tag gyst-lifeops:rollback-<sha> "$img"` and
   `docker compose up -d --no-build gyst-lifeops`. (Or rebuild the old commit as
   in `deploy.md` step 5.)
4. While it runs as root, new files it creates (`lifeops.db-wal`, `-shm`, new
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

- Local (agent): steps read against `Dockerfile` (runtime stage creates group
  and user 10001, `/app/data` owned 10001:10001 mode 700, `USER 10001:10001`)
  and `docker-compose.yml` (bind mount, no `user:`). CI job `image-smoke` builds
  the image and starts it with no `--user`, on a 10001-owned 700 dir. The Docker
  build runs only in CI. `image-smoke` is the CI check that starts the non-root
  image; it is to be a required check on master (Jay's setting, GYST-379).
- Live host (PENDING Jay): the `stat` before/after in the steps above on the
  real `data/`, and the roll back / roll forward round trip. Not run by an agent.
