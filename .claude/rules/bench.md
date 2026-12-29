---
paths:
  - "bench/**"
  - "loadtest/**"
  - "docs/benchmarks.md"
  - "docs/11-comparison-spec.md"
---

# Benchmarks and the comparison harness

- Run load tests and benchmarks in the foreground on an idle machine. On macOS a background process runs at a fraction of its speed.
- `run.sh` takes about two and a half hours in full. One call per subject and tier (`SUBJECTS=... TIERS=...`) stays under ten minutes. `speed.sh` takes about two hours and needs Docker Desktop with 8 CPUs.
- Unreleased engine changes are measured with the `-next` subjects (`SUBJECTS=caddy-weir-next`), built from the working tree. The others are built from published tags.
- Round 3 (Weir v1.2.0): every timing row of the speed pillar failed the drift gate. The control's p50 held within 5%, its p99 moved 12 to 20% inside each repetition. By the owner's decision only the counts are published. Publishing latency needs longer timed runs or a p99 rule that fits runs of this length, and either one is a docs/11 §6 change for the owner.
- The site draws its charts from `docs/benchmarks.md` through `site/lib/results.ts`. If a table's columns change, or a rerun contradicts a headline tile, `make site-check` fails on purpose: update `HEAD` in that file or the tile copy in `site/components/charts.tsx`.
