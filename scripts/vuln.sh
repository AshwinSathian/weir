#!/usr/bin/env bash
# Runs govulncheck on one module and fails on any called vulnerability that
# scripts/vuln-allow.txt does not list with a future expiry date. An entry is
# for a finding with no fixed version upstream (govulncheck "Fixed in: N/A");
# it expires so that someone looks again.
set -euo pipefail
allow="$(cd "$(dirname "$0")" && pwd)/vuln-allow.txt"
today=$(date -u +%F)
out=$(go run golang.org/x/vuln/cmd/govulncheck@v1.8.0 -format json ./...)
called=$(jq -r 'select(.finding) | .finding | select(.trace[0].function != null) | .osv' <<<"$out" | sort -u)
fail=0
for id in $called; do
	exp=$(awk -v id="$id" '$1 == id { print $2 }' "$allow")
	if [[ -n "$exp" && "$exp" > "$today" ]]; then
		echo "allowed until $exp: $id"
	else
		echo "called vulnerability: $id (https://pkg.go.dev/vuln/$id)"
		fail=1
	fi
done
exit $fail
