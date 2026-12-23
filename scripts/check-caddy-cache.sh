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
# The tailnet site is the first block, without its certificate setting (the
# tailscale daemon is not here), served on a plain port.
awk '/^https:/{p=1} p{print} p&&/^}/{exit}' Caddyfile \
	| sed -e 's#gyst-lifeops:8080#127.0.0.1:9000#' -e 's#^https://.*{$#:8082 {#' \
	| awk '/^\ttls \{/{skip=1} !skip{print} skip&&/^\t\}/{skip=0}' > "$tmp/tail.conf"
cat "$tmp/tail.conf" >> "$tmp/site.conf"
cat >> "$tmp/site.conf" <<'U'

:9000 {
	# What Go sends for an eligible file: the long value plus the marker.
	handle /static/ok.css {
		header Cache-Control "private, max-age=31536000, immutable"
		header X-Gyst-Asset immutable
		respond "ok"
	}
	# Go answers an unchanged eligible file 304 with the same two headers.
	handle /static/nm.css {
		header Cache-Control "private, max-age=31536000, immutable"
		header X-Gyst-Asset immutable
		respond 304
	}
	handle /static/plain.css {
		respond "plain"
	}
	# Lines app.go sets today on these two (static_cache.go leaves them alone).
	handle /favicon.ico {
		header Cache-Control "public, max-age=86400"
		respond "ico"
	}
	handle /service-worker.js {
		header Cache-Control "no-cache"
		respond "sw"
	}
	# the redirect target is a dead port so wget stops after the first answer
	handle /static/dir {
		redir http://127.0.0.1:1/ 301
	}
	handle /today {
		header Cache-Control "no-store"
		respond "private"
	}
	handle {
		respond "missing" 404
	}
}
U
cat > "$tmp/run.sh" <<'R'
#!/bin/sh
caddy run --config /t/site.conf --adapter caddyfile >/dev/null 2>&1 &
sleep 2
get() { wget -S -O /dev/null --header='X-Forwarded-Proto: https' --header='Host: gyst.zaylolabs.com' "$@" 2>&1 | sed 's/^ *//' | grep -iE '^(cache-control|x-gyst-asset):' || true; }
# busybox wget prints no headers for a 304 or an error, so those use raw nc;
# the sleep keeps the client open, else Caddy cancels the proxied request.
raw() { (printf '%s %s HTTP/1.1\r\nHost: gyst.zaylolabs.com\r\nX-Forwarded-Proto: https\r\nConnection: close\r\n\r\n' "$1" "$2"; sleep 1) | nc -w 3 127.0.0.1 "$3" | tr -d '\r' | grep -iE '^(cache-control|x-gyst-asset):' || true; }
P=http://127.0.0.1:8081
T=http://127.0.0.1:8082
echo "== eligible"; get $P/static/ok.css
echo "== head"; get --spider $P/static/ok.css
echo "== not modified"; raw GET /static/nm.css 8081
echo "== client marker"; get --header='X-Gyst-Asset: immutable' $P/static/plain.css
echo "== private"; get $P/today
echo "== favicon"; get $P/favicon.ico
echo "== worker"; get $P/service-worker.js
echo "== redirect"; raw GET /static/dir 8081
echo "== error"; raw GET /static/nope.css 8081
echo "== tail eligible"; get $T/static/ok.css
echo "== tail not modified"; raw GET /static/nm.css 8082
echo "== tail client marker"; get --header='X-Gyst-Asset: immutable' $T/static/plain.css
R
out=$(docker run --rm --network none -v "$tmp:/t" caddy:2.10.2-alpine sh /t/run.sh)
echo "$out"
section() { echo "$out" | awk -v s="== $1" '$0==s{f=1;next} /^==/{f=0} f'; }
LONG='private, max-age=31536000, immutable'
# exactly one Cache-Control line with this value and no marker
one() { [ "$(section "$1" | grep -ci '^cache-control')" = 1 ]; section "$1" | grep -qix "cache-control: $2"; ! section "$1" | grep -qi 'x-gyst-asset'; }
one eligible "$LONG"
one head "$LONG"
one "not modified" "$LONG"
one "tail eligible" "$LONG"
one "tail not modified" "$LONG"
# a client-sent marker changes nothing; private, redirect and error keep no-store
one "client marker" 'no-store'
# the upstream's own no-store follows Caddy's, as today (two lines)
section private | grep -qix 'cache-control: no-store'
! section private | grep -qi 'immutable'
one redirect 'no-store'
one error 'no-store'
# the tailnet site sends nothing for an answer Go did not mark
! section "tail client marker" | grep -qiE 'immutable|x-gyst-asset'
# favicon and worker keep today's two lines (no-store from Caddy, then Go's own)
[ "$(section favicon | grep -ci '^cache-control')" = 2 ]
section favicon | grep -qix 'cache-control: no-store'
section favicon | grep -qix 'cache-control: public, max-age=86400'
[ "$(section worker | grep -ci '^cache-control')" = 2 ]
section worker | grep -qix 'cache-control: no-store'
section worker | grep -qix 'cache-control: no-cache'
! section favicon | grep -qi 'immutable'
! section worker | grep -qi 'immutable'
echo "check-caddy-cache: ok"
