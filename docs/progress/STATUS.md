# Status

Updated: 2026-12-19
Phase: v1.3.1 released 2026-12-19 (tags `v1.3.1`, `observe/prom/v1.3.1`, `store/valkey/v1.3.1`, `caddy/v1.3.1`; branch `release/v1.3.1`; GitHub release published). No code change from v1.3.0, which has the fixes for the adversarial review of v1.2.0 (34 cards, docs/cards/23-review-v1.3.md); v1.3.1 publishes the retraction of every release candidate.
Current card: none
Card state: ready
Branch: main
PR: none open
Next card: none open. Candidates are in docs/cards/23-review-v1.3.md "Not in v1.3.0".
Next release: not planned. The measurement items from 2026-10-23 still open: control CPU in `speed.sh` (the load generator and Docker VM CPU are recorded since 2026-12-19; a speed round on a quiet machine with 8 Docker CPUs would place the 64 KiB saturation at 20 250 requests a second, benchmarks.md, "Where the 64 KiB p99 tail comes from") and the pointer-light layout. The caddy-weir p99 profile is done: the tail is the load step's, not Weir's.

## Waiting on Ashwin

- Settings only the owner can change (CLAUDE.md forbids sessions from touching rulesets): require code-owner review in `protect-main` so CODEOWNERS takes effect, and add a tag ruleset that stops `v*` tags being moved or deleted (CI-2 of the v1.2 review).

## Notes for the next session

Release
- Release from a separate worktree (docs/release.md). Never ask the module proxy for a version before its tag is pushed, and keep `set -o pipefail` around `release-pin.sh`.
- `make release-check` fails on `main` by design: the sub-modules require `weir v0.0.0` with `replace` there, and the pinned `go.mod` files live only on a release branch.
- Toolchain: Go 1.27.5 or later (`GOTOOLCHAIN=go1.27.5`) for `make vuln` and releases; 1.26.12 or later on Go 1.26.
- Before the tag: `make load` and `benchstat` on an idle machine, `make cache-tests`, the `release-gate` workflow on the release candidate commit. Run load and benchmarks in the foreground (a background process runs at a fraction of its speed on macOS).

Testing
- `make check` does not run the `integration` or `load` tagged tests. A change to the limiter, the breaker or a store needs `make test-valkey` against a local Valkey (with a storm server and a replica started with `--enable-debug-command yes`, see the Makefile) and the affected `loadtest` scenarios.
- Lint: `GOBIN=$HOME/go/lintbin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0`, then `make check GOLANGCI=$HOME/go/lintbin/golangci-lint`.
- The caddytest end-to-end tests listen on 127.0.0.1:9080 and :2999: two `make check` runs at once on one machine make them fail.

Comparison harness (bench/compare)
- Round 3 (2026-10-22, Weir v1.2.0) ran every pillar in one invocation per script on a quiet machine. The speed pillar's timing rows all failed the drift gate: the control's p50 held within 5%, its p99 moved 12 to 20% inside every repetition. Only its counts (memory per object, hit ratio, origin calls) are published, by the owner's decision. Publishing latency needs longer timed runs or a p99 rule that fits runs of this length; either is a docs/11 §6 change for the owner.
- `run.sh` (counting pillars, about two and a half hours in full; one call per subject and tier keeps each under ten minutes), `probes.sh`, `conformance.sh` and `speed.sh` (speed and memory, about two hours, needs a quiet machine and Docker Desktop with 8 CPUs).
- Unreleased engine changes are measured with the `-next` subjects (`SUBJECTS=caddy-weir-next`), built from the working tree.
- Charts on the site are drawn from `docs/benchmarks.md` by `site/lib/results.ts`. A table whose columns change, or a rerun that contradicts a headline tile, fails `make site-check` on purpose: update `HEAD` in that file or the tile copy in `site/components/charts.tsx`.

Site
- `make site-check` (Node 24, pnpm) is the gate; `make site-deploy BRANCH=main` uploads with wrangler. `site/README.md` explains the include directives and the claims register. Requirement IDs are removed from the site's prose at render time (`site/lib/md.ts`).
- Caddy's admin endpoint refuses requests that carry browser fetch metadata, so hand checks against `:2019` need a plain client.

Workflow
- Use `git worktree add` for any work while another session may be using the main checkout.
- `caddy validate` against a Valkey store can spend the key-generation purge; Caddy gives modules no way to detect validate (runbook 7.8, Caddy guide).
