#!/usr/bin/env bash
# Merge one of this repository's own pull requests: scripts/merge-pr.sh <number>
# .claude/settings.json lets sessions run this without a prompt and not
# `gh pr merge`, which would also take a stranger's pull request or one in
# another repository. An update by Dependabot is refused too: its code is a
# third party's, so somebody reads it and merges it with gh.
set -euo pipefail
repo=AshwinSathian/weir
owner=AshwinSathian

no() { echo "merge-pr: $*" >&2; exit 1; }
[[ $# -eq 1 && $1 =~ ^[1-9][0-9]*$ ]] || { echo "usage: scripts/merge-pr.sh <pull request number>" >&2; exit 2; }
n=$1

# The commit is read first. If the head moves while the checks are read, the
# merge below names the old commit and GitHub refuses it.
view=$(gh pr view "$n" -R "github.com/$repo" --json state,isDraft,isCrossRepository,author,headRefOid \
  --jq '[.state, .isDraft, .isCrossRepository, .author.login, .headRefOid] | map(tostring) | join(" ")')
read -r state draft fork author sha <<<"$view"
[ "$fork" = false ] || no "#$n comes from a fork"
[ "$author" = "$owner" ] || no "#$n is by $author, not $owner"
[ "$state" = OPEN ] || no "#$n is $state"
[ "$draft" = false ] || no "#$n is a draft"
[[ $sha =~ ^[0-9a-f]{40}$ ]] || no "#$n has no head commit"

# gh fails when there is no required check, so a base without one is refused.
checks=$(gh pr checks "$n" -R "github.com/$repo" --required --json name,bucket --jq '.[] | "\(.bucket) \(.name)"') ||
  no "cannot read the required checks of #$n"
[ -n "$checks" ] || no "#$n has no required check"
if grep -v '^pass ' <<<"$checks" >&2; then
  no "required checks of #$n are not green (above); wait with: gh pr checks $n --watch"
fi

gh pr merge "$n" -R "github.com/$repo" --merge --match-head-commit "$sha"
