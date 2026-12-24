# Sign-in off (recovery) - GYST-230

`GYST_AUTH_DISABLED=1` lets you in when sign-in is broken. While it is on,
anyone who can reach the recovery address can read and change all data with no
sign-in. Use it for minutes, not days.

The setting lives in the host's env file. Jay opens that file himself in a
normal terminal; agents never read it, and this page shows no value from it.

## What answers where (the c4 answer)

- Pages are answered only on a second listener (`internal/app/cli.go`,
  `newServers`; the handler checks `onRecoveryListener` and the Host list in
  `internal/handlers/middleware.go`, `Authenticated`). The app knows which
  listener accepted the connection, which a client cannot choose.
- That listener (container port 8082) is published only on `127.0.0.1:18082`
  (this host) and `<Tailscale IPv4>:3444` (the tailnet). Caddy never proxies
  8082, and the app container publishes nothing else
  (`internal/config/recovery_boundary_test.go` pins this).
- The normal address (both Caddy sites) answers only `/api/health*`,
  `/api/automation/events` and `/calendar/feed/*`, each with its own
  credential. Everything else, `/login` and `/logout` included, gets 403.
- On the recovery address a Host not in {localhost, 127.0.0.1, ::1, the
  Tailscale IP} gets 403 (DNS rebinding), and a state-changing request from
  another site or with an Origin other than `http://<Host>` gets 403 and
  writes nothing.

## Deploy check (before you ever turn it on)

1. `docker port gyst-lifeops` and `sudo ss -ltn` show 3444 only on the
   Tailscale address, 18082 only on 127.0.0.1, and nothing on `0.0.0.0` or `[::]`.
2. From another home-network machine, try `<host LAN IP>:3444` and
   `<host LAN IP>:18082`. If either answers, do not turn sign-in off.

## Turn on, use, turn off

1. Jay sets `GYST_AUTH_DISABLED=1` in the host env file, then
   `docker compose up -d gyst-lifeops`.
2. Reach it with `ssh -L 18082:127.0.0.1:18082 <host>` then
   `http://localhost:18082`, or `http://<Tailscale IPv4>:3444`. Use the IP, not
   the MagicDNS name: Caddy's HSTS upgrades that name to https and it fails.
3. Fix sign-in, unset `GYST_AUTH_DISABLED`, `docker compose up -d gyst-lifeops`.

If `GYST_TAILNET_IP` is unset the tailnet publish gets 403 (loopback only).
