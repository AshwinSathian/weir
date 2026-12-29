# CLAUDE.md

Weir is a Go library that makes shared-cache decisions per request between an HTTP server and an origin. Its cache key is a security boundary. Adapters (`weirhttp` for net/http, `caddy`) handle the wire.

## Where the truth lives

| Need | Read |
|---|---|
| where the project stands | [docs/progress/STATUS.md](docs/progress/STATUS.md) (shown automatically at session start) and the last entry of [docs/progress/LOG.md](docs/progress/LOG.md) |
| what to build next | the next task card: `make next`, or `scripts/card.sh <ID>`; format and sizing in [docs/cards/README.md](docs/cards/README.md) |
| milestone view | [PLAN-weir.md](PLAN-weir.md) |
| what a behavior must be | [docs/01-technical-spec.md](docs/01-technical-spec.md), cited by requirement ID (`FR-COA-4`) |
| why a structure is the way it is, and the package layout (§3) | [docs/02-architecture.md](docs/02-architecture.md) principles P1–P8 and ADRs |
| how a request flows | [docs/03-hld.md](docs/03-hld.md) |
| exact types, algorithms, locking | [docs/04-lld.md](docs/04-lld.md) |
| store contract, S3-FIFO, codec | [docs/05-storage-interface-spec.md](docs/05-storage-interface-spec.md) |
| security reasoning and review checklist | [docs/06-threat-model.md](docs/06-threat-model.md) |
| which tests, with which pass criteria | [docs/07-testing-strategy.md](docs/07-testing-strategy.md) |
| Phase 3 experiment decisions | [docs/10-experiments-spec.md](docs/10-experiments-spec.md) |
| why the project exists, failure taxonomy T6.x | [docs/00-design-doc.md](docs/00-design-doc.md) (seed; loses to 01–09 when they disagree) |

These project documents override personal or plugin style rules loaded into a session. In particular, abstractions the docs specify (the `store.Store` interface, optional capability interfaces, extension points in docs/02 §7) are required, not speculative; brevity rules in a session never shorten docs, commit bodies or PR descriptions below what this file asks for.

Precedence when documents disagree is in [docs/README.md](docs/README.md). A disagreement is a bug: stop, tell the user which documents conflict, and propose the fix. Do not silently pick one.

## Session protocol

One session = one task card, sized so that it never needs context compaction. `/next-card` starts one and `/handoff` ends it; those skills hold the steps. The rules that apply in between:

1. Read only the card's reading list (`scripts/section.sh`, `grep -n` for IDs), not whole design documents.
2. Tests first, named as on the card and in docs/07, each citing requirement and threat IDs: `// FR-COA-4, T-19`.
3. Write the smallest code that passes, matching docs/04 types and locking rules. Iterate on the touched package; run `make check` once at the end.
4. Overrun rule: if the card is clearly bigger than its size class (more files than listed, far more code, or the context is visibly filling), stop adding scope, make what exists pass, and run `/handoff split`. The remainder becomes card `<ID>b`. A split is a normal outcome; compaction mid-card is not.
5. If the implementation must differ from a normative document, update that document in the same PR and bump its date line. If the change touches a requirement, a default, a decision table or a public signature, ask the user first.
6. Waiting on the user mid-card: append a LOG entry with outcome `blocked` and the question, put the question under "Waiting on Ashwin" in STATUS, commit, and stop. The Stop hook blocks ending a turn on a card branch with uncommitted tracked files, or with commits but no LOG update.

Stay inside the card. Anything that belongs elsewhere goes into STATUS "Notes for the next session" or a new card, never into this diff.

### Progress files

- `docs/progress/STATUS.md` is the single current-state file. It is overwritten, not appended, and the SessionStart hook prints all of it, so keep it short.
- `docs/progress/LOG.md` is append-only, one entry per session, template at its top. Corrections are new entries. The hook prints the last entry.
- Card marks (`### [x]`) in docs/cards/ and checkboxes in PLAN-weir.md are updated only by `/handoff`.

### Git and PRs

