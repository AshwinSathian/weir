# Changelog

Format: one section per release, newest first. Changes land under "Unreleased" in the pull request that makes them. Versions follow [semantic versioning](https://semver.org). The root module and the `observe/prom`, `store/valkey` and `caddy` modules carry the same version number.

## Unreleased

## v1.3.1 (2026-12-19)

No code changes from v1.3.0. Every module now retracts its release candidates (`-rc.N`), including `v1.3.1-rc.1`, the rehearsal for this release. `go get` of a candidate warns that it is retracted and gives the reason.

## v1.3.0 (2026-12-19)

Fixes for an adversarial review of v1.2.0: a leak of 5xx responses to coalesced followers, purges that a store outage could lose, an `Upgrade` bypass, truncated streams served as complete, Caddy route groups crossing between fetches, breaker and limiter fairness, shared-stream memory, Valkey store accounting, and config values that could never take effect. Several behaviors change; each entry under "Changed behavior" says what changed and why.

### Security

- `caddy`: `github.com/klauspost/compress` v1.20.2 for GO-2026-6865 (merged 2026-11-10 without an entry here).
- `caddy`: Caddy v2.11.9, `golang.org/x/net` v0.64.0 (GO-2026-7051, GO-2026-7052), OpenTelemetry v1.47.0 (GO-2026-6974, GO-2026-6975), `go-jose/v4` v4.1.6.
- `caddy`: GO-2026-6810 to 6813 in `go-jose/v3` stay reachable through Caddy's PKI app (`smallstep/certificates`); no fixed release exists. `make vuln` lists them in `scripts/vuln-allow.txt` until 2027-03-31.
- Build with Go 1.27.5 or 1.26.12 or later: earlier patches carry five reachable standard library findings (GO-2026-6859, 7038, 7049, 7051, 7052).

### Changed behavior

- A streamed response whose origin breaks after the status line was sent now resets the client's connection (`http.ErrAbortHandler`) in `weirhttp.Middleware`, `weirhttp.Handler` and the Caddy handler, as `httputil.ReverseProxy` and Caddy's `reverse_proxy` do. Before, the client got a clean end and a cut-off body a browser or downstream cache would keep. New helper `weirhttp.AbortIfLive` for callers that write with `WriteResponse` themselves.
- `weirhttp.WriteError` and the Caddy handler write the bare status 499 for a client that went away, so access logs record the disconnect; before, net/http logged 200.
- Caddy: hop-by-hop fields of a 4xx from `next` (`Connection`, `Keep-Alive`, `Trailer` and the fields `Connection` names) no longer reach the `handle_errors` page. A second `weir` handler in the same route logs a warning.
- Caddy: each fetch behind `weir` gets its own copy of Caddy's route-group table. Before, the background fill of a `Range` miss inside a `handle` block could skip that block and store another handler's response under the URL.
- `weirhttp.TransportOrigin`: the default `XForwardedStrip` also removes `True-Client-Ip`, `Cf-Connecting-Ip`, `Fastly-Client-Ip`, `X-Client-Ip`, `X-Cluster-Client-Ip`, `X-Original-Forwarded-For`, and any of these fields spelled with `_` (`X_Forwarded_For`), from requests that are passed through. `XForwardedKeep` restores the old behavior.
- `weirhttp.HandlerOrigin` sets the handler's `RemoteAddr` to the client (port 0) on requests passed through; it was empty. Cacheable fetches still get an empty `RemoteAddr`.
- Caddy: requests passed through keep the client's TLS state behind `weir` (`{http.request.tls.*}`, client certificates); cacheable fetches get the empty state as before. A failure of `next` is logged at warning level with its cause; it was debug.
- The default `TransportOrigin` transport keeps up to 64 idle connections per host (was 2), so concurrent misses reuse connections.
- Upgrades: only `Upgrade: websocket` (with `Connection: upgrade`) and `CONNECT` go around the engine. Any other `Upgrade` value is ignored and the request is served, cached and limited like a plain one; before, a client could add `Upgrade: anything` to skip the cache, the limiter and the breaker.

- Stale-while-revalidate: a request with `Authorization`, which may not start the background refresh, validates in the foreground instead of being served the stale entry, and falls back to the stale entry if the validation fails. Before, traffic that always carried `Authorization` kept an entry stale for its whole window with no refresh at all. A request `no-store` is still served stale, and with `only-if-cached` both are.
- A request whose `no-cache` is honored (`Client.HonorRevalidation`) is never answered from the entry when its validation fails, even inside a stale-if-error window (RFC 9111 §5.2.1.4).
- A response whose freshness is unusable (conflicting or invalid `max-age`, `s-maxage`, `stale-while-revalidate` or `stale-if-error`) is never served stale, by its own windows or the operator defaults.
- A 304 no longer replaces the stored `ETag` (a weak form of a strong tag disabled `If-Range` and resumed fetches), `Content-Range` or the digest fields.
- `must-understand` in `Cache-Control` no longer lifts a `no-store` that an ignored (invalid) `CDN-Cache-Control` or `Weir-Cache-Control` carried.
- `Range: bytes=-N` on an empty stored body gets the empty 200, not 416.
- A body a custom `Origin` sends with a 204 is not stored.
- Header hygiene: `Proxy-Authenticate` and `Trailer` are hop-by-hop and never forwarded. `Proxy-Authorization` no longer reaches the origin on pass-through requests or under `ForwardAll` unless `Forward.Allow` names it. Stored responses drop `Clear-Site-Data`, `Authentication-Info` and `Set-Cookie2`; the client that got the response still sees them.
- Experiments: the downstream rewrite of matched responses also removes `Surrogate-Control`, `X-Accel-Expires`, `Expires` and every `*-Cache-Control` targeted field (`Cloudflare-CDN-Cache-Control`, `Weir-Cache-Control`), where it removed only `CDN-Cache-Control`.
- Content codings: once a URI is stored per coding, a plain response without `Vary` (the answer to an `identity` request) is stored as the identity variant instead of replacing the gzip one. Before, one such request made every later gzip client get the plain body until the entry expired. Responses Weir stores per coding now carry `Vary: Accept-Encoding` even when the origin sent none.

- `New` refuses more configurations with `ErrInvalidConfig`. Ceilings on fields that size a structure or a per-request scan: `Key.MaxVaryHeaders` 64, `Key.MaxVariants` 256, `Limiter.MaxConcurrent`, `Limiter.AdaptiveMax` and `Limiter.MaxQueue` 65536, `MissRate.TopK` 4096, `Negative.TTL` one hour, `Limits.MaxPathBytes` and `Limits.MaxQueryBytes` 1 MiB, `Limits.MaxQueryParams` and `Limits.MaxKeyedHeaderBytes` 65536, `Limits.MaxGroups` 1024, `Limits.MaxGroupBytes` 4096; `Breaker.HalfOpenProbes` may not exceed `Limiter.MaxConcurrent`. `MissRate.TopK: math.MaxInt32` used to kill the process at `New`.
- `New` refuses settings that can never take effect: an entry of `Storable.StreamTypes` that is not `type/subtype` (an empty entry stopped storage of every response without a `Content-Type`), a cookie in both `Key.Cookies` and `Bypass.Cookies`, a name in both `Key.QueryKeep` and `Key.QueryDrop`, an empty name in either, and `*` in `Key.AcceptEncoding`.
- An `Observer` panic is recovered: the event is dropped and the first panic is logged at error level. Before, a panic on `EvFetchEnd` was answered as an origin error (502) and counted by the breaker.
- `Serve` and `Warm` with a nil context, a nil origin or (`Warm`) a nil request sequence return a `RequestError` (`nil-context`, `nil-origin`, `nil-requests`). Before, a nil context panicked inside an engine goroutine and a nil origin came back as an origin panic.
- `Purge` with nothing to purge returns a `RequestError` with reason `purge-empty`, where it returned nil.
- `Config.KeyGeneration()` also covers `Bypass.Cookies` and `Bypass.Headers`. Under `ForwardAll` a session cookie reached the origin unkeyed until a bypass rule named it, and the entries stored before stayed reachable. A configuration with neither list set keeps its digest, so upgrading empties no cache; one that sets either gets a new digest once.
- `SetMode(ModeNormal, 0)` is accepted (the ttl is ignored for `ModeNormal`), and `SetMode` after `Close` returns `ErrClosed`.

- `Purge` by URL: a URL without a query also purges every spelling and query of its path. `/article/`, `//article`, `/x/../article`, `/%61rticle`, `/article;v=1` and `/article?ref=x` were entries of their own that a purge of `/article` left fresh. A URL with a query still purges that URI only. Each entry carries one more tag, and a hard purge of a URL without a query writes two hard epochs toward the memory store's `MaxHardEpochs`. Entries stored by an earlier version are reached by their exact URI only.

- A buffered miss carries `Content-Length` (the length of the body read), so `weirhttp` writes it in one piece instead of flushing 32 KiB chunks of a body that has already arrived.

- `store/valkey`: the connect check also refuses a node with `maxmemory 0` (the server default), on which nothing bounds the keyspace. Set `maxmemory`, or `SkipPolicyCheck` to take over the guarantee.
- `store/valkey`: with `HardEpochWait`, a hard epoch that no replica acknowledged in time is an error (wrapping `store.ErrUnavailable`), which `Purge` reports; it was reported as success.
- `store/valkey`: an epoch time more than two hours plus `MaxClockSkew` past the server's clock is cut to that bound, so one node with a fast clock cannot purge everything stored over the next day.
- Stores: `Entry.Size` charges 640 bytes per record (was 256), 320 more for a non-empty header map, and the body's capacity rather than its length. The engine copies a body read from the origin to its exact size when more than an eighth of its buffer is spare. A 100-byte response held 2.5 times the bytes it was charged; now the memory store's `MaxBytes` tracks its heap within about 25%. The same `MaxBytes` holds fewer small entries than before.

- Breaker: when nothing in the window succeeded and fewer than `MinPartitions` paths failed, the breaker opens for those paths only. Other paths are still fetched, and the first success closes it. Before, one path answering 503 with nobody else asking opened the breaker for the whole site. Way back: `MinPartitions: 1`.
- Breaker: during the half-open ramp, a probe failing after another path's probe succeeded reopens the breaker only once `MinPartitions` paths' probes have failed in that period.
- Limiter: waiters queue in one FIFO per path, and a freed slot goes round the paths in turn. The last quarter of `Limiter.MaxQueue` is kept for paths with fewer than `MaxPerPartition` waiters. At the defaults four cache-busting floods held every slot and every queue place, and a request for any other path was shed at once; it now waits its turn and is served when the first flooded fetch ends. A release costs about 2.5 µs with 6,144 parked waiters, where it walked them all (20 µs).
- Breaker: a request with a body is never a half-open probe; while half-open it gets `ErrCircuitOpen`. Four clients stalling their uploads held the single probe and kept a recovered origin behind an open breaker.
- Stale-while-revalidate: while the breaker is open for the entry's path, a stale hit starts no background refresh (dropped as `circuit-open`). Before, each stale hit started a goroutine and a limiter wait only for the breaker to refuse it.
- Coalescing: a follower of a background refresh waits for that refresh's own bound (`Timeouts.Background`), not `Timeouts.Origin`, before fetching for itself.
- Shared streams: a reader moved off a shared stream resumes under its own request's context (values, and cancellation when its client leaves), never after `Close`, and only once.
- Shared streams: the buffer grows with the distance between the readers instead of taking `Storable.MaxObjectBytes` on the first read, so a lone reader of an over-size object holds 64 KiB. Readers stalled at many offsets are moved off together after one second, not one second per offset. A read no longer scans and wakes every other reader: in the benchmark, 512 readers of one 4 MiB body finished in 0.14 s, down from 1.35 s.
- A panic in background work (an owed refresh, a warm worker) is recovered and logged, and its limiter slot is released. Before, a panicking `Observer` in that work crashed the process.

### Added

- `weirhttp.AdminHandler`: purge, stats and incident mode over HTTP for library users, with the Caddy adapter's JSON shapes. It refuses requests from browser pages and non-JSON bodies; mount it on a private listener.
- `observe/prom/alerts.yml` (Prometheus alert rules) and `observe/prom/dashboard.json` (a Grafana dashboard) over the existing metrics; runbook §3.

- `Engine.Mode()` returns the incident mode in effect and when it reverts.

- `store/memory`: `Store.SnapshotLoad()` reports what `New` did with the snapshot file (records loaded, skipped, expired, dropped, and whether the load failed closed).

### Fixed

- Hit-for-miss: behind a marker, a response whose headers already refuse storage (`private`, `no-store`, `Set-Cookie`) was read whole before the client got a byte, on every request. It now streams from its headers on; one whose headers allow storage is still read and stored.
- Store breaker: any success reset the failure count, so a store failing most calls but not all never opened the breaker and every request paid `Timeouts.Store`; and when an open period ended every concurrent call went to the store at once. A failure now adds 2 to a score and a success takes 1, opening at 10 (5 failures in a row, as before, or more than a third of calls failing), and one probe call, detached from its caller's cancellation, tests the store after each open period.
- Purge: a request whose fetch was in flight when a hard purge landed could still be answered with the purged body under stale-if-error, a coalescing timeout, shedding or an open breaker, because the fallback judged the epoch its lookup had read. The fallback now reads the epoch again.
- Eager purge: the scrub ran under `Timeouts.Store` (50 ms by default) whatever deadline the caller passed, so `Purge{Hard, Eager}` against a Valkey store with more than a few thousand keys returned `ErrUnavailable` with a partial count. It now runs under the caller's context.
- Invalidation: an epoch write that failed (a remote store timing out once, or its breaker open) was dropped, so the copy from before a successful `POST` stayed fresh until its TTL on every node. The engine now applies the failed epoch to its own lookups at once and retries it once a second until the store takes it. At most 1 024 are kept for the store; past that, this node treats everything older as purged in the same mode (soft or invalid) and other nodes miss the overflowed invalidations.
- Coalescing: followers of a flight whose origin answered 500, 502, 503 or 504 received the leader's `Set-Cookie`, hop-by-hop fields and body, so one client's session could reach every client that joined it. Followers now get the status and the fields a shared cache could store, and no body when the response is `private` or `no-store`.

- `store/memory`: one snapshot record larger than the store's current `MaxObjectBytes` no longer discards the whole snapshot; it is passed over and the rest load. A hard epoch in the snapshot timed after the load is loaded at the load time.
- `store/valkey`: a vary spec written by a newer codec (one with fields this version skips) no longer makes every swap by this version fail; the swap compares against the stored bytes once they decode to the record the caller read.
- `store/valkey` local tier: a `Get` that read the server while this node's own `Set` was on the wire could keep the older record as the local copy until its expiry.

### Performance

- `weirhttp`: a hit through `Handler` or `Middleware` with eight origin header fields and a 64 KiB body went from 21 allocations and 2,480 B to 14 and 1,544 B (`BenchmarkHandlerHit`, new). `WriteResponse` copies the header into `w.Header()` without cloning it first, and `Middleware` registers its client-gone hook only for a body that still streams from the origin.

### Documentation

- README: the performance table shows the `v1.2.0` release run; the quickstart sets a `Logger`, without which every warning is discarded; the purge, flood and Caddy latency results that go against Weir are stated; the Varnish row no longer claims a cross-key concurrency budget as a difference.
- New `docs/troubleshooting.md`, with capacity planning from measured memory per entry.
- `SECURITY.md`: assessment, fix and embargo targets, advisories and CVEs, supported Go versions. `CONTRIBUTING.md` stands alone for human contributors.
- The OpenTelemetry module (FR-OBS-4) is marked as not built.

### Tooling

- `make vuln` scans every module and reports all of them before failing, where it stopped at the first.

- The test that keeps `Origin.Fetch` in one place type-checks the package, so a method value, a type assertion to `OriginFunc` or an alias of `safeFetch` no longer slips past it. The standard-library-only check covers darwin, windows, 386 and wasm and every custom build tag. `scripts/trace.sh` counts a citation only inside a `Test` or `Fuzz` function and its doc comment, and now traces threat IDs.
- CI: a `portability` job (darwin, windows and 386, the tagged files, a 90% coverage floor), cancelled runs on a new push, job timeouts. Nightly keeps its fuzz corpus between runs and opens an issue when it fails. `release-gate` repeats the sub-modules' race tests too.
- `scripts/cache-tests.sh` fails on a test that now passes as well as on one that now fails (record it with `UPDATE=1`), reports a test that changed only once as flaky, refuses a suite ref the baseline was not made with, installs the suite's packages from a committed lockfile and picks free ports. The Caddy end-to-end tests pick free ports too.
- Lint covers the `integration` and `load` tagged files and refuses unused `//nolint` directives.

## v1.2.0 (2026-10-22)

Over-size responses shared among waiting clients, coalescing across nodes and a local tier for the Valkey store, Go 1.26 support, and fixes for the scenarios the second comparison round showed Weir losing. Four defaults change; each entry under "Changed behavior" gives the way back.

### Changed behavior

- Stale serving: the refresh a stale-while-revalidate hit starts now waits for a slot when none is free outside the foreground reserve, where it was dropped. After a soft purge or a mass expiry every entry is refreshed, at most `MaxConcurrent − ReserveForeground` at a time, and the origin is called once per entry; before, most entries stayed stale until asked for again. At most `Limiter.MaxQueue` refreshes wait, apart from the clients' queue. Early refreshes are still dropped.
- Limiter: every client's fetch may start past `Limiter.MaxPerPartition` while more than `ReserveForeground` plus `PartitionHeadroom` slots are free, not only a fetch under a hit-for-miss marker. One path with many distinct query strings can hold 32 of the 64 origin slots while the rest are idle, where it held 16. Way back: `PartitionHeadroom` at `MaxConcurrent`.
- Breaker: `Breaker.OpenFor` defaults to 1 s (was 5 s) and `Breaker.MaxOpenFor` to `OpenFor` (was 60 s), so the breaker probes about once a second and no longer doubles the period per failed probe. Way back: `OpenFor: 5 * time.Second, MaxOpenFor: time.Minute`.
- Breaker: closing is gradual. Each probe that succeeds doubles the fetches admitted at a time; the breaker closes when that reaches `MaxConcurrent`. `Stats().BreakerState` reads half-open during the ramp.
- Breaker: a half-open period is given up after one minute, or `Timeouts.Origin` plus `Limiter.MaxQueueWait` when that is longer, whatever `MaxOpenFor` is; before, it lasted `MaxOpenFor`. The partition whose probe failed stands aside for half of `OpenFor` when that is under a second.
- A response whose body ends before, or runs past, its declared `Content-Length` is an origin error and is not stored. `TransportOrigin` and `HandlerOrigin` already refused such bodies; a custom `Origin` could deliver one with a clean end of file, and every hit then repeated the wrong length.
- `Retry-After` from the origin is read strictly: a signed number such as `+5` and an RFC 850 date with a local zone are ignored. `If-Modified-Since` uses the same date parser, which never resolves a zone against the host's time zone.
- A caller's `Config.Rand` that returns values outside [0, 1) is clamped. Before, 1 or more made every fresh hit start an early refresh, or none.
- The message of an origin panic reads `weir: origin error: origin panic: ...` (was `weir: origin error: weir: origin panic: ...`). The `RequestError` reason for a nil request is `nil-request`, like the others.
- Caddy: a 4xx that a handler behind `weir` returns as an error (`file_server`'s 404, the `error` directive) goes back to Caddy as an error, so `handle_errors` serves your error page for it. Before, the client got the status with an empty body. It still does not count toward the breaker.
- Valkey store: a record that does not decode is a miss, as an oversized one already was. Before, it counted as the server being unavailable, so five planted values in a row, or a record from a newer version during a rolling upgrade, could open the store breaker.
- Valkey store: `MaxHardEpochs` defaults to 100 000 (was 10 000), the memory store's default since v1.1. A site that hard-purges by URL on every publish could reach 10 000 within the 24 hours a purge is remembered, and further hard purges then failed.
- `weirproxy`: read and idle timeouts, and the listening line is printed only after the port is bound.
- Events: `refresh-dropped` with reason `no-slot` now means the refresh waited up to a minute first, and a refresh still waiting when `Close` begins is dropped with reason `closed`.

### Toolchain

- The minimum Go version is 1.26.0 (was 1.27.0), and CI tests Go 1.26 and 1.27, the two supported releases. Deploy with Go 1.27.3 or 1.26.10 or later: earlier patches carry a `crypto/x509` vulnerability (GO-2026-6809) that `govulncheck` reports as reachable from `weirhttp`.

### Added

- Coalescing across nodes: with the Valkey store's `CoalesceAcrossNodes` (Caddy: `coalesce_across_nodes`), nodes that share a server fetch a missing key once among them instead of once each. New optional store capability `store.Locker`.
- A local tier for the Valkey store: `LocalTier` (Caddy: `local_tier <size>`, `local_epoch_ttl`) keeps an in-process copy in front of the server, so a hit costs no round trip. A purge sent to another node reaches this node's copies within `EpochTTL` (1 s by default).
- Over-size responses are shared. Requests that wait for the same object over `Storable.MaxObjectBytes` read one origin download together instead of each downloading it, holding at most `MaxObjectBytes` between the slowest and the fastest reader. When the others have waited a second in total for the slowest client, it continues on a range request of its own (if the origin offers byte ranges and a strong `ETag`) or is cut off. Only a response the store would accept but for its size is shared.
- `Freshness.NoHeuristic`: a response whose only freshness information is `Last-Modified` gets a lifetime of zero, so it is stored for its validator and revalidated before every use. Before, the heuristic could only be bounded with `HeuristicMax`.
- Caddy: `store valkey { tls_ca_file, tls_server_name, max_object_bytes }`. A Valkey server with a private CA, or whose certificate names another host, can be used from Caddy, and the store's record limit can be set.
- `Limiter.AdaptiveMax` and Caddy's `limiter { adaptive_max }`: an adaptive origin concurrency limit between `MaxConcurrent` and this ceiling. It grows by an eighth while requests wait for a slot and the origin answers well, and drops a quarter on an origin failure or when fetch times double. Off by default: with it on, a few clients get the origin's own error when the limit crosses what the origin can take.
- `memory.Config.SnapshotKeepFreshness` and Caddy's `snapshot_keep_fresh`: entries loaded from a snapshot keep their freshness, so a restart is a warm cache and costs no origin call. Off by default, because a purge sent while the process was down is then not applied to what the snapshot brings back. A marked snapshot read by a version before this one starts cold.

## v1.1.0 (2026-10-13)

Hardening after an adversarial review of `v1.0.1`. Several fixes add exported fields, so this is a minor release.

### Changed behavior

Read these before upgrading. Each has a way back where one makes sense.

- Limiter defaults: `Limiter.MaxQueue` is 8192 (was 1024) and `Limiter.MaxQueueWait` 5 s (was 2 s). The count only bounds memory; with 1024 places, 5 000 keys that expired together shed 3 850 requests that an origin answering in 20 ms would have served in 1.6 s. `Retry-After` on a shed is now 5 to 8 seconds, and a follower waits for its flight up to 40 s (`Timeouts.Origin` plus twice `MaxQueueWait`). Set both fields to get the old behavior.
- Limiter: a foreground fetch for a URL under a hit-for-miss marker may start past `Limiter.MaxPerPartition` while more than `ReserveForeground` plus `Limiter.PartitionHeadroom` (new, default `MaxPerPartition`) slots are free, which is while fewer than 32 of 64 are in use at the defaults. A busy URL that cannot be stored was held to 16 concurrent fetches with the origin idle, which failed 339 of 500 simultaneous clients. Requests without a marker, a cache-busting flood among them, are capped as before. `PartitionHeadroom` equal to `MaxConcurrent` restores the strict cap for every fetch.
- Breaker: a foreground request refused because the half-open probe is in flight waits for it, for at most `Limiter.MaxQueueWait`, and is then served or refused; at most `MaxQueue`/4 wait at once. Before, 199 of 200 clients that arrived with the probe got 503 from an origin that had recovered. A request with a stale response to serve does not wait.
- Caddy: new `max_object_bytes` (the adapter had no key for `Storable.MaxObjectBytes`, so nothing over 1 MiB could be stored) and `limiter { partition_headroom }`.
- Coalescing: a follower whose `Coalesce.FollowerMaxWait` expires without a servable stale entry keeps waiting for its flight until `Timeouts.Origin` plus twice `Limiter.MaxQueueWait` after it joined, and only then fetches for itself. Before, 100 requests for one key behind an origin that answered in 15 s made 16 fetches and 84 responses 503. `EvCoalesceTimeout{direct}` now means the later deadline.
- Breaker: it opens only when the failures in the window come from at least `Breaker.MinPartitions` (new, default 2) partitions, or when nothing in the window succeeded. A path whose half-open probe failed leaves the next probe to another path for one second. Before, 20 responses 504 from one path opened it for every path. `MinPartitions: 1` is the old rule; set it for an origin whose traffic is one path.
- Markers: an object over `Storable.MaxObjectBytes` writes a hit-for-miss marker, and a full response that is not storable replaces the stale response the request found. Behind an over-size marker the response is streamed, and a response whose `Content-Length` exceeds the limit is streamed without the buffered read. An error status never replaces a stored response. Cost: a URI that turns `private` loses its stale-if-error copy at once.
- Streams: `Timeouts.StreamIdle` also ends a stream that nobody reads for that long, and `weirhttp.WriteResponse` gives each write of a live stream a deadline of the same length. A consumer that pauses longer than `StreamIdle` between reads of a streamed response is cut.
- Invalidation: on an in-process store with no keyed header, keyed cookie or experiment, an unsafe request writes its invalidation epoch only when the URI has a record or a fetch in progress, and a variant is served only while its vary spec lists it. Before, 500 000 unsafe requests to uncached URIs sent about half of all other entries back to the origin.
- `weirhttp.TransportOrigin` removes `Forwarded`, `X-Real-Ip` and `X-Forwarded-*` from requests that are passed through, by default. `XForwarded: weirhttp.XForwardedKeep` is the old behavior; `XForwardedSet` sets them from the request. A cacheable fetch is sent as the engine built it in every mode, so a field that `Forward.Allow` or `Key.Headers` names still reaches the origin.
- Caddy: every forwarded request has a replacer bound to itself, so `{http.request.header.X}`, `{http.request.cookie.X}` and `{http.request.uri}` behind `weir` read what the origin is sent. Placeholders that a matcher or handler in front of `weir` defined (`{http.regexp.*}`, `{http.auth.*}`, `map` outputs) are empty behind it; `client_placeholders` restores the old binding.
- A `GET` or `HEAD` that declares a body is passed through with it and never cached. Before, the body was dropped and the answer cached.
- An encoded response is stored as if `Vary` named `Accept-Encoding`, so a compressed body without `Vary` is no longer served to a client that asked for another coding.
- A 304 whose entity-tag does not weakly match the stored one is discarded and the request repeated without conditionals.
- `Close` returns 5 s after it has cancelled the engine's goroutines even when an `Origin` ignores its context, with an error that says so. Before, it did not return.
- A stalled or failed request body ends in `ErrRequestBodyTimeout` (408) or `ErrRequestBody` (400) and is not a breaker outcome. One path holds at most half the upload pool.
- A 502, 503 or 504 marked `no-store` or `private` writes no negative entry. The `Retry-After` of a shed request is the queue wait plus 0 to half of it in whole seconds, 5 to 8 seconds at the defaults.
- Memory store: `MaxHardEpochs` defaults to 100 000 (was 10 000). The engine's own store and the Caddy adapter use shards of about 16 MiB, so a store above 256 MiB has more than 16 shards and its largest object is 1.6 MiB unless `Storable.MaxObjectBytes` asks for more.
- Hosts may contain `_`. `TRACE` and `OPTIONS` honor `Max-Forwards`.

### Added

- `Request.Client` and `Limiter.MaxPerClient` (0: off): a cap on one client's requests at the origin, whatever URLs they name. `weirhttp.RequestFrom` fills `Client` from the peer address; the Caddy adapter uses `client_ip` and gains `limiter { max_per_client N }`.
- `Breaker.MinPartitions`.
- `Request.PassThrough`, set on the request an `Origin` receives for a pass-through.
- `store.FetchTracker`, an optional capability of in-process stores that the memory store implements.
- `ErrRequestBody`, `ErrRequestBodyTimeout`.
- `weirhttp.XForwardedMode` and `TransportOrigin.XForwarded`.
- Response trailers of a streamed response reach the client: a response body may implement `Trailer() http.Header`, and both `weirhttp` origins do.
- `Config.KeyGeneration()`: a digest of the settings that change what an unchanged key means, for snapshot file names and remote key prefixes.
- `memory.Shards(maxBytes, maxObject)`.
- With `Client.HonorRevalidation`, request `max-age` and `min-fresh` are applied.
- Caddy key `client_placeholders`.

### Performance

Measured on the reference machine against `v1.0.1`, eight interleaved runs ([docs/benchmarks.md](docs/benchmarks.md)): a hit takes 669 ns instead of 964 and allocates 608 B in 8 objects instead of 1 536 B in 12; hits from 12 goroutines take 225 ns each instead of 1 005; `make load` serves 1 331 k steady hits a second where it served 578 k.

- The miss-rate tracker no longer takes one mutex per cacheable request: a hit takes a read lock and never replaces a counter.
- A hit keeps its request state on the stack and does not build the forwarded header, which only a miss, a pass-through or a vary lookup reads.
- A request that creates a flight looks at the store once more before it fetches, so a lookup that just missed the previous flight's response no longer costs a second fetch.
- Hard-epoch lookups are skipped when no hard epoch is newer than the entry. The limiter's release walk stops once no slot is free.
- `observe/prom` keeps the request counter of each outcome once resolved: one request event costs about 30 ns instead of 95 across 12 goroutines.
- A stored response gets a `Content-Length` when the origin sent none, so a hit is written with its length. `weirhttp.WriteResponse` no longer deep-copies the header.

### Known limits, unchanged

- Coalescing is per process, and a remote store has no local tier in front of it (both added in v1.2).
- With `Limiter.MaxPerClient` off, which is the default, a flood of distinct paths can still take every origin slot.
- An unknown method still invalidates on 2xx or 3xx, as RFC 9111 §4.4 requires; `identity;q=0` still gets `identity`.

Earlier entries under this heading:

- The root module no longer ships the website: `site/` has its own `go.mod`, which keeps it out of the module zip (about 0.16 MB smaller than `v1.0.1`). No change to any Go package.
- Repository: `main` and `release/*` are protected by GitHub rulesets (pull request and a green `check` for `main`; no force-push or deletion for both).

## v1.0.1 (2026-10-12)

Documentation release. No change to the behavior or the API of any module; the only Go changes are two tests and one doc comment. It exists so that pkg.go.dev shows the current README.

- Documentation: a website at https://weir.ashwinsathian.com (source in `site/`, built from this repository), a shorter README that links to it, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md` and issue templates. The README's table of settings that take a protection back moved to the site's tuning page.
- Site: links inside text taken from repository documents now point at the right GitHub path, and the build fails on a GitHub link to a file that is not in the repository.
- Wording corrections in docs/01 (status line, the targeted cache-control non-goal), docs/03 (a note on what its flows do not cover), the runbook (8.9 step 1 agrees with 7.8 about `caddy validate`) and docs/benchmarks.md (a "Current results" section). No requirement, default or signature changed.
- Documents: threat model rows for the experiment dimensions (signing keys, header aliases, `Set-Cookie` isolation, the assignment cookie on the forward, cookie tossing, exposure floods), with their residual risks and runbook advice to use `{env.NAME}` key placeholders and a `__Host-` cookie name. No behavior change.
- `store/valkey` is tested only against Valkey 8.1 (in CI). The v1.0.0 notes below said "Valkey 7 or later" without saying what was tested; they now do.
- README, runbook and the Caddy package comment name `v1.0.1` in their install lines. Tags: `v1.0.1`, `observe/prom/v1.0.1`, `store/valkey/v1.0.1` and `caddy/v1.0.1`.

## v1.0.0 (2026-10-12)

First stable release. It supersedes the `v0.1.0` tag, which predates most of the engine and cannot be used with the sub-modules.

The copy of this file inside the `v1.0.0` tag reads "v1.0.0 (unreleased)": the date was added on `main` after the tag. It lists the same changes; two headings and three lines were corrected here afterwards.

Tags: `v1.0.0`, `observe/prom/v1.0.0`, `store/valkey/v1.0.0` and `caddy/v1.0.0`. The release candidates `v1.0.0-rc.1` and `v1.0.0-rc.3` stay on the module proxy for all four modules; `caddy/v1.0.0-rc.2` is the same commit as `caddy/v1.0.0-rc.1` and has no counterpart in the other modules.

### Engine (root module)

- RFC 9111 shared-cache decisions per request, including conditional requests, `Vary`, `Age`, `Cache-Status` (RFC 9211), single-range responses from cache, and targeted cache-control (RFC 9213).
- Request coalescing with a follower wait bound and leader aging, TTL jitter, probabilistic early refresh, stale-while-revalidate and stale-if-error, a circuit breaker, negative caching and lazy purges (soft, hard and Cache Groups; optional eager hard purge).
- An origin concurrency limiter with per-partition fairness, an upload pool, a per-host cap and per-owner store quota for multi-tenant use, and a miss-rate anomaly detector.
- A cache key that is a security boundary: the forwarded request equals the keyed request, with strict `Vary` and cookie handling and fuzzed parsers.
- Memory store (S3-FIFO) with snapshots across restarts; the `store.Store` interface and its optional capability interfaces.
- Experiment-aware key dimensions (`Config.Experiments`): signed assignment cookie, consent gate, up to 4 signing keys of 32 to 256 bytes, `EvExposure`.
- `weirhttp` adapters for `net/http`.

### Modules

- `observe/prom`: Prometheus observer and collector.
- `store/valkey`: shared store for several nodes (written for Valkey 7 or later; tested only against Valkey 8.1, in CI; `maxmemory-policy` must be `volatile-lfu`, another `volatile-*` policy or `noeviction`).
- `caddy`: the `weir` handler, Caddyfile and JSON configuration, admin purge API, `experiments` block. Built against Caddy v2.11.7.

### Fixed before the first release candidate

- Experiment signing keys are limited to 4 keys and 256 bytes each.
- A stored response or negative entry whose status cannot be written by an HTTP server is treated as a miss.
- `TransportOrigin` no longer panics when `http.DefaultTransport` has been replaced, and returns an error for a missing `Target`.
- An origin body whose `Read` panics is closed instead of leaked.

### Changed between v1.0.0-rc.1 and v1.0.0

- `Key.QuerySort` sorts by parameter name only and keeps the order of a repeated name's values (`ids=3&ids=1` is no longer rewritten to `ids=1&ids=3`).
- An unkeyed `Cache-Control` or `Pragma` request field is forwarded only as a plain directive list (at most 8 lines and 256 bytes, letters, digits, `-`, `_`, `=`, `,` and space); anything else is dropped for that request.
- A `Range` request that also carries `If-Match` or `If-Unmodified-Since` gets the full 200 instead of a 206: Weir does not evaluate those preconditions.
- `store.Entry.Size` charges 48 bytes per header name and 16 per header value and vary name, so a memory store holds somewhat fewer small entries per byte of `MaxBytes` and can no longer be made to hold many times its limit.
- `store/valkey`: new `Config.MaxObjectBytes` (64 MiB). Larger values are never read whole and count as misses; `*Store` now reports its limit, so `weir.New` rejects a larger `Storable.MaxObjectBytes`.
- The root module builds for `js/wasm` and `wasip1/wasm`.

### Requirements

- Go 1.27.2 or later for anything you deploy. Earlier 1.27 releases carry standard library vulnerabilities that `govulncheck` reports against `weirhttp`.

### Known limits

- Pointer-light memory layout deferred: GC cost at 1M entries is about 1 µs per request on the reference machine (Apple M4 Pro; 1.76 µs on a 4-core Xeon), inside the 2 µs gate.
- The `caddy` module imports the root module's `internal/keys`, so the four modules must be used at the same version (with xcaddy, pin the root module and `caddy` to it explicitly).
- `Engine.Close` waits for origin goroutines; an `Origin` that ignores its context can delay it.
- `store/valkey`: a new or flushed server stores nothing usable for `MaxClockSkew` + 1 s (2 s by default) after the first request; a value at an entry key that fits `MaxObjectBytes` but is not a Weir record counts as a store error. The Caddyfile has no key for `MaxObjectBytes`.

Install: see the README.
