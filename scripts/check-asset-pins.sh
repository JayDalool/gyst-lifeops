#!/bin/sh
# GYST-171: the pin ledger only grows. Every "file?v=pin" hash at BASE must still be
# in web/static/asset-pins.json with the same hash, so a pin never changes meaning.
# Usage: scripts/check-asset-pins.sh BASE   (a git revision; the PR base tip, or the
# push's "before" sha). Fails closed when BASE cannot be read.
set -eu
cd "$(dirname "$0")/.."
base="${1:?usage: check-asset-pins.sh BASE}"
git rev-parse --verify --quiet "$base^{commit}" >/dev/null || { echo "asset-pins: cannot read BASE $base" >&2; exit 1; }
if ! old=$(git show "$base:web/static/asset-pins.json" 2>/dev/null); then
	# Bootstrap: BASE exists but has no ledger yet.
	echo "asset-pins: no ledger at BASE, first ledger accepted"
	exit 0
fi
OLD="$old" python3 - <<'PY'
import json, os, sys
old = json.loads(os.environ["OLD"])["history"]
new = json.load(open("web/static/asset-pins.json"))["history"]
bad = [k for k, h in old.items() if new.get(k) != h]
if bad:
    print("asset-pins: pins removed or rewritten:", ", ".join(sorted(bad)), file=sys.stderr)
    sys.exit(1)
print("asset-pins: ok (%d pins kept, %d new)" % (len(old), len(set(new) - set(old))))
PY
