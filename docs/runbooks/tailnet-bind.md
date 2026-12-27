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

1. Address check. This is the first command, and it must pass before any `docker compose up`.
   It refuses anything that is not one IPv4 address in 100.64.0.0/10 (the Tailscale range),
   including `0.0.0.0`, `::`, `127.0.0.1`, LAN addresses, empty values and lists:

   ```bash
   python3 -c 'import ipaddress,os,sys
   try: a=ipaddress.ip_address(os.environ.get("GYST_TAILNET_IP",""))
   except ValueError: sys.exit(1)
   sys.exit(0 if a.version==4 and a in ipaddress.ip_network("100.64.0.0/10") else 1)' \
     && echo "GYST_TAILNET_IP ok" || echo "REFUSE: GYST_TAILNET_IP must be one IPv4 address in 100.64.0.0/10"
   ```

   Run it with the value exported, for example `set -a; . <deploy env file>; set +a`
   (do not print the file). If it prints REFUSE, stop; do not run `docker compose up`.
2. `tailscale ip -4`: copy the IPv4 address. Put it in `GYST_TAILNET_IP` in the deploy
   environment file (permissions 600), then run step 1 again.
   Compose itself does not validate the value, so step 1 is the only pre-up check.
   The post-deploy `ss` check below stays as the second catch.
3. Find other users of port 3443: monitors, n8n flows, Shortcuts.
4. Bind probe, using an image already on the host and a TEST-NET address
   that is not on the host:
   `docker run --rm -p 192.0.2.1:39999:80 caddy:2.10.2-alpine true`
   (a documentation address that is not on the host. Failing with `cannot
   assign requested address` is the expected result here, and it is the case
   the boot fix below covers.)
   If it fails with `cannot assign requested address`, a boot fix is needed first.

## Boot fix (if the probe fails)

Use a docker.service drop-in that waits until the Tailscale address is actually
on the interface before dockerd starts, for example an `ExecStartPre` that loops
on `ip -4 addr show` until `GYST_TAILNET_IP` appears (with a timeout). Starting
tailscaled first is not enough: the address must be present. Do not change the
host-wide `net.ipv4.ip_nonlocal_bind` sysctl: it changes the host for everything.
After a reboot, check `ip -4 addr show`, `docker port gyst-caddy` and
`docker port gyst-lifeops` (its 3444 recovery publish also needs the Tailscale
address at start, GYST-230) before trusting the bind.

## Deploy (Jay)

1. `docker compose exec -T gyst-lifeops /app/lifeops backup`; check `integrity_check ok`.
2. `docker compose up -d caddy` (gyst-lifeops is not recreated).

## Verify (Jay)

- `docker port gyst-caddy` and `sudo ss -ltn` show 3443 only on the Tailscale address (no `0.0.0.0` or `[::]`).
- A LAN device with Tailscale off gets connection refused on `<lan-ip>:3443`.
- A tailnet device opens `https://<MagicDNS-name>:3443/login` with a trusted certificate.
- `https://gyst.zaylolabs.com/login` still answers 200.
- The Health Shortcut returns `last_synced_at`.
- After a reboot, `gyst-caddy` and `gyst-lifeops` are Up without a manual start.

## Rollback (Jay only)

Rollback restores the all-interfaces mapping, so the LAN can reach the tailnet
site again. Only Jay decides that, and records the reason. Restore `"3443:443"`
in the `caddy` ports, then `docker compose up -d caddy`. Do not roll back
without that decision.

## Tailscale address change

If the node re-registers and its IPv4 changes, the bind breaks. Jay updates the
address in the environment file, runs the address check from "Before deploy" step 1,
then the same deploy and verify steps. The owner runs it, not an agent.