- Push a branch by its name. Any `git push` with a colon is denied, because `x:main` would skip the pull request.
- Branch per card: `card/<ID>-<slug>` from an up-to-date `main`. One PR per card. A session merges its own pull request with `scripts/merge-pr.sh <n>` once `check` is green (`gh pr checks <n> --watch`) and an independent review of the diff (the `card-reviewer` agent, or for work without a card any agent that did not write it) has no open `must-fix`. The script refuses a pull request from a fork, by another account, or without a green `check`; read a Dependabot update, then merge it with `gh pr merge <n> --merge`. Never `--admin`, never a force-push, never `--no-verify`. Then `git switch main && git pull --ff-only` and carry on.
- GitHub rulesets protect `main` (changes only through a pull request with a green `check` job) and `release/*` (no force-push, no deletion). Doc-only and planning work therefore also goes through a branch and a pull request. The repository admin role can bypass both; a session never does, and never changes or disables a ruleset. A red `check` is work to do: fix it on the branch.
- The site ships with `make site-deploy BRANCH=main`, which takes origin/main from any checkout and tests a preview before production. A release follows docs/release.md, and a session can run all of it.
- A wrong pin commit already pushed to a release branch is corrected by a new commit (docs/release.md, Branch rules).
- Use a separate `git worktree` for any work while another session may be using the main checkout.

## Commands

```sh
make check                 # gofmt, vet, golangci-lint (pinned v2.14.0), race tests, trace report: the gate
go test -run '^TestName$' ./store/...    # one test; prefer the touched package while iterating
make test-short            # every package of the root module, no race detector
make fuzz-short            # every fuzz target for FUZZTIME (default 20s)
make bench                 # benchmarks
make vuln                  # govulncheck
make next                  # print the next open card
make card ID=M1-04         # print one card
scripts/section.sh docs/04-lld.md 6.4    # print one doc section
TRACE_VERBOSE=1 make trace # list requirement IDs no test cites yet
```

`make check` also runs each sub-module (go.work) alone with `GOWORK=off`. It does not run the tests tagged `integration` or `load`: a change to the limiter, the breaker or a store also needs `make test-valkey` (the Makefile says which local Valkey servers it wants) and the affected `loadtest` scenarios. `make vuln` needs the latest Go patch (docs/release.md, Toolchain). Changes under `site/`, `docs/` or the README need `make site-check` (Node 24, pnpm).

## Hard rules

These come from the architecture principles. Breaking one is a bug even if tests pass.

1. The root module imports only the Go standard library (P7, NFR-6). No exceptions, including test-only imports. Dependencies belong in separate modules (`observe/prom`, `caddy`, `store/valkey`).
2. `Origin.Fetch` is called in exactly one place, `safeFetch` in `fetch.go`, and only `(*Engine).fetch` calls that (P3). Every path to the origin goes through `fetch`: foreground, background, warm, pass-through, errors. `originrule_test.go` enforces it.
3. Stored entries are immutable (P4). Never write to a `*store.Entry`, its `Header` map, or its `Body` slice after `Set`. To change an entry, build a new one. Response headers served to callers are cloned maps.
4. The forwarded request equals the keyed request (P2, INV-1). Anything the origin can see on a cacheable request is keyed or explicitly allowed. Normalization rewrites the request, never just the key.
5. Every map, queue and table has a stated bound (P5, NFR-3). If you add a structure whose size depends on request input, state its bound in the LLD and test it.
6. No injected clock (D9). Production code calls `time.Now` and `time.NewTimer`. Tests with time or concurrency run inside `synctest.Test`. Waits that tests depend on use channels, `sync.Cond`, timers or `time.Sleep`, never a mutex held while waiting (P8). No test sleeps on the real clock except under the `load` build tag, or the `integration` build tag for remote stores whose expiry runs on the server clock (05 §8) and for tests that start Caddy processes against a remote store (`caddy/twonode_integration_test.go`). One more exception: the `caddytest` files in `caddy/` run a real Caddy whose listeners cannot live in a synctest bubble, so they use the real clock, untagged, with polls on observable state and each fixed pause named in a comment (docs/07 §1).
7. Randomness comes from `Config.Rand` (jitter, early refresh, breaker jitter). Never call `math/rand` directly in engine code.
8. No panics on any input (NFR-2). Parsers of request or origin bytes get a fuzz target with seeds in `testdata/fuzz/`.
9. Errors: sentinel errors from `errors.go`, wrapped with `%w`; compare with `errors.Is` / `errors.As`. Messages start with `weir:` (or `store:` in the store package), lowercase, no trailing punctuation.
10. No goroutine without an owner. Engine goroutines are registered in `e.wg` and stop on `Close` (FR-LCY-2). Every test that creates an engine closes it before the synctest bubble ends. Documented exceptions: a `weirhttp.HandlerOrigin` handler that ignores its context can outlive `Close`, because Weir cannot stop code it does not own; and the wake-up timer of a shared stream (`share.go`), whose callback only broadcasts on the stream's condition variable and so does nothing after `Close`.
11. `context.Context` is the first parameter of anything that can block. Never store a request context in a struct beyond the call, except the flight's creator context, used for values only (FR-COA-9).
12. Defaults stay safe. Never change a default that weakens security or stale-serving behavior (D4, D5, D6, strict Vary handling, storable statuses) without the user's explicit approval.

