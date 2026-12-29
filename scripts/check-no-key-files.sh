#!/usr/bin/env bash
# GYST-219: fail when git tracks the root data folder or a key-like file.
# Reads only the index's path names (git ls-files -z); never opens a tracked
# object or a working-tree file, so no secret can reach the log. Mirrors the
# .gitignore rules, which only stop new "git add"; this catches `git add -f`.
# Run from any directory inside the work tree: scan moves to the repository
# top level first, because git ls-files lists only the current subtree, which
# would let a tracked root file pass unseen (GYST-219 review finding).
set -u
LC_ALL=C

tmp_dirs=()
cleanup() {
  [ "${#tmp_dirs[@]}" -gt 0 ] && rm -rf "${tmp_dirs[@]}"
}
trap cleanup EXIT

# Scans the whole index of the repository containing the current directory.
scan() {
  local list name lower top found=0
  # No top level (not a repository) must fail, never read as "nothing tracked".
  if ! top=$(git rev-parse --show-toplevel); then
    echo "check-no-key-files: not inside a git work tree" >&2
    return 1
  fi
  list=$(mktemp) || return 1
  tmp_dirs+=("$list")

  # A listing failure must fail the check, never read as "nothing tracked".
  if ! git -C "$top" ls-files -z >"$list"; then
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
# that silently passes everything would look green. Plant one
# empty dummy file per rule (no key material, no content at all) in its own
# scratch repo, force-added like a real bypass, and require scan to fail with
# the exact escaped name. One case per rule so dropping a suffix or the data
# folder from the case list in scan cannot stay green.
planted_cases=(
  'data/placeholder.txt'
  'data/nested/deep.txt'
  'planted.key'
  'planted.pem'
  'planted.p12'
  'planted.pfx'
  'sub/dir/nested.pem'
  'UPPER.KEY'
  'UPPER.PFX'
  'space name.key'
  $'new\nline.pfx'
)

self_fail() {
  echo "check-no-key-files: SELF-TEST FAILED: $1" >&2
  return 1
}

# new_scratch DIR_VAR: creates an empty scratch repo and sets DIR_VAR to it.
new_scratch() {
  local d
  d=$(mktemp -d) || return 1
  tmp_dirs+=("$d")
  git -C "$d" init -q || return 1
  printf -v "$1" '%s' "$d"
}

# plant SCRATCH NAME: empty file at NAME, force-added to the index.
plant() {
  mkdir -p "$1/$(dirname -- "$2")" || return 1
  : >"$1/$2" || return 1
  git -C "$1" add -f -- "$2" || return 1
}

self_test() {
  local scratch out name expected

  for name in "${planted_cases[@]}"; do
    new_scratch scratch || return 1
    plant "$scratch" "$name" || return 1
    expected=$(printf 'tracked file not allowed: %q' "$name")
    if out=$(cd "$scratch" && scan 2>&1); then
      self_fail "$(printf '%q' "$name") was not rejected"
      return 1
    fi
    printf '%s\n' "$out" | grep -Fxq -- "$expected" ||
      { self_fail "missing exact line for $(printf '%q' "$name")"; return 1; }
  done

  # Run from a subdirectory: a root-level key file must still be caught.
  new_scratch scratch || return 1
  plant "$scratch" 'sub/ordinary.txt' || return 1
  plant "$scratch" 'root.key' || return 1
  if out=$(cd "$scratch/sub" && scan 2>&1); then
    self_fail "root.key missed when run from a subdirectory"
    return 1
  fi
  printf '%s\n' "$out" | grep -Fxq 'tracked file not allowed: root.key' ||
    { self_fail "subdirectory run did not name root.key"; return 1; }

  # A clean index passes, and a git failure fails (never a false pass).
  new_scratch scratch || return 1
  plant "$scratch" 'sub/ordinary.txt' || return 1
  (cd "$scratch" && scan >/dev/null 2>&1) ||
    { self_fail "clean index was rejected"; return 1; }
  if (cd "$scratch" && GIT_DIR="$scratch/no-such-git-dir" scan >/dev/null 2>&1); then
    self_fail "git failure read as a pass"
    return 1
  fi

  echo "check-no-key-files: self-test ok (${#planted_cases[@]} planted rules, subdirectory run, clean and git-failure cases)"
}

self_test || exit 1
scan || exit 1
