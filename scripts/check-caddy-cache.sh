#!/bin/sh
# GYST-171: runs the repo proxy config (public site only) in the pinned caddy
# image against a synthetic upstream and checks the headers a browser would see.
# Needs docker and the caddy:2.10.2-alpine image; no network, nothing is built.
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# Keep only the public site; point it at the synthetic upstream.
awk '/^http:\/\/gyst/{p=1} p' Caddyfile | sed 's#gyst-lifeops:8080#127.0.0.1:9000#' > "$tmp/site.conf"
cat >> "$tmp/site.conf" <<'U'

:9000 {
	handle /static/ok.css {
		header Cache-Control "private, max-age=31536000, immutable"
		header X-Gyst-Asset immutable
		respond "ok"
	}
	handle /static/plain.css {
		respond "plain"
	}
	handle /today {
		header Cache-Control "no-store"
		respond "private"
	}
}
U
cat > "$tmp/run.sh" <<'R'
#!/bin/sh
caddy run --config /t/site.conf --adapter caddyfile >/dev/null 2>&1 &
sleep 2
get() { wget -S -O /dev/null --header='X-Forwarded-Proto: https' --header='Host: gyst.zaylolabs.com' "$@" 2>&1 | sed 's/^ *//' | grep -iE '^(cache-control|x-gyst-asset):' || true; }
echo "== eligible"; get http://127.0.0.1:8081/static/ok.css
echo "== client marker"; get --header='X-Gyst-Asset: immutable' http://127.0.0.1:8081/static/plain.css
echo "== private"; get http://127.0.0.1:8081/today
R
out=$(docker run --rm --network none -v "$tmp:/t" caddy:2.10.2-alpine sh /t/run.sh)
echo "$out"
section() { echo "$out" | awk -v s="== $1" '$0==s{f=1;next} /^==/{f=0} f'; }
[ "$(section eligible | grep -ci '^cache-control')" = 1 ]
section eligible | grep -qi '^cache-control: private, max-age=31536000, immutable$'
! section eligible | grep -qi 'x-gyst-asset'
# a client-sent marker changes nothing; a private answer keeps no-store
section "client marker" | grep -qi '^cache-control: no-store$'
! section "client marker" | grep -qi 'immutable'
section private | grep -qi '^cache-control: no-store$'
! section private | grep -qi 'immutable'
echo "check-caddy-cache: ok"
