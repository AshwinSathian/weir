#!/usr/bin/env bash
# scripts/merge-pr.sh against a fake gh (needs jq). CI runs it.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
sha=$(printf 'a%.0s' {1..40})

cat > "$tmp/gh" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
[ "$1" = pr ] && [ "$4 $5" = "-R github.com/AshwinSathian/weir" ] || { echo "fake gh: $*" >&2; exit 9; }
jqarg= prev=
for a in "$@"; do
  [ "$prev" != --jq ] || jqarg=$a
  prev=$a
done
case $2 in
  view) jq -r "$jqarg" <<<"$VIEW" ;;
  checks)
    [ -n "$CHECKS" ] || { echo "no required checks reported" >&2; exit 1; }
    jq -r "$jqarg" <<<"$CHECKS" ;;
  merge)
    echo "$*" > "$MERGED"
    [ "$prev" = "$HEAD_NOW" ] || { echo "head branch was modified" >&2; exit 1; } ;;
esac
FAKE
chmod +x "$tmp/gh"
export PATH="$tmp:$PATH" MERGED VIEW CHECKS HEAD_NOW

good_view='{"state":"OPEN","isDraft":false,"isCrossRepository":false,"author":{"login":"AshwinSathian"},"headRefOid":"'$sha'"}'
good_checks='[{"name":"check","bucket":"pass"}]'
cases=0
fresh() { VIEW=$good_view CHECKS=$good_checks HEAD_NOW=$sha; }

# want <merged|refused> <what> <asked|never>, then the arguments of merge-pr.sh.
# asked/never: whether gh was told to merge at all.
want() {
  local result=$1 what=$2 asked=$3 got=merged merge=never
  shift 3
  cases=$((cases + 1))
  MERGED=$tmp/merged-$cases
  scripts/merge-pr.sh "$@" >"$tmp/out" 2>&1 || got=refused
  [ ! -e "$MERGED" ] || merge=asked
  [ "$got $merge" = "$result $asked" ] || { echo "FAIL $what: $got, merge $merge"; cat "$tmp/out"; exit 1; }
  echo "ok   $what"
}

fresh; want merged "good pull request" asked 7
[ "$(cat "$MERGED")" = "pr merge 7 -R github.com/AshwinSathian/weir --merge --match-head-commit $sha" ]
fresh; HEAD_NOW=moved; want refused "head moved after it was read" asked 7
fresh; VIEW=${VIEW/'"isCrossRepository":false'/'"isCrossRepository":true'}; want refused "fork" never 7
fresh; VIEW=$(jq -c '.author.login="stranger"' <<<"$VIEW"); want refused "other author" never 7
fresh; VIEW=$(jq -c '.author.login="app/dependabot"' <<<"$VIEW"); want refused "Dependabot" never 7
fresh; VIEW=$(jq -c '.isDraft=true' <<<"$VIEW"); want refused "draft" never 7
fresh; VIEW=$(jq -c '.state="CLOSED"' <<<"$VIEW"); want refused "closed" never 7
for bucket in fail pending cancel skipping; do
  fresh; CHECKS=$(jq -c --arg b "$bucket" '. + [{name:"other",bucket:$b}]' <<<"$CHECKS")
  want refused "required check: $bucket" never 7
done
fresh; CHECKS=; want refused "no required check" never 7
fresh; CHECKS='[]'; want refused "empty list of checks" never 7
fresh
want refused "no argument" never
want refused "not a number" never https://github.com/a/b/pull/7
want refused "an option" never --admin
want refused "two arguments" never 7 --admin
