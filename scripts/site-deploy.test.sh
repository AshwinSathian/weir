#!/usr/bin/env bash
# `make site-deploy BRANCH=main` with a real git and make, and a fake pnpm, node and wrangler that
# note what runs, where and at which commit. CI runs it.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(cd "$(mktemp -d)" && pwd -P)
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
mkdir "$tmp/bin" "$tmp/origin"

cat > "$tmp/bin/fake" <<'FAKE'
#!/usr/bin/env bash
call="$(basename "$0") $*"
where=worktree
[[ "$PWD" != "$TMPDIR/repo"* ]] || where=checkout
echo "$call | $where $(git rev-parse HEAD)" >> "$CALLS"
[[ "$call" != ${LEAVES:-nothing}* ]] || echo x > left
[[ "$call" != ${BAD:-nothing}* ]]
FAKE
chmod +x "$tmp/bin/fake"
for tool in pnpm node wrangler; do cp "$tmp/bin/fake" "$tmp/bin/$tool"; done
export PATH="$tmp/bin:$PATH" TMPDIR="$tmp" CALLS

git() { command git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false "$@"; }
mkdir -p "$tmp/origin/site/scripts" "$tmp/origin/scripts"
cp "$here/Makefile" "$tmp/origin/"
cp "$here/scripts/site-deploy.sh" "$tmp/origin/scripts/"
echo x > "$tmp/origin/site/scripts/x"
git -C "$tmp/origin" init -q -b main
git -C "$tmp/origin" add .
git -C "$tmp/origin" commit -qm one
git clone -q "$tmp/origin" "$tmp/repo"
git -C "$tmp/origin" commit -qm two --allow-empty
sha=$(git -C "$tmp/origin" rev-parse HEAD)
# The checkout is behind, on another branch and dirty.
git -C "$tmp/repo" switch -qc other
echo dirty > "$tmp/repo/site/scripts/x"

n=0
# want <exit code of make: 0 or not> <what>: runs it and leaves the calls in $CALLS.
want() {
  n=$((n + 1))
  CALLS=$tmp/calls-$n
  got=0
  make -s -C "$tmp/repo" site-deploy BRANCH=main > "$tmp/out" 2>&1 || got=1
  [[ "$got" == "$1" ]] || { echo "FAIL $2: exit $got"; cat "$tmp/out"; exit 1; }
  if grep -v " | worktree $sha\$" "$CALLS"; then echo "FAIL $2: not in the worktree at origin/main"; exit 1; fi
  [[ "$(git -C "$tmp/repo" worktree list | wc -l)" -eq 1 ]] || { echo "FAIL $2: the worktree is still there"; exit 1; }
  echo "ok   $2"
}
live() { grep -c 'branch main |' "$CALLS" || true; }

want 0 "ships origin/main from a stale, dirty checkout of another branch"
[[ "$(live)" == 1 ]]
[[ "$(tail -n 4 "$CALLS" | cut -d' ' -f1-3 | paste -sd, -)" == "wrangler pages deploy,node scripts/live.mjs https://preflight.weir-site.pages.dev,wrangler pages deploy,node scripts/live.mjs https://weir.ashwinsathian.com" ]]
BAD="pnpm check" want 1 "a failed gate uploads nothing"
[[ "$(live)" == 0 ]]
BAD="node scripts/live.mjs https://preflight" want 1 "a wrong preview never reaches production"
[[ "$(live)" == 0 ]]
LEAVES="pnpm build" want 1 "a check that leaves a file behind uploads nothing"
[[ "$(live)" == 0 ]]
BAD="node scripts/live.mjs https://weir" want 1 "a wrong production fails"
if "$tmp/repo/scripts/site-deploy.sh" --in-worktree "$sha" > "$tmp/out" 2>&1; then echo "FAIL: ran in the checkout"; exit 1; fi
echo "ok   the inner step refuses the checkout itself"
