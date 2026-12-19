# Review cards (v1.3.0)

Updated: 2026-12-19

These cards answer the adversarial review of 2026-12-19 against `v1.2.0` (main at `3088d71`). Eight reviewers covered HTTP semantics, the key boundary, concurrency, storage, adapters, the public API, tests and CI, and performance. Findings carry the reviewer's evidence: `P` proven by a throwaway test, `R` read from the code, `S` suspected.

At Ashwin's request (2026-12-19: plan, implement, verify and ship every finding) the cards are implemented in one integration branch, `review/v1.3`, one commit per card, worked in parallel worktrees grouped by file area. `docs/progress/LOG.md` records that as a deviation from one card per session.

## Decisions taken in the plan

Each one changes a requirement, a default or the exported API. They are listed in the pull request for Ashwin to accept or reverse before merging. None weakens a security or stale-serving default (CLAUDE.md hard rule 12).

| # | Decision | Why |
|---|---|---|
| D-R1 | Followers of a flight that ended in a 5xx get the status, the storable subset of the headers (no `Set-Cookie`, no Connection-nominated fields) and the body only when the response is neither `private` nor `no-store`; otherwise an empty body | The 5xx fan-out copied the leader's session cookie to every follower. Refetching per follower would stampede an origin that is already failing |
| D-R2 | A request with `Authorization`, which may not start a background refresh, and finds an entry inside its stale-while-revalidate window validates in the foreground instead of being served stale; if the validation fails it gets the stale entry. A request `no-store` keeps the v1.2 behavior (amended after the branch review: any client can send it) | All-authenticated traffic kept content stale for the whole window with no refresh at all |
| D-R3 | A failed invalidation or purge epoch write is kept in a bounded pending set (1,024) that this engine applies at once and retries in the background once a second; past the bound a local floor per epoch mode applies, never written to the store (T-53). `Purge` returns the error | `_ = setEpoch` lost an RFC 9111 §4.4 invalidation on any store blip. Planned as "delete the exact key"; changed in implementation because a store that refuses the epoch write refuses the delete too |
| D-R4 | Eager scrub runs under the caller's context, not `Timeouts.Store` | 50 ms cannot scan a remote keyspace |
| D-R5 | Stale fallbacks (stale-if-error, timeout, circuit, shed) recheck the current purge epoch before serving | A hard purge did not reach requests already in flight |
| D-R6 | `weirhttp.Middleware` and the Caddy handler bypass the engine only for `Upgrade: websocket` (and `h2c` stays refused). Any other `Upgrade` is removed and the request is served as an ordinary one | An invented `Upgrade` value skipped the cache, limiter and breaker |
| D-R7 | A streamed body that fails after the status line was written aborts the connection (`panic(http.ErrAbortHandler)`), as `httputil.ReverseProxy` and Caddy's proxy do | A truncated response ended as a clean 200 and downstream caches stored it |
| D-R8 | Config fields that size preallocated or per-request structures get upper bounds in `validate` | `MissRate.TopK: MaxInt32` killed the process at `New` |
| D-R9 | An Observer panic is reported as an Observer panic (logged, event dropped), never as an origin failure, and never reaches the breaker | It was turned into `ErrOrigin` 502 |
| D-R10 | Every stored entry also carries a path tag (normalized path, no params, no query); purge by URL raises that tag too | `/article/`, `//article`, `/%61rticle` survived a hard purge of `/article` |
| D-R11 | When nothing in the window succeeded and fewer than `MinPartitions` paths failed, the breaker opens for those paths only; reaching `MinPartitions` widens it. Half-open reopens only after `MinPartitions` paths' probes fail. `MinPartitions: 1` restores v1.2 | One failing path opened the breaker for the whole site |
| D-R12 | A request with a body does not take the half-open probe while another request could (first second of the period, or a probe in flight); after that it may, and during the ramp it runs as an ordinary fetch (amended after the branch review: an origin that only receives uploads never recovered) | Stalled uploads held the only probe |

## Cards

Group letters name the worktree that does the card: A engine sharing and purge, B HTTP semantics, C adapters, D stores, E verification and CI, F concurrency, G config and API, H tests, I docs and tooling.

### [x] R3-00 Dependencies and vulnerability gate
- Group: 0 · Size: S
- Findings: CI-1, CI-4 (nightly red since 2026-11-23: `x/net` 0.60, `otel` 1.46, `go-jose/v3` via Caddy; Go < 1.27.5)
- AC: `make vuln` passes on the latest 1.26 and 1.27 patches; Caddy 2.11.9; superseded Dependabot pull requests named in the PR

### [x] R3-01 No cross-user data in 5xx fan-out (D-R1)
- Group: A · Findings: SEC-1 (P)
### [x] R3-02 Durable invalidation and purge (D-R3)
- Group: A · Findings: STO-1 (P)
### [x] R3-03 Scrub under the caller's deadline (D-R4)
- Group: A · Findings: STO-2 (P)
### [x] R3-04 Purge epoch rechecked before stale fallbacks (D-R5)
- Group: A · Findings: CON-6 (P)
### [x] R3-05 Store breaker by failure rate with a half-open probe
- Group: A · Findings: STO-9 (R)
### [x] R3-06 Stream responses that a hit-for-miss marker says are not storable
- Group: A · Findings: PERF-2 (measured)

