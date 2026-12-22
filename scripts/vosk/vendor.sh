#!/usr/bin/env bash
# Fetches the two binaries behind the VX-1 lab page (GYST-293, parent GYST-272)
# and checks every byte against the pins in git. The binaries themselves are
# NOT in git (47 MB would stay in history for a temporary lab): only this
# script, web/lab_static/vosk/SHA256SUMS and web/lab_static/vosk/PROVENANCE are.
# The Dockerfile "vosk" stage runs this script, so a normal
# `docker compose build` fetches and verifies them with no manual step, and
# fails on any mismatch.
#
#   scripts/vosk/vendor.sh                 build web/lab_static/vosk/ (gitignored)
#   scripts/vosk/vendor.sh --out DIR       build into DIR instead (the Docker stage)
#   scripts/vosk/vendor.sh --check         build in a temp dir, verify every pin, and
#                                          confirm any files already in the repo match
#   scripts/vosk/vendor.sh --store DIR     also keep a verified copy in DIR
#                                          (/srv/server/artifacts/gyst/vosk for rebuilds)
#   scripts/vosk/vendor.sh --from DIR      take the two files from a --store copy
#                                          instead of the network (same SHA256SUMS check)
#
# The model repack (tar.gz) is byte-reproducible only with the tooling of the
# image named below, so the script refuses to build it anywhere else:
#   docker run --rm -v "$PWD":/app -w /app golang:1.27.5-bookworm scripts/vosk/vendor.sh --check
set -euo pipefail

# The one place the repacked tar.gz pin is produced (same image as the
# Dockerfile builder, so no new base image). GNU tar and gzip versions below
# are what that image ships; security vet GYST-293 condition (c).
TOOLING_IMAGE="golang:1.27.5-bookworm"
TOOLING_TAR="tar (GNU tar) 1.34"
TOOLING_GZIP="gzip 1.12"

# Source pins. Upstream: vosk-browser 0.0.8, commit 9408929cf175, Apache-2.0.
NPM_TARBALL=https://registry.npmjs.org/vosk-browser/-/vosk-browser-0.0.8.tgz
NPM_SHA512=75ff4cb82862ad418ac4fffee24f2d055ea124e89cf0845d257bfae3e113d147b909d74eccb6483621ce58291aefae600731c958db502a06986a44b415764824
VOSKJS_SHA256=29504515526e974f4cb053cf08811c4de5fb2a74007c0a5a957db50eaa8d5d0c
UPSTREAM_COMMIT=9408929cf175
UPSTREAM_RAW=https://raw.githubusercontent.com/ccoreilly/vosk-browser/$UPSTREAM_COMMIT
COPYING_SHA256=bb618af833c817ab01c1564bd3ec75ba4b4f9cf30910a4a2168e30a674ee8cc6
NOTICE_SHA256=31dac6be41950e1c649686f51a1fe1b47c9cdcd993def80bd104f85df2badd5c
MODEL=vosk-model-small-en-us-0.15
MODEL_ZIP_URL=https://alphacephei.com/vosk/models/$MODEL.zip
MODEL_ZIP_SHA256=30f26242c4eb449f948e42cb302dd7a686cb29a3423a8367f99ff41780942498

repo=$(cd "$(dirname "$0")/../.." && pwd)
pins=$repo/web/lab_static/vosk
out=$pins
store=
from=
check=0
while [ $# -gt 0 ]; do
  case "$1" in
    --out) out=${2:?--out needs a directory}; shift 2 ;;
    --store) store=${2:?--store needs a directory}; shift 2 ;;
    --from) from=${2:?--from needs a directory}; shift 2 ;;
    --check) check=1; shift ;;
    *) echo "usage: $0 [--check] [--out DIR] [--store DIR] [--from DIR]" >&2; exit 2 ;;
  esac
done

fail() { echo "vosk vendor: $*" >&2; exit 1; }

# Every download: HTTPS only, and a non-2xx answer is an error (GYST-293 vet).
fetch() { curl --fail --proto '=https' --tlsv1.2 -sS -L -o "$2" "$1"; }

pin_of() { awk -v f="$1" '$2 == f { print $1 }' "$pins/SHA256SUMS"; }
want_js=$(pin_of vosk.js)
want_tgz=$(pin_of "$MODEL.tar.gz")
[ -n "$want_js" ] && [ -n "$want_tgz" ] || fail "SHA256SUMS must list vosk.js and $MODEL.tar.gz"
[ "$want_js" = "$VOSKJS_SHA256" ] || fail "SHA256SUMS vosk.js differs from the pin in this script"

