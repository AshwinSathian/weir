#!/usr/bin/env bash
# p99 and cache CPU per subject, rate and repetition, from one speed.sh run.
# The speed report compares each subject with the control; this compares the
# subjects with each other at the same rate, which shows whether a tail
# belongs to one cache or to the load step (docs/benchmarks.md, "Where the
# 64 KiB p99 tail comes from").
#
#   ./p99-by-rate.sh results/speed-20261022T204221Z [size]   size defaults to 65536
#
# Columns: subject, test, then per repetition "p99 ms / cores used", then the
# median p99 across repetitions. Cores come from the cgroup usage the run
# recorded (.cpu: usage_usec before and after) over the run's duration. Runs
# recorded after 2026-12-19 also have a .load file; for them each repetition
# adds "/ load generator cores / Docker VM busy cores" (USER_HZ 100).
set -euo pipefail
dir="${1:?usage: p99-by-rate.sh <results/speed-...> [size]}"
size="${2:-65536}"
shopt -s nullglob

for sub in "$dir"/1/*/; do
  s="$(basename "$sub")"
  [ "$s" = origin ] && continue
  for f in "$dir"/1/"$s"/{hit,sat}-"$size"-*.json; do
    t="$(basename "$f" .json)"
    line="$s $t"
    p99s=()
    for rep in "$dir"/*/; do
      j="$rep$s/$t.json"
      [ -f "$j" ] || continue
      p99="$(jq '.latencies["99th"] / 1e6' "$j")"
      cores="-"
      if [ -s "$rep$s/$t.cpu" ]; then
        read -r a b < "$rep$s/$t.cpu"
        cores="$(jq -n --argjson a "$a" --argjson b "$b" --argjson d "$(jq .duration "$j")" '(($b - $a) / ($d / 1000) * 100 | round) / 100')"
      fi
      line+="$(printf ' %.1f/%s' "$p99" "$cores")"
      if [ -s "$rep$s/$t.load" ]; then
        line+="$(jq -rn --argjson d "$(jq .duration "$j")" --arg l "$(cat "$rep$s/$t.load")" \
          '($l | split(" ") | map(tonumber)) as $v | "/\(($v[3] - $v[0]) / ($d / 1000) * 100 | round / 100)/\(($v[4] - $v[1]) / ($d / 1e9) | round / 100)"')"
      fi
      p99s+=("$p99")
    done
    med="$(printf '%s\n' "${p99s[@]}" | sort -g | awk '{v[NR]=$1} END {print (NR % 2) ? v[(NR+1)/2] : (v[NR/2] + v[NR/2+1]) / 2}')"
    echo "$line median=$(printf '%.1f' "$med")"
  done
done | sort -k2,2V -k1,1