### [x] R3-07 Foreground validation for requests that cannot refresh (D-R2)
- Group: B · Findings: RFC-2 (P)
### [x] R3-08 RFC 9111 correctness batch
- Group: B · Findings: RFC-4, RFC-7, RFC-10, RFC-14, RFC-15, RFC-16, 204 with a body (P)
### [x] R3-09 Encoding variants
- Group: B · Findings: SEC-7 (identity request replaces the gzip variant, P), RFC-12 (`Vary: Accept-Encoding` missing on internally keyed responses, P)
### [x] R3-10 Header hygiene
- Group: B · Findings: SEC-12 (`Proxy-Authorization`, `Proxy-Authenticate`, `Trailer` hop-by-hop), SEC-13 (`Clear-Site-Data`, `Authentication-Info`, `Set-Cookie2` never stored), SEC-4 (experiment rewrite removes every targeted and surrogate cache field and `Expires`)

### [x] R3-11 Truncated streams abort the connection (D-R7)
- Group: C · Findings: ADP-2 (P), ADP-13, ADP-14
### [x] R3-12 Upgrade bypass limited to WebSocket (D-R6)
- Group: C · Findings: SEC-2 (P)
### [x] R3-13 Caddy route group not shared between fetches
- Group: C · Findings: ADP-1 (R)
### [x] R3-14 Origin adapters keep client identity and strip spoofable fields
- Group: C · Findings: SEC-5 (P), SEC-8 (P), ADP-7, ADP-8, ADP-9 (TLS state)

### [x] R3-15 Valkey server checks and epoch clock clamp
- Group: D · Findings: STO-4, STO-5, STO-13
### [x] R3-16 Local tier write ordering
- Group: D · Findings: STO-8 (P)
### [x] R3-17 Codec forward compatibility
- Group: D · Findings: STO-11 (P), STO-21 (newer snapshot deleted by older binary)
### [x] R3-18 Snapshot resilience
- Group: D · Findings: STO-15, STO-17 (oversize record loses the snapshot; load clock clamp)
### [x] R3-19 Memory accounting closer to the heap
- Group: D · Findings: STO-10, PERF-4 (measured)

### [x] R3-20 Enforcement tests that cannot be bypassed
- Group: E · Findings: TST-1, TST-2, TST-3 (all ran)
### [x] R3-21 CI coverage and signal
- Group: E · Findings: CI-1 (issue on nightly failure), CI-6, CI-7, CI-8, CI-9, CI-11, CI-12, TST-10
### [x] R3-22 Agent workflow guardrails and scripts
- Group: E · Findings: CI-3, CI-10, CI-13

### [x] R3-23 Shared stream memory and fairness
- Group: F · Findings: CON-2 (P), CON-8 (P), PERF-3 (measured)
### [x] R3-24 Limiter fairness at defaults
- Group: F · Findings: CON-3 (P), PERF-7
### [x] R3-25 Breaker scope (D-R11, D-R12)
- Group: F · Findings: CON-4 (P), CON-5 (P), CON-10
### [x] R3-26 Background work under an open breaker and resume fetches
- Group: F · Findings: CON-9 (P), CON-11, CON-13, CON-15

### [x] R3-27 Config bounds and misuse (D-R8, D-R9)
- Group: G · Findings: API-1 (ran), API-3 (ran), API-8, API-9, API-11
### [x] R3-28 Key generation covers every tightening setting
- Group: G · Findings: SEC-9 (P)
### [x] R3-29 Path tag for purge (D-R10)
- Group: G · Findings: SEC-3 (P)
### [x] R3-30 Hit and miss path allocations
- Group: G · Findings: PERF-5, PERF-11, PERF-12

### [x] R3-31 Kill the surviving mutants
- Group: H · Findings: TST-4, TST-5, TST-6 (11 survivors of 57)

### [x] R3-32 Documentation that matches the code
- Group: I · Findings: DOC-1 to DOC-13, API-4 (README quickstart logs nothing)
### [x] R3-33 Operator kit
- Group: I · Findings: gaps "admin surface for library users" and "dashboard and alert rules": `weirhttp.AdminHandler` (purge, mode, stats), Prometheus alert rules and a Grafana dashboard under `observe/prom`

## Outcome

All 34 cards are implemented in `review/v1.3` (nine parallel worktrees, merged 2026-12-19). Findings judged wrong on inspection, so not changed: RFC-15 (RFC 9111 §4.3.4 requires the discard), `VaryAllow: ["Cookie"]` (FR-KEY-9 uses it), STO-21 (deleting the snapshot is the T-33 safeguard), mutants F1 and V3 (equivalent). Left for later: HTTP/2 `Proto` on Caddy pass-through, ADP-6 directive-order warning, a cap on followers per flight, an engine-wide ring memory cap, fuzz targets in the sub-modules, cache-tests on pull requests, a `noeviction` warning in the Valkey store, removing requirement IDs from godoc.

## Not in v1.3.0

Recorded so the next plan starts from them. Each is larger than a card or needs an owner decision first.

- Stream-while-store (PERF-1), large-object and range caching, disk or tiered store.
- Per-route policy, TTL and storability hooks, custom key function, config reload (API-6, API-7).
- `observe/otel` (DOC-5), request identity on events.
- Standalone binary, container image, Helm chart (declared non-goal).
- Key generation stamped on every remote entry (STO-3); sketch size for Valkey (STO-6); local tier serving while the store breaker is open (STO-7).
- Surrogate-Key and Cache-Tag interop; prefix and ban purge beyond the path tag.
- Ruleset admin bypass and a tag ruleset (CI-2): CLAUDE.md forbids a session to change rulesets; Ashwin changes them.
- Signed tags, SBOM and provenance (CI-5).
