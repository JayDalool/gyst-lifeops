# Sign-in off (recovery) - GYST-230

`GYST_AUTH_DISABLED=1` lets you in when sign-in is broken. While it is on,
anyone who can reach the recovery address can read and change all data with no
sign-in. Use it for minutes, not days.

The setting lives in the host's env file. Jay opens that file himself in a
normal terminal; agents never read it, and this page shows no value from it.

## What answers where (the c4 answer)

- Pages are answered only on a second listener: `internal/app/cli.go:108-130`
  (`newServers`; the recovery server is built at lines 123-128). The handler
  checks `onRecoveryListener` (`internal/handlers/middleware.go:96`) and the
  Host list (`recoveryHostOK`, `middleware.go:110-125`) in `Authenticated`
  (`middleware.go:157`; the check is at line 171). The app knows which listener accepted the connection,
  which a client cannot choose (`middleware.go:91-94`).
- That listener (container port 8082) is published only on `127.0.0.1:18082`
  (`docker-compose.yml:27`) and `<Tailscale IPv4>:3444`
  (`docker-compose.yml:28`). The only other publish is Caddy's tailnet 3443
  (`docker-compose.yml:72`). Caddy never proxies 8082: both sites
  (`Caddyfile:3` and `Caddyfile:18`) proxy to `gyst-lifeops:8080`
  (`Caddyfile:11`, `Caddyfile:36`).
- The public address Jay chose (never `0.0.0.0` or `[::]`) is tested:
  `internal/config/recovery_boundary_test.go:59-76` fails if the 8082 publish
  is on every interface or is not exactly two publishes; lines 45-57 pin both
  bindings, lines 87-98 pin the Caddy proxy target.
- The normal address (both Caddy sites) answers only `/api/health*`,
  `/api/automation/events` and `/calendar/feed/*`, each with its own
  credential (`middleware.go:58`, `authExemptPath`; `middleware.go:172-175`
  routes them through, lines 164-167). Everything else, `/login` and `/logout` included, gets
  403 (`refuseAuthOffAddress`, `middleware.go:129-134`, called at line 172).
- On the recovery address a Host not in {localhost, 127.0.0.1, ::1, the
  Tailscale IP} gets 403 (DNS rebinding; `middleware.go:171-173`), and a
  state-changing request from another site or with an Origin other than
  `http://<Host>` gets 403 and writes nothing (`middleware.go:175-184`, via
  `requireSameOrigin`, `middleware.go:37-47`).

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
