# Tailnet bind for Caddy port 3443 (GYST-109)

Caddy's tailnet site is published only on the host's Tailscale IPv4 address.
It is no longer on all interfaces, so LAN devices cannot reach it.

## What changes

- `docker-compose.yml` publishes `"${GYST_TAILNET_IP:?...}:3443:443"`.
  The address is never committed; it comes from the host environment file.
- With `GYST_TAILNET_IP` unset, `docker compose config -q` fails with the
  named message. There is no fallback to all interfaces.
- Only IPv4 is bound. Tailscale IPv6 clients fall back to IPv4.
- Stops working: `https://localhost:3443`, `<lan-ip>:3443`, and any monitor
  or flow that uses them. Use the MagicDNS name on the tailnet.
- Unchanged: the public site (Cloudflare tunnel to `gyst-caddy:8081`), the
  tailscale socket mount, the Caddy certificate, `GYST_TLS_HOSTNAME`.

## Before deploy (Jay, on the host)

1. `tailscale ip -4`: copy the IPv4 address.
2. Set `GYST_TAILNET_IP` to that address in the deploy environment file
   (permissions 600).
3. Find other users of port 3443: monitors, n8n flows, Shortcuts.
4. Bind probe, using an image already on the host and a TEST-NET address
   that is not on the host:
   `docker run --rm -p 192.0.2.1:39999:80 caddy:2.10.2-alpine true`
   If it fails with `cannot assign requested address`, a boot fix is needed first.

## Boot fix (if the probe fails)

Use a docker.service drop-in that waits for tailscaled before dockerd starts.
Do not change the host-wide `net.ipv4.ip_nonlocal_bind` sysctl: it changes
the host for everything.

## Deploy (Jay)

1. `docker compose exec -T gyst-lifeops /app/lifeops backup`; check `integrity_check ok`.
2. `docker compose up -d caddy` (gyst-lifeops is not recreated).

## Verify (Jay)

- `docker port gyst-caddy` and `sudo ss -ltn` show 3443 only on the Tailscale address (no `0.0.0.0` or `[::]`).
- A LAN device with Tailscale off gets connection refused on `<lan-ip>:3443`.
- A tailnet device opens `https://<MagicDNS-name>:3443/login` with a trusted certificate.
- `https://gyst.zaylolabs.com/login` still answers 200.
- The Health Shortcut returns `last_synced_at`.
- After a reboot, `gyst-caddy` is Up without a manual start.

## Rollback

Restore `"3443:443"` in the `caddy` ports, then `docker compose up -d caddy`.

## Tailscale address change

If the node re-registers and its IPv4 changes, the bind breaks. Update the
address in the environment file and run `docker compose up -d caddy`.
