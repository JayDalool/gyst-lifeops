#!/usr/bin/env bash
# GYST-219: fail when git tracks the root data folder or a key-like file.
# Reads only the index's path names (git ls-files -z); never opens a tracked
# object or a working-tree file, so no secret can reach the log. Mirrors the
# .gitignore rules, which only stop new "git add"; this catches `git add -f`.
# Run from the repository root (or any directory inside the work tree).
set -u
LC_ALL=C

tmp_dirs=()
cleanup() {
  [ "${#tmp_dirs[@]}" -gt 0 ] && rm -rf "${tmp_dirs[@]}"
}
trap cleanup EXIT

# Scans the index of the repository in the current directory.
scan() {
  local list name lower found=0
  list=$(mktemp) || return 1
  tmp_dirs+=("$list")

  # A listing failure must fail the check, never read as "nothing tracked".
  if ! git ls-files -z >"$list"; then
    echo "check-no-key-files: git ls-files failed" >&2
    rm -f "$list"
    return 1
  fi

  while IFS= read -r -d '' name; do
    lower=${name,,}
    case "$lower" in
      data/* | *.key | *.pem | *.p12 | *.pfx)
        # %q escapes spaces and control characters so a hostile name cannot
        # forge extra log lines.
        printf 'tracked file not allowed: %q\n' "$name"
        found=1
        ;;
    esac
  done <"$list"
  # scan runs inside $(...) in the self-test; the EXIT trap does not fire in
  # that subshell, so scan removes its own list file (GYST-219).
  rm -f "$list"

  if [ "$found" -ne 0 ]; then
    echo "Remove it from the index (git rm --cached) and keep it out of git." >&2
    return 1
  fi
  echo "check-no-key-files: no tracked data-folder or key-like files"
}

# GYST-219 self-test: CI never plants a bad file, so without this a check
# that silently passes everything would look green. Plant one dummy
# key-named file (placeholder text, not key material) in a scratch repo and
# require scan to fail on it, naming it.
self_test() {
  local scratch out
  scratch=$(mktemp -d) || return 1
  tmp_dirs+=("$scratch")
  git -C "$scratch" init -q || return 1
  printf 'placeholder, not a key\n' >"$scratch/planted.key"
  git -C "$scratch" add planted.key || return 1
  if out=$(cd "$scratch" && scan 2>&1); then
    echo "check-no-key-files: SELF-TEST FAILED: planted.key was not rejected" >&2
    return 1
  fi
  case "$out" in
    *"tracked file not allowed: planted.key"*) ;;
    *)
      echo "check-no-key-files: SELF-TEST FAILED: unexpected output" >&2
      return 1
      ;;
  esac
  echo "check-no-key-files: self-test ok (planted key-named file rejected)"
}

self_test || exit 1
scan || exit 1
