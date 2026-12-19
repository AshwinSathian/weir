#!/usr/bin/env bash
# Lists requirement, invariant and threat IDs that no test cites (docs/07 §1 rule 1).
# Report mode by default; TRACE_STRICT=1 makes uncited IDs fail (`make check` sets it).
#
# A citation counts only inside the doc comment or body of a top-level Test or
# Fuzz function, in a test file that CI runs (the `load` tag is manual, so its
# files do not count). A comment elsewhere in a test file, a helper or an
# unrelated string does not. Threat rows whose mitigation is "accepted" or
# "covered by" other tests need no citation of their own.
set -euo pipefail
cd "$(dirname "$0")/.."

ids=$( { grep -oE '^- (FR-[A-Z]+-[0-9]+|NFR-[0-9]+)\.' docs/01-technical-spec.md | sed -E 's/^- //; s/\.$//'
         grep -oE '^- (INV-[0-9]+) ' docs/06-threat-model.md | sed -E 's/^- //; s/ $//'
         grep -E '^\| T-[0-9]+ \|' docs/06-threat-model.md | grep -viE '\| *(accepted|covered by)' \
           | grep -oE '^\| T-[0-9]+' | sed -E 's/^\| //'; } | sort -u )

# Worktrees and scratch copies under .claude/ hold copies of the tests.
tests=$(find . -name '*_test.go' -not -path './.git/*' -not -path './site/*' -not -path './.claude/*' \
  -exec grep -LE '^//go:build.*\bload\b' {} + 2>/dev/null || true)
cited=""
if [ -n "$tests" ]; then
  # shellcheck disable=SC2086 # one word per file name; no file name has a space
  cited=$(awk '
    /^\/\// { doc = doc $0 "\n"; next }
    /^func (Test|Fuzz)[A-Z0-9_]/ { printf "%s", doc; body = 1 }
    { doc = "" }
    body { print }
    /^}/ { body = 0 }
  ' $tests | grep -oE '(FR-[A-Z]+-[0-9]+|NFR-[0-9]+|INV-[0-9]+|T-[0-9]+)' | sort -u || true)
fi

missing=$(comm -23 <(printf '%s\n' "$ids") <(printf '%s\n' "$cited"))
total=$(printf '%s\n' "$ids" | grep -c . || true)
miss=$(printf '%s\n' "$missing" | grep -c . || true)
echo "trace: $((total - miss))/$total requirement, invariant and threat IDs cited by tests"
if [ "${TRACE_VERBOSE:-0}" = 1 ] || [ "${TRACE_STRICT:-0}" = 1 ]; then
  printf '%s\n' "$missing" | sed '/^$/d; s/^/  uncited: /'
fi
if [ "${TRACE_STRICT:-0}" = 1 ] && [ "$miss" -gt 0 ]; then exit 1; fi
exit 0
