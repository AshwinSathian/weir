# Status

Updated: 2026-12-29
Phase: v1.3.1 released 2026-12-19 (tags `v1.3.1`, `observe/prom/v1.3.1`, `store/valkey/v1.3.1`, `caddy/v1.3.1`; branch `release/v1.3.1`; GitHub release published). No code change from v1.3.0, which has the fixes for the adversarial review of v1.2.0 (34 cards, docs/cards/23-review-v1.3.md); v1.3.1 publishes the retraction of every release candidate.
Current card: none
Card state: ready
Branch: main
PR: none open
Next card: none open. Candidates are in docs/cards/23-review-v1.3.md "Not in v1.3.0".
Next release: not planned. The measurement items from 2026-10-23 still open: control CPU in `speed.sh` (the load generator and Docker VM CPU are recorded since 2026-12-19; a speed round on a quiet machine with 8 Docker CPUs would place the 64 KiB saturation at 20 250 requests a second, benchmarks.md, "Where the 64 KiB p99 tail comes from") and the pointer-light layout. The caddy-weir p99 profile is done: the tail is the load step's, not Weir's.

## Waiting on Ashwin

- A setting only the owner can change (CLAUDE.md forbids sessions from touching rulesets): add a tag ruleset that stops `v*` tags being moved or deleted (CI-2 of the v1.2 review). CI-2's other half, code-owner review in `protect-main`, is dropped: sessions merge their own pull requests after a green `check` and an independent review (2026-12-29), and it would make each one wait for the owner.

## Notes for the next session

- `make release-check` fails on `main` by design: the sub-modules require `weir v0.0.0` with `replace` there, and the pinned `go.mod` files live only on a release branch (docs/release.md).
- The caddytest end-to-end tests listen on 127.0.0.1:9080 and :2999: two `make check` runs at once on one machine make them fail.
