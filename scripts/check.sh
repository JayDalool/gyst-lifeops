#!/usr/bin/env bash
# Verification for gyst-lifeops.
#
# There is no Go toolchain installed on this host - Go exists only inside
# Docker (see Dockerfile, which builds from golang:1.27.5-bookworm). This script
# runs gofmt, go vet, and go test in a throwaway container against the working
# tree, and caches the module downloads in a named volume so repeat runs are
# fast.
#
# Usage: ./scripts/check.sh          # accent tokens + icon sprite (Node) + fmt + vet + test
#        ./scripts/check.sh test     # test only
set -euo pipefail

cd "$(dirname "$0")/.."

MODE="${1:-all}"
IMAGE="golang:1.27.5-bookworm"
CACHE="gyst-gomodcache"

docker volume create "$CACHE" >/dev/null

# The Go image has no Node, so 11 handler tests (TestCamera*, TestReviewScript*,
# TestLabVoiceScoreMaths) run food-camera.js through node and failed on every
# local run (GYST-326). Mount the host's node read-only instead of skipping them
# or installing packages: the tests still fail when node is missing.
NODE_BIN="$(command -v node || true)"
NODE_MOUNT=()
if [ -n "$NODE_BIN" ]; then
  NODE_MOUNT=(-v "$(readlink -f "$NODE_BIN")":/usr/local/bin/node:ro)
fi

run() {
  docker run --rm \
    "${NODE_MOUNT[@]}" \
    -v "$PWD":/app \
    -v "$CACHE":/go/pkg/mod \
    -w /app \
    "$IMAGE" sh -c "$1"
}

case "$MODE" in
  test) run 'go test ./...' ;;
  *)
    # Node runs on the host, like check-ui-shell.cjs and check-galaxy.cjs: the Go image has no Node (the host binary is mounted into it for go test).
    # The generated accent tokens and the icon sprite are checked first because they need no container (GYST-169).
    echo "==> accent tokens"
    node scripts/build-accents.cjs --check
    echo "==> icon sprite"
    node scripts/check-icons.cjs
    echo "==> gofmt"
    unformatted=$(run "gofmt -l .")
    if [ -n "$unformatted" ]; then
      echo "unformatted files:"; echo "$unformatted"; exit 1
    fi
    echo "==> go vet"
    run 'go vet ./...'
    echo "==> go test"
    run 'go test ./...'
    ;;
esac

echo "==> all checks passed"
