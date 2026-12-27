#!/usr/bin/env bash
# Prints the CHANGELOG section of a release tag, without its heading, for the
# GitHub release notes (#432). It fails, and prints nothing, when the
# CHANGELOG has no section for the tag or the section is empty.
#
# Usage: scripts/release-notes.sh <tag> [changelog]
set -euo pipefail

tag=${1:-}
changelog=${2:-CHANGELOG.md}
if [[ -z "$tag" ]]; then
  echo "usage: release-notes.sh <tag> [changelog]" >&2
  exit 2
fi
# Only a release tag has notes; "Unreleased" is a heading, not a release.
if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "release-notes.sh: $tag is not a release tag (vX.Y.Z)" >&2
  exit 2
fi

# A section starts at "## <tag>" or "## <tag> - <title>" and ends at the next
# "## " heading. Blank lines around it are dropped.
notes=$(awk -v tag="$tag" '
  /^## / {
    if (on) exit
    if ($2 == tag && ($3 == "" || $3 == "-")) { on = 1; next }
  }
  on { lines[++n] = $0 }
  END {
    first = 1; while (first <= n && lines[first] ~ /^[[:space:]]*$/) first++
    last = n;  while (last >= first && lines[last] ~ /^[[:space:]]*$/) last--
    for (i = first; i <= last; i++) print lines[i]
  }
' "$changelog")

if [[ -z "$notes" ]]; then
  echo "release-notes.sh: $changelog has no notes for $tag" >&2
  exit 1
fi
printf '%s\n' "$notes"