sha256_of() { sha256sum "$1" | awk '{ print $1 }'; }
expect() { [ "$(sha256_of "$1")" = "$2" ] || fail "$3: sha256 mismatch (expected $2)"; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
[ "$check" = 1 ] && out=$work/out
mkdir -p "$out"

if [ -n "$from" ]; then
  echo "== use verified copy from $from"
  cp "$from/vosk.js" "$from/$MODEL.tar.gz" "$out/"
  expect "$out/vosk.js" "$want_js" vosk.js
  expect "$out/$MODEL.tar.gz" "$want_tgz" "$MODEL.tar.gz"
else
  [ "$(tar --version | head -n1)" = "$TOOLING_TAR" ] && [ "$(gzip --version | head -n1)" = "$TOOLING_GZIP" ] ||
    fail "the model repack needs the tooling of $TOOLING_IMAGE ($TOOLING_TAR, $TOOLING_GZIP)"

  echo "== vosk.js from the npm tarball"
  fetch "$NPM_TARBALL" "$work/vosk-browser.tgz"
  [ "$(sha512sum "$work/vosk-browser.tgz" | awk '{ print $1 }')" = "$NPM_SHA512" ] || fail "npm tarball sha512 mismatch"
  tar -xzf "$work/vosk-browser.tgz" -C "$work" package/dist/vosk.js
  expect "$work/package/dist/vosk.js" "$VOSKJS_SHA256" vosk.js
  cp "$work/package/dist/vosk.js" "$out/vosk.js"

  echo "== upstream COPYING and NOTICE at $UPSTREAM_COMMIT"
  fetch "$UPSTREAM_RAW/COPYING" "$work/COPYING"
  fetch "$UPSTREAM_RAW/NOTICE" "$work/NOTICE"
  expect "$work/COPYING" "$COPYING_SHA256" COPYING
  expect "$work/NOTICE" "$NOTICE_SHA256" NOTICE

  echo "== $MODEL"
  fetch "$MODEL_ZIP_URL" "$work/model.zip"
  expect "$work/model.zip" "$MODEL_ZIP_SHA256" "$MODEL.zip"
  mkdir "$work/model"
  # python3 -I: no site or user code; zipfile refuses paths that leave the folder.
  python3 -I -c 'import sys, zipfile; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])' "$work/model.zip" "$work/model"
  [ "$(ls "$work/model")" = "$MODEL" ] || fail "the zip must hold exactly one top-level folder, $MODEL (vosk strips it)"
  [ -z "$(find "$work/model" \( -name '._*' -o -name '__MACOSX' -o -name '.DS_Store' \))" ] || fail "the zip holds resource-fork files"
  find "$work/model" -type d -exec chmod 755 {} +
  find "$work/model" -type f -exec chmod 644 {} +
  # Every member against PROVENANCE, so a swapped file shows by name.
  (cd "$work/model" && find "$MODEL" -type f -exec sha256sum {} + | LC_ALL=C sort -k2) > "$work/members.sums"
  awk '$1 == "member_sha256" { print $2 "  " $3 }' "$pins/PROVENANCE" > "$work/members.want"
  cmp -s "$work/members.sums" "$work/members.want" || { diff "$work/members.want" "$work/members.sums" >&2 || true; fail "model member hashes differ from PROVENANCE"; }
  # Deterministic repack: sorted names, zero times and owners, gzip without name/time.
  tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --format=gnu -cf - -C "$work/model" "$MODEL" |
    gzip -n -9 > "$out/$MODEL.tar.gz"
  expect "$out/$MODEL.tar.gz" "$want_tgz" "$MODEL.tar.gz"
fi

if [ -n "$store" ]; then
  mkdir -p "$store"
  cp "$out/vosk.js" "$out/$MODEL.tar.gz" "$pins/SHA256SUMS" "$pins/PROVENANCE" "$store/"
  echo "== verified copy kept in $store"
fi

if [ "$check" = 1 ]; then
  for f in vosk.js "$MODEL.tar.gz"; do
    [ ! -e "$pins/$f" ] || cmp -s "$pins/$f" "$out/$f" || fail "$pins/$f differs from the verified build"
  done
fi
echo "vosk files verified against web/lab_static/vosk/SHA256SUMS and PROVENANCE"
