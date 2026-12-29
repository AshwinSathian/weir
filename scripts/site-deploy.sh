#!/usr/bin/env bash
# `make site-deploy BRANCH=main`: production of the website, from origin/main and nothing else.
# Whatever is checked out here, it makes a new worktree at that commit and runs that commit's copy of
# this script in it: the whole site gate, the release check, an upload to the preview branch
# `preflight`, then the same files to production. scripts/live.mjs compares both with the build.
# SITE_PROJECT and SITE_URL come from the Makefile, which has checked them.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(pwd -P)
stop() { echo "site-deploy: $*" >&2; exit 1; }
# With a trap, bash waits for the step that runs before it stops.
trap 'exit 130' INT TERM HUP

if [[ $# -eq 0 ]]; then
  git fetch -q origin main
  sha=$(git rev-parse FETCH_HEAD)
  tree=$(cd "$(mktemp -d)" && pwd -P)
  trap 'cd "$root" && git worktree remove --force "$tree"' EXIT
  git worktree add -q --detach "$tree" "$sha"
  echo "site-deploy: origin/main is $sha, checked and shipped from $tree" >&2
  "$tree/scripts/site-deploy.sh" --in-worktree "$sha"
  exit 0
fi

[[ $# -eq 2 && "$1" == --in-worktree ]] || stop "usage: scripts/site-deploy.sh"
sha=$2
at_sha() { [[ -z "$(git status --porcelain)" && "$(git rev-parse HEAD)" == "$sha" ]]; }
if [[ "$(git rev-parse --absolute-git-dir)" == "$(cd "$(git rev-parse --git-common-dir)" && pwd -P)" ||
  "$(git rev-parse origin/main)" != "$sha" || -n "$(git status --porcelain --ignored)" ]] || ! at_sha; then
  stop "$root is not a new worktree at origin/main: run make site-deploy BRANCH=main"
fi

make site-check
cd site
node scripts/check.mjs release
at_sha || stop "the worktree changed during the checks, so nothing was uploaded"
wrangler pages deploy out --project-name "$SITE_PROJECT" --branch preflight
node scripts/live.mjs "https://preflight.$SITE_PROJECT.pages.dev"

# From here a signal to stop is ignored, so that production doesn't stay unchecked.
trap '' INT TERM HUP
wrangler pages deploy out --project-name "$SITE_PROJECT" --branch main || stop "the upload to production failed: run this again"
node scripts/live.mjs "$SITE_URL" ||
  stop "the preview was right and $SITE_URL is not, so look at the domain first (site/README.md, Deployment). Wrangler can't roll Pages back: to undo the content, revert it on main and run this again"
