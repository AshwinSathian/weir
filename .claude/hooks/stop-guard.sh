#!/usr/bin/env bash
# Stop: fires at the end of every turn. On a card branch it blocks (exit 2 +
# stderr) when tracked files have uncommitted changes, so a session never ends
# with work only in the tree, and when the branch has commits but
# docs/progress/LOG.md was not updated on it.
input=$(cat)
case "$input" in *'"stop_hook_active":true'*|*'"stop_hook_active": true'*) exit 0 ;; esac

check() (
  cd "$1" 2>/dev/null || exit 0
  branch=$(git rev-parse --abbrev-ref HEAD 2>/dev/null) || exit 0
  case "$branch" in card/*) ;; *) exit 0 ;; esac
  if [ -n "$(git status --porcelain --untracked-files=no 2>/dev/null)" ]; then
    cat >&2 <<MSG
Card branch $branch has uncommitted changes to tracked files:
$(git status --short --untracked-files=no | head -20)
Commit them (or revert them on purpose) before ending the turn. If you are pausing for the user, commit with a LOG entry marked "blocked".
MSG
    exit 2
  fi
  base=$(git merge-base HEAD origin/main 2>/dev/null || git merge-base HEAD main 2>/dev/null) || exit 0
  [ -n "$(git rev-list "$base"..HEAD 2>/dev/null)" ] || exit 0
  if git diff --name-only "$base"..HEAD | grep -qx 'docs/progress/LOG.md'; then exit 0; fi
  cat >&2 <<MSG
Card branch $branch has commits but docs/progress/LOG.md was not updated on it.
Before ending the session run /handoff (or /handoff split if the card overran).
If you are only pausing to wait for the user, append a LOG entry with outcome "blocked" and the question, update STATUS, commit, then stop.
MSG
  exit 2
)

# CLAUDE_PROJECT_DIR stays at the main checkout after a session enters a
# worktree; only the input's cwd follows it there. Check cwd too, but only when
# it is a worktree of this repository: git status in another repository would
# run that repository's config (core.fsmonitor) and gate its branches.
project=${CLAUDE_PROJECT_DIR:-.}
common_dir() { git -C "$1" rev-parse --path-format=absolute --git-common-dir 2>/dev/null; }
check "$project" || exit 2
cwd=$(printf '%s' "$input" | jq -r '.cwd // empty' 2>/dev/null)
[ -n "$cwd" ] || exit 0
repo=$(common_dir "$project")
[ -n "$repo" ] && [ "$(common_dir "$cwd")" = "$repo" ] || exit 0
check "$cwd" || exit 2
exit 0