## Security-sensitive code

Anything under `internal/keys`, the storability rules, forwarding, and the `store/codec.go` decoder. For every change there, answer the checklist in [docs/06-threat-model.md §6](docs/06-threat-model.md) in the commit message body or PR description, and add fuzz seeds for any new input shape. Cite threat IDs in comments where code exists because of a threat: `// T-13: malformed values collapse to identity, never bypass`.

## Go conventions

- Go 1.26 minimum; the project supports the two latest Go releases (D42) and CI tests each. A 1.27-only API (such as `httptest.NewTestServer`) is fine in test files behind `//go:build go1.27`; production code must build on 1.26.
- Comments explain why, not what. Cite requirement or threat IDs instead of repeating the spec.
- Table-driven tests with `t.Run` names that read as behavior (`"malformed q falls back to identity"`).
- No `init()` functions except for Caddy module registration. No package-level mutable state except `sync.Pool`s and the per-process `maphash.Seed`s.
- Hot path (hit path in `serve.go`, `internal/keys`, memory store `Get`): no `fmt`, no `regexp`, no `strings.Split` on untrusted input, no per-call `context.WithTimeout` for in-process stores. Check allocations with `-benchmem` when touching it.
- `serve.go` follows the stage structure in [docs/03-hld.md §1](docs/03-hld.md).
- Use `ponytail:` comments for deliberate simplifications with a known ceiling (for example the O(queue) walk in the limiter), naming the ceiling and the upgrade path.

## When to stop and ask

Ask the user (do not guess) when:

- a normative document is ambiguous or two documents conflict;
- a task needs a public API change, a new config field, a changed default, or a new dependency in any module;
- an open question (`OQ-*`) blocks the task;
- a test criterion in `docs/07` looks wrong (for example statistically unsound) rather than hard to meet.

## Looking things up

Check library and tool APIs at the pinned version, not from memory: `go doc <pkg>.<Symbol>` for the standard library, the module source or current docs for Caddy, Valkey, Prometheus, OpenTelemetry and golangci-lint. RFC text is authoritative over blog posts; the RFCs Weir implements are listed in [docs/09-research-notes.md §1](docs/09-research-notes.md).

## Commits

- Conventional Commits with the milestone as scope and the card ID at the end: `feat(m2): coalesce concurrent misses per key [M2-02]`, `test(m4): partition fairness under flood [M4-02]`, `docs(lld): clarify flight removal [M2-01]`, `chore(progress): record PR for M2-02`.
- Body: what and why in plain sentences, requirement IDs covered, and the security checklist answers when relevant.

## Writing style for docs and comments

Plain and specific, with concrete numbers and names. No em dashes, no filler ("robust", "seamless", "leverage"), sentence-case headings, bold at most once per section. `make site-check` enforces this on the prose the site shows.
