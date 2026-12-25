#!/usr/bin/env bash
# GYST-219: fail when git tracks the root data folder or a key-like file.
# Reads only the index's path names (git ls-files -z); never opens a tracked
# object or a working-tree file, so no secret can reach the log. Mirrors the
# .gitignore rules, which only stop new "git add"; this catches `git add -f`.
# Run from the repository root (or any directory inside the work tree).
set -u
LC_ALL=C

list=$(mktemp) || exit 1
trap 'rm -f "$list"' EXIT

# A listing failure must fail the check, never read as "nothing tracked".
if ! git ls-files -z >"$list"; then
  echo "check-no-key-files: git ls-files failed" >&2
  exit 1
fi

found=0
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

if [ "$found" -ne 0 ]; then
  echo "Remove it from the index (git rm --cached) and keep it out of git." >&2
  exit 1
fi
echo "check-no-key-files: no tracked data-folder or key-like files"
