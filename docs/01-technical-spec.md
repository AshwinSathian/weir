# Weir technical specification

Status: v1.0, implemented through Phase 3 (first approved for Phase 0 and Phase 1; later phases added in §13, §14 and docs 08 and 10)
Date: 2026-12-19
Owner: Ashwin Sathian
Module: `github.com/AshwinSathian/weir`
Supersedes: the interface sketch in [00-design-doc.md §7.2](00-design-doc.md)

This document states what Weir must do. It is normative. [02-architecture.md](02-architecture.md) explains how the pieces fit, [03-hld.md](03-hld.md) walks the request flows, and [04-lld.md](04-lld.md) gives the exact types and algorithms. When this spec and a lower-level document disagree, this spec wins and the other document has a bug.

The key words MUST, MUST NOT, SHOULD, SHOULD NOT and MAY carry their RFC 2119 meaning. Every requirement has an ID (`FR-KEY-3`, `NFR-4`) so tests and commits can cite it.

## 1. Scope

Weir is a Go library that sits between an HTTP server and an origin and decides, per request, whether to answer from a shared cache, refresh in the background, coalesce with an in-flight fetch, fetch under a concurrency budget, serve stale, or shed. It implements the shared-cache half of RFC 9111 plus the resilience behaviors listed in the seed's failure-mode taxonomy (§6 of the seed, referred to below as T6.1 through T6.13).

Phase 1 delivers:

- the `weir` engine package (stdlib only),
- the `store` interface package and an in-process `store/memory` implementation,
- a `store/storetest` conformance suite,
- a `weirhttp` package that adapts the engine to `net/http` (middleware and a `RoundTripper`-backed origin), used as the reference adapter and as the integration-test harness.

Phase 1.x (milestones M11 to M15, §13) adds single-range responses, targeted cache-control fields, snapshots, per-host fairness and eager hard purge. Phase 2 adds the Caddy module in a separate Go module ([08-caddy-adapter-spec.md](08-caddy-adapter-spec.md)). Phase 2.5 adds a Valkey store in a separate Go module. Phase 3 adds experiment dimensions ([10-experiments-spec.md](10-experiments-spec.md)). Phases 2 and later are in scope here only through the extension points Phase 1 must leave open.

### 1.1 Goals

- G1. RFC 9111 shared-cache behavior for GET and HEAD, including validation (304), Vary, Age, and invalidation on unsafe methods.
- G2. No origin stampede from any of: a hot key expiring, many keys expiring together, a purge, a cold start, a storage outage, or an attacker generating guaranteed misses.
- G3. Origin outages degrade to stale content or fast errors, never to a queue of requests each paying the full origin timeout.
- G4. The cache key is a security boundary. No request input can influence the origin's response without also influencing the key.
- G5. Every decision is observable through one event stream and an RFC 9211 `Cache-Status` header.
- G6. The core module has zero third-party dependencies.

### 1.2 Non-goals

- Not a reverse proxy. Weir never opens sockets, terminates TLS, or speaks HTTP wire formats. Adapters do.
- Not a WAF, bot filter, or per-client rate limiter. Weir bounds origin load; it does not decide which clients deserve service. A flood of distinct paths can still consume the origin budget; see [06-threat-model.md](06-threat-model.md) T-12.
- Not a CDN. One process, one logical origin per `Engine`.
- Not a private (browser) cache. Weir is always a shared cache in the RFC 9111 sense.
- No partial-object storage. 206 responses from the origin are never stored. Weir answers single byte ranges from complete stored objects (M11, §13.1); multi-range requests get the full 200.
- No trailer storage. Trailers from the origin are discarded on stored responses (RFC 9111 §3.1 permits this).
- Targeted cache-control fields (RFC 9213) were not part of M1 to M10. They arrived in M12 (§13.2) and are implemented.
- No persistence across crashes. Graceful shutdowns snapshot the memory store (M13, §13.3); `Warm` covers everything else.
- No multi-node cache coherence before Phase 2.5. Memory-store deployments run one Caddy node (D17); several nodes share a cache only through the Valkey store (runbook §8).

## 2. Decisions locked before this spec

These were settled with the project owner on 2026-09-27 and are not reopened by implementation work. Rationale and rejected alternatives live in [02-architecture.md §6](02-architecture.md).

| ID | Decision |
|---|---|
| D1 | The engine owns the origin fetch. Adapters pass an `Origin`; the engine runs coalescing, limiting, breaking and background refresh itself. The seed's `Decide`/`Complete` split is dropped. |
| D2 | The in-memory store is built in-repo: sharded, byte-weighted S3-FIFO. No cache library dependency. |
| D3 | The root module imports only the Go standard library. Metrics exporters, Valkey and Caddy live in separate modules. |
| D4 | Forwarding is strict by default: for cacheable requests the origin receives only headers that are keyed, explicitly allowed, or required by protocol. |
| D5 | Client request cache directives that force revalidation (`no-cache`, `max-age`, `min-fresh`, `max-stale`, `Pragma: no-cache`) are ignored by default. |
| D6 | Weir serves stale only when the origin permits it. Operator default stale windows exist but are zero by default. |
| D7 | The target spec is RFC 9111 (which obsoletes RFC 7234), with RFC 5861, RFC 9110, RFC 9211 and RFC 9875. |
| D8 | TTL jitter only ever shortens freshness. |
| D9 | Time-dependent tests use `testing/synctest`. There is no injected `Clock`. Randomness is injectable. |
| D10 | Minimum Go version is 1.27 (for `httptest.NewTestServer` and `synctest.Sleep`). |
| D11 | Single-range 206 from complete stored objects (M11). |
| D12 | Targeted fields `Weir-Cache-Control` then `CDN-Cache-Control` (M12), with `private`, `no-store` and `no-cache` in `Cache-Control` still binding (stricter than RFC 9213). |
| D13 | Static origin concurrency limit by default; an opt-in adaptive limit since v1.2 (FR-LIM-8), built after the second comparison round showed the static one refusing clients an origin could have served. |
| D14 | Phase order after Phase 1: Caddy adapter (2), then Valkey store (2.5). |
| D15 | Graceful-shutdown snapshot of the memory store, loaded as soft-stale (M13). |
| D16 | Per-host fairness: limiter per-host cap and memory-store per-owner byte quota (M14), off by default in the library, on in the Caddy adapter for multi-host sites. |
| D17 | Phase 2 runs a single Caddy node; multi-node waits for the Valkey store. Lifted 2026-10-11 (P25-07b): several Caddy nodes may share one cache through the `store valkey` block, under the rules in runbook §8. A memory-store site is still one node per cache. |
| D18 | Hard purge is lazy; `Purge.Eager` additionally deletes matching records now (M15). |
| D19 | Remote-store epoch lookups fail open with an event (T-9). |
| D20 | `Cache-Status` on by default with minimal parameters. |
| D21 | `Key.AcceptEncoding` default stays `["gzip"]`; docs steer operators to list what their origin produces. |
| D22 | Negative caching on by default, 2 s. |
| D23 | Prometheus is the first exporter module. |
| D24 | Repository private on GitHub from Phase 0, public with `v0.x` tags once the key-boundary security review (M7-05) merges, `v1.0.0` at the end of Phase 1 (amended 2026-10-11: after Phase 3, with `observe/prom`, `store/valkey` and `caddy` tagged at the same version, sub-module tag prefix equal to its directory; see [release.md](release.md)). Amended 2026-10-02 from "from M1": the M7 key-boundary work kept finding poisoning paths (#44), and a public `v0.1.0` invites adoption before the review closes them. |
| D25 | Requests that carry a body use a separate upload limiter pool; adapters must bound request bodies and read time (§14.1). |
| D26 | Origin timeout covers headers and buffered bodies; streamed bodies are bounded by an idle timeout, not a total (§14.2). |
| D27 | Upgrade and `CONNECT` requests are rejected by `Serve`; adapters route them around Weir (§14.3). |
| D28 | `text/event-stream` responses are never buffered, coalesced or stored (§14.4). |
| D29 | `traceparent`, `tracestate` and `X-Request-Id` are forwarded by default in addition to `Forward.Allow`; `Forward.NoTraceHeaders` turns them off; malformed `traceparent` is dropped (§14.5). |
| D30 | `Key.QueryDrop` stays empty by default; the `weir.TrackingParams()` preset is provided. It is a function returning a new slice of 21 patterns per call, because an exported slice variable would be mutable package state that one caller could change for every engine in the process. |
| D31 | No default cookie bypass; a sampled report of stripped cookie names helps operators configure `Bypass` (§14.6). |
| D32 | No prefix purge; sections are purged through `Cache-Groups`. |
| D33 | Runtime incident modes via `Engine.SetMode` with a mandatory expiry (§14.7). |
| D34 | Caddy adapter returns `caddyhttp.Error` so `handle_errors` applies. |
| D35 | Default memory-store size derives from `GOMEMLIMIT` when set (§14.8). |
| D36 | Store stays on the Go heap. M10 measured 13.6% to 15.4% of busy CPU as GC at 1M entries under saturated hits (4-core Xeon, docs/benchmarks.md). M16-01 (2026-10-09) prototyped a pointer-free layout: GC fell from 1.76 to 0.014 µs per request, but decoding on every hit added 12 allocs/op and 41% ns/op to `ServeHitSmall`, failing NFR-5, so a layout change would also need a serve-from-encoded-bytes path (a store contract change). The gate is GC µs per request at 1M entries, 1 KiB bodies and default `GOGC`: at most 2 µs (heap layout 1.76 µs on the 4-core Xeon, 1.08 µs on the reference machine, 2026-10-11). It is a cost per harness hit (about 1.7 KiB allocated per request): a server that allocates more per request pays proportionally more, and it assumes `GOMEMLIMIT` unset, since a memory limit makes cycles more frequent than `GOGC` implies; the share of busy CPU depends on the denominator and is reported only. `GOGC=200` (0.93 µs for about one live-heap size more headroom) is the documented operator lever. The pointer-light layout is deferred; it reopens, as a design change first, if a deployment exceeds the gate or needs more than 1M entries. |
| D37 | Vary overflow refuses new variants and reclaims slots of expired or evicted ones. |
| D38 | Hit-for-miss TTL stays 30 s. |
| D39 | 302 and 307 are storable by default, only with explicit freshness. |
| D40 | Vulnerabilities reported through GitHub private vulnerability reporting; `SECURITY.md` in the repository before it goes public (D24). |
| D41 | License Apache-2.0. |
| D42 | Support the two latest Go releases; the minimum rises only when it leaves that window. |
| D43 | Informational (1xx) responses from the origin, including `103 Early Hints`, are not relayed to clients; only the final response is served and cached (2026-10-11, from the cache-tests `interim-*` rows). |

## 3. Terminology

Terms from the seed glossary ([00-design-doc.md §12](00-design-doc.md)) apply. Additional terms:

- Primary key: the SHA-256 digest of the canonical encoding of the request's keyed inputs (method class, scheme, host, path, rewritten query, configured key headers and cookies).
- Vary spec: a small stored record, keyed by the primary key, listing the header names the origin's latest response named in `Vary`.
- Variant key: the digest of the primary key plus the normalized values of the vary-spec headers taken from the forwarded request.
- Forwarded request: the request Weir hands to the `Origin`. It is derived from the client request by the rewrite rules in §5.3 and is the only input the key is computed from.
- Flight: one in-progress origin fetch shared by a leader and zero or more followers.
- Partition: the scheme, host and path of a request, without the query. Used for fairness and miss-rate tracking.
- Epoch: a timestamp and mode (soft, invalid, hard) attached to a tag. An entry stored before its tag's epoch is treated as soft-stale, invalid, or purged. Every entry has two implicit tags (global, URI) plus its `Cache-Groups`.
- Origin-health failure: a transport error, an origin timeout, or a response with status 502, 503 or 504. These are the only failures that move the circuit breaker or create negative entries.

## 4. Public API

Exact signatures. Unexported details are in [04-lld.md](04-lld.md).

```go
package weir

// New validates cfg, applies defaults and returns a ready engine.
// It returns an error wrapping ErrInvalidConfig for any invalid field.
func New(cfg Config) (*Engine, error)

// Serve answers one request. It never returns (nil, nil). On a nil error the
// caller owns resp.Body and MUST close it. A non-nil error means no response
// could be produced; StatusCode(err) gives the status an adapter should send.
func (e *Engine) Serve(ctx context.Context, req *Request, origin Origin) (*Response, error)

// Purge invalidates by tag, by URL, or everything. Soft purge is the default.
func (e *Engine) Purge(ctx context.Context, p Purge) error

// Warm fetches each request through the normal path at background priority
// and stores what is storable. It stops at the first ctx cancellation.
func (e *Engine) Warm(ctx context.Context, reqs iter.Seq[*Request], origin Origin) (WarmStats, error)

// Close rejects new Serve/Warm calls with ErrClosed, waits for background
// fetches until ctx is done, then cancels the rest. It closes the store only
// if the engine created it.
func (e *Engine) Close(ctx context.Context) error

// SetMode switches incident modes for ttl (required, at most 24 h, ignored for ModeNormal); see §14.7.
func (e *Engine) SetMode(m Mode, ttl time.Duration) error

// Stats returns point-in-time gauges for exporters: in-flight origin fetches,
// queued fetches, breaker state, and store bytes when the store reports them.
func (e *Engine) Stats() EngineStats

// Origin produces responses for forwarded requests. Fetch MUST honor ctx:
// return promptly once ctx is done, and make body reads fail after that.
// Close depends on it (FR-LCY-2). Fetch may be called after the request that
// triggered it has finished (background refresh), and concurrently.
type Origin interface {
	Fetch(ctx context.Context, req *Request) (*Response, error)
}

type OriginFunc func(ctx context.Context, req *Request) (*Response, error)

func (f OriginFunc) Fetch(ctx context.Context, req *Request) (*Response, error)

type Request struct {
	Method   string      // exactly as received; methods are case-sensitive
	Scheme   string      // "http" or "https"
	Host     string      // authority (host[:port]) the client addressed
	Path     string      // origin-form path, still percent-encoded, as received
	RawQuery string      // query without the leading '?', as received
	Header   http.Header // never mutated by Weir
	Body     io.ReadCloser // nil for GET and HEAD; passed through for other methods
	Client   string        // who sent it, for Limiter.MaxPerClient (FR-FAIR-4); never keyed; forwarded only on a pass-through
	PassThrough bool       // set by Weir on the Request an Origin receives for a pass-through (FR-FWD-8); ignored on input
}

type Response struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser // never nil on responses returned by Serve
	Cache      CacheInfo     // set by Serve; ignored on responses returned by an Origin
}

type CacheInfo struct {
	Hit       bool          // answered without contacting the origin for this request
	Fwd       FwdReason     // why the request went forward; FwdNone when Hit
	Stale     StaleReason   // non-zero when a stale response was served
	FwdStatus int           // origin status when Fwd != FwdNone (304 on revalidation)
	Stored    bool          // the forwarded response was stored
	Collapsed bool          // this request waited on another request's flight
	TTL       time.Duration // remaining freshness at send time; negative when stale
	Detail    string        // implementation detail for Cache-Status, e.g. "negative"
}
```

`Purge` (fields `Mode`, `All`, `URLs`, `Origin`, `Groups`, and `Eager` from M15), `WarmStats` and `EngineStats` are defined in [04-lld.md §1.2](04-lld.md).

`FwdReason` values mirror RFC 9211 §2.2: `FwdNone`, `FwdBypass`, `FwdMethod`, `FwdURIMiss`, `FwdVaryMiss`, `FwdRequest`, `FwdStale`. `StaleReason` values: `StaleNone`, `StaleWhileRevalidate`, `StaleIfError`, `StaleShed`, `StaleCircuitOpen`, `StaleCoalesceTimeout`.

Errors (all comparable with `errors.Is`):

| Error | Meaning | `StatusCode(err)` |
|---|---|---|
| `ErrInvalidRequest` (wrapped in `*RequestError` carrying a reason) | the request failed input validation (§5.1) | 400 |
| `ErrShed` | no origin slot within the queue budget and nothing stale to serve | 503 |
| `ErrCircuitOpen` | breaker open and nothing stale to serve | 503 |
| `ErrOriginTimeout` | the origin did not answer within `Timeouts.Origin` (`Timeouts.Background` for background refresh and `Warm`) | 504 |
| `ErrMustRevalidate` | a `must-revalidate` entry could not be validated | 504 |
| `ErrOnlyIfCached` | `only-if-cached` request with no usable stored response | 504 |
| `ErrRequestBody` | the client's request body could not be read while the origin was receiving it (FR-CB-1) | 400 |
| `ErrRequestBodyTimeout` | the origin deadline passed while the origin was waiting for the client's request body (FR-CB-1) | 408 |
| `ErrOrigin` (wrapped in `*OriginError`) | the origin returned a transport error | 502 |
| `ErrClosed` | the engine is closed | 503 |
| `ErrUpgradeNotSupported` | `CONNECT` or protocol upgrade reached `Serve` (FR-UPG-1) | 501 |
| `context.DeadlineExceeded` | the caller's context expired | 504 |
| `context.Canceled` | the caller went away | 499 (log hint; adapters write the bare status, no body, so access logs record the disconnect) |
| `ErrInvalidConfig` | returned by `New` only | n/a |

`func StatusCode(err error) int` maps any error to the status above, and to 502 for unknown errors. Shed and circuit-open errors are returned wrapped in `*RetryError{Err, After}`; `func RetryAfter(err error) (time.Duration, bool)` extracts `After` for the adapter's `Retry-After` header.

Package `store` (import path `github.com/AshwinSathian/weir/store`) defines `Store`, `Entry`, `Key`, `Epoch` and the sentinel errors `ErrNotFound` and `ErrUnavailable`. Its full contract is [05-storage-interface-spec.md](05-storage-interface-spec.md).

## 5. Functional requirements

### 5.1 Request validation (T6.9)

- FR-VAL-1. `Serve` MUST reject, with `ErrInvalidRequest`, a request whose `Scheme` is not `http` or `https`; whose `Host` is empty, longer than 255 bytes, or not a syntactically valid `host[:port]` (letters, digits, `.`, `-` and, from v1.1, `_`, which container and cluster service names use; or IPv4, or bracketed IPv6; port 1–65535); whose `Path` does not start with `/` (the only exception is `*` with method `OPTIONS`), exceeds `Limits.MaxPathBytes` (default 8 KiB), contains any byte outside 0x21–0x7E, contains a raw `#` or `?`, or has a malformed percent escape; whose `RawQuery` exceeds `Limits.MaxQueryBytes` (default 8 KiB), has more than `Limits.MaxQueryParams` (default 256) `&`-separated segments, contains any byte outside 0x21–0x7E, or contains a raw `#` (RFC 9112 §3.2: origin-form has no fragment, and an origin would read one, so `/a#x` would split the cache for `/a`; the escaped `%23` and `%3F` stay valid); or whose `Method` is not an RFC 9110 token.
- FR-VAL-2. Validation MUST run before any store access, flight lookup or origin contact. A rejected request costs no origin capacity.
- FR-VAL-3. For every header that participates in the key or is rewritten for forwarding, Weir MUST apply that header's normalizer (§5.2.3). A normalizer MUST map every malformed, oversized (over `Limits.MaxKeyedHeaderBytes`, default 1 KiB after combining lines), or non-ASCII value to one fixed fallback: "absent" for generic headers (the forwarded request then omits the header) and `identity` for `Accept-Encoding`. For `Cookie` the limit applies to the keyed pairs as forwarded (FR-KEY-6), not to the received lines: unkeyed cookies do not count, and keyed pairs over the limit make every keyed cookie absent. Key and forwarded request always carry the same fallback. Malformed keyed headers never cause a bypass, a rejection, or a distinct cache key per malformed value.
- FR-VAL-4. No input, however malformed, may cause a panic. Every parser in the request path has a fuzz target ([07-testing-strategy.md §5](07-testing-strategy.md)).

### 5.2 Cache key (T6.7, T6.9)

- FR-KEY-1. The primary key MUST be SHA-256 over a canonical encoding in which every field is tagged and length-prefixed. No two distinct tuples of keyed inputs may encode to the same bytes. String concatenation with delimiters is forbidden.
- FR-KEY-2. The primary key inputs are exactly: method class (`GET` and `HEAD` share class `GET`), lowercase scheme, normalized host, path, rewritten query, and the configured `Key.Headers` and `Key.Cookies` values after normalization. Nothing else enters the primary key.
- FR-KEY-3. Host normalization: ASCII lowercase, default port removed (`:80` for http, `:443` for https), trailing dot removed. No IDNA processing.
- FR-KEY-4. The path is used byte-for-byte as received unless `Key.NormalizePath` is true, in which case percent-encoded unreserved characters other than `.` are decoded and remaining percent escapes are uppercased (RFC 3986 §6.2.2.1–6.2.2.2). `%2E` stays escaped, so normalization never builds a `.` or `..` segment that a filter in front of Weir did not see (T-1). Dot-segments are never resolved. Whatever form the key uses, the forwarded request MUST carry the identical path bytes.
- FR-KEY-5. Query handling operates on raw `&`-separated segments without decoding. A segment's name is the bytes before the first `=`. `Key.QueryDrop` removes matching segments; `Key.QueryKeep`, when non-empty, removes all non-matching segments; `Key.QuerySort` sorts remaining segments by the raw bytes of their names with a stable sort, so the segments of a repeated name keep the order the client sent (`ids=3&ids=1` and `sort=price&sort=name` mean something in that order to an origin; a bare `a` and `a=` are the same name). Name patterns match exactly or by trailing `*` prefix (`utm_*`). The resulting query is used in the key and MUST be the query forwarded to the origin. Empty segments are dropped. A query that becomes empty is forwarded without `?`.
- FR-KEY-6. Cookies listed in `Key.Cookies` are extracted from all `Cookie` header lines (RFC 6265 `name=value` pairs separated by `;`). If a named cookie appears more than once with different values, it is treated as absent. The forwarded `Cookie` header MUST contain only the keyed cookies, in `Key.Cookies` order.
- FR-KEY-7. Vary handling uses a two-level lookup: a vary spec stored under the primary key and variants stored under variant keys. Secondary values are read from the forwarded request (after rewriting), never from the raw client request. A response found under a variant key is served only while the vary spec lists that key (v1.1); one left behind by a spec that was evicted or replaced is a miss.
- FR-KEY-8. `Vary: *` MUST prevent storage (RFC 9111 §4.1).
- FR-KEY-9. In `VaryAuto` mode (default), any header named in `Vary` is folded into the variant key, except the sensitive set `Cookie`, `Authorization` and `Proxy-Authorization`, which prevent storage unless listed in `Key.VaryAllow`. In `VaryStrict` mode, a response whose `Vary` names any header not in `Key.VaryAllow` MUST NOT be stored. No configuration can make Weir store a response under a key that omits a header its `Vary` names.
- FR-KEY-10. A response whose `Vary` lists more than `Key.MaxVaryHeaders` (default 8) names MUST NOT be stored. When a primary key already has `Key.MaxVariants` (default 8) live variants, a response for a new variant MUST NOT be stored; the request is answered and counted by the `vary-overflow` event. Its `Cache-Status` member carries no detail for it, only the missing `stored` parameter: no other not-stored reason is shown to clients either, and the cap is an operator's concern (T-27). A variant is live while its ref has not passed `Expires` and its record still exists in the store. Refs past `Expires` are dropped at every spec update; when the update would otherwise be refused at the cap, refs whose record the store no longer has are dropped too, freeing their slots (D37).
- FR-KEY-11. Secondary header values for Vary are matched exactly as forwarded: the same lines, in the same order, byte for byte. Weir does not apply RFC 9111 §4.1's optional normalizations (combining lines, removing whitespace) itself, because a generic normalizer cannot know where a field's syntax allows whitespace (a comma inside a quoted string), and an origin that reads one line answers two lines and their combination differently; a key that treats them as equal would serve one client's answer to the other (T-15). Not matching is always permitted (§4.1), so the cost is a split variant, never wrong content. Headers with a registered normalizer (§5.2.3) are already normalized in the forwarded request (the `Accept-Encoding` bucket, keyed cookies), so their keyed value is that normal form. An absent header only matches absent.
- FR-KEY-12. The key builder MUST be deterministic across processes (no per-process seed in key bytes) so a shared store in Phase 2.5 sees the same keys from every node.

#### 5.2.3 Header normalizers

- `Accept-Encoding`: parsed per RFC 9110 §12.5.3. The value becomes the single most preferred coding from `Key.AcceptEncoding` (default `["gzip"]`) that has a non-zero qvalue, explicitly or via `*`; ties break by list order. If none qualifies the value is `identity`. A request without `Accept-Encoding` also gets `identity`: RFC 9110 permits any coding in that case, but clients that omit the header often cannot decode one. Malformed list members are skipped; a wholly malformed value becomes `identity`. The forwarded request carries `Accept-Encoding: <chosen>`. `Accept-Encoding` is always processed this way, keyed or not, because it is the CVE-2024-35296 input. By default the bucket enters the key only through `Vary` (FR-KEY-7), so an origin that ignores the field keeps one entry per URL; the cost is that a hit-for-miss marker (30 s) or negative entry (2 s) written for one bucket covers the others until a storable response replaces it. An origin whose storability or failures differ by coding lists `Accept-Encoding` in `Key.Headers`: the primary key then holds the bucket and each bucket has its own entry, marker and negative entry.
- Other keyed headers: trimmed, list lines combined with `, `, internal runs of optional whitespace around commas collapsed to one space after each comma. Case preserved (header values are case-sensitive unless their spec says otherwise). A byte outside visible ASCII, space and tab makes the value malformed. The size limit of FR-VAL-3 applies to the combined lines and also to the normalized form, which can be longer (`a,b` becomes `a, b`). A present header with an empty value is keyed and forwarded as empty, apart from an absent one, because the origin can tell them apart.
- Operators cannot register custom normalizers in Phase 1. (Phase 3 key dimensions will use the same hook.)

### 5.3 Forwarded request (T6.7)

- FR-FWD-1. For `GET` and `HEAD` requests that are not bypassed (§5.9), in `ForwardStrict` mode (default), the forwarded request MUST contain only: headers in `Key.Headers`; `Cookie` rewritten per FR-KEY-6 (omitted if no keyed cookies); `Accept-Encoding` per §5.2.3; `Authorization`; `Cache-Control` and `Pragma` (RFC 9111 §5.2 requires proxies to pass cache directives through), each only when it is keyed or is a plain directive list: at most 8 lines and 256 bytes together, no empty line, and only letters, digits, `-`, `_`, `=`, `,` and space; a field outside that shape is dropped for that request, because it reaches the origin unkeyed and must not carry a payload the origin could reflect into a stored response (T-1) or a size a server rejects (T-31), and the engine still acts on the directives the client sent; headers in `Forward.Allow`; and conditional headers Weir itself adds for validation. Client `If-None-Match`, `If-Modified-Since`, `If-Match`, `If-Unmodified-Since`, `If-Range` and `Range` are removed. The forwarded request has no body, whatever the client sent (T-5, fat GET).
- FR-FWD-2. In `ForwardAll` mode, all client headers are forwarded except hop-by-hop fields (RFC 9110 §7.6.1: `Connection`, fields named in `Connection`, `Keep-Alive`, `Proxy-Connection`, `TE`, `Transfer-Encoding`, `Upgrade`, plus `HTTP2-Settings`, which RFC 9113 §3.1 ties to an `h2c` upgrade, and since v1.3 `Proxy-Authenticate` and `Trailer`) and the conditional and range headers listed above. `Proxy-Authorization` is removed too unless `Forward.Allow` names it (since v1.3, in this mode and on pass-through; RFC 9110 §11.7.2 credentials are for a proxy tier). `ForwardAll` weakens G4; `New` MUST log a warning when it is set.
- FR-FWD-3. Unsafe and unknown methods, bypassed requests, and range requests on a miss are forwarded with all client headers except hop-by-hop fields, and with the body.
- FR-FWD-4. `HEAD` requests on a miss are forwarded as `GET` so the response can be stored; the client receives headers only.
- FR-FWD-5. The forwarded request's `Path` and `RawQuery` are exactly the key inputs from FR-KEY-4 and FR-KEY-5.
- FR-FWD-7. Every origin response loses its hop-by-hop fields (the FR-FWD-2 list) and the fields its `Connection` names before `Serve` returns it or stores it, on every path: miss, validation, pass-through and event stream. The strip happens once, in the engine's single origin call (P3), so each adapter gets it without repeating it; adapters may strip again because they own the connection. Every engine decision still reads the response as received: storage (§5.4), freshness and `Age`, event-stream detection (FR-STR-1) and invalidation (FR-INV-1). A field that `Connection` names (for example `Cache-Control: private`, `Vary`, `Set-Cookie`, `Age` or `Location`) has the effect it would have unnamed (T-8), and is then absent from the served and stored response.
- FR-FWD-8. Forwarding fields and trailers at the `weirhttp` origins (v1.1). The engine marks the request an `Origin` receives for a pass-through with `Request.PassThrough`. On such a request `TransportOrigin.XForwarded` decides what happens to `Forwarded`, `X-Real-Ip`, every `X-Forwarded-*` field, the client-address fields of CDNs and load balancers (`True-Client-Ip`, `Cf-Connecting-Ip`, `Fastly-Client-Ip`, `X-Client-Ip`, `X-Cluster-Client-Ip`, `X-Original-Forwarded-For`), and each of these spelled with `_` for `-` (CGI, WSGI and PHP origins read `X_Forwarded_For` as `X-Forwarded-For`; v1.3): `XForwardedStrip` (the zero value) removes them, because there they are what the client wrote; `XForwardedKeep` sends them as the client sent them (the behavior before v1.1); `XForwardedSet` removes them and, when the request names its client (FR-FAIR-4), sets `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host` from the request. A cacheable fetch is sent exactly as the engine built it in every mode (INV-1): it carries such a field only when `Forward.Allow` or `Key.Headers` names it, and it is never given one. Trailers of a response that is streamed to the client (pass-through, over-size, event stream) reach the client: the body an `Origin` returns may implement `Trailer() http.Header`, valid once `Read` has returned `io.EOF`, the engine's stream bodies forward it, both `weirhttp` origins implement it and `weirhttp.WriteResponse` sends what it returns. A stored response has no trailers and its `Trailer` header is not stored. Request trailers are not forwarded. `HandlerOrigin` gives the handler `RemoteAddr` set to `Request.Client` with port 0 on a pass-through request (v1.3; before, it was empty and an IP rate limiter in the handler fell back to client-written fields), and leaves it empty on a cacheable fetch. The Caddy adapter keeps the client's TLS state (`r.TLS`) on a pass-through request and gives a cacheable fetch the empty state. The default `TransportOrigin` transport keeps 64 idle connections per host, the limiter's default `MaxConcurrent` (stdlib: 2).
- FR-FWD-9. A `TRACE` or `OPTIONS` request with one numeric `Max-Forwards` field (RFC 9110 §7.6.2; v1.1) is answered by Weir when the value is 0, with 204 for `OPTIONS` and 405 for `TRACE` (whose answer would echo the request's fields; a server may refuse the method), and is otherwise forwarded with the value less one. Any other `Max-Forwards` is forwarded as sent.
- FR-FWD-10. A `GET` or `HEAD` request that carries a body (a body that is not `http.NoBody` and no `Content-Length: 0`) is passed through with its body, like a bypassed request: never served from the store, never stored, through the upload pool (FR-LIM-7), and not counted by the miss-rate tracker (v1.1). Before v1.1 the body was dropped and the request cached, which is safe against the fat `GET` attack (T-5) but answered one body with the response to another when an origin reads its query from a `GET` body. T-5 still holds, because nothing of such a request reaches the store. `weirhttp.RequestFrom` hands a `GET` or `HEAD` body over only when the request declares one (`ContentLength` not 0), because a server in front may wrap the empty body of a bodyless request, and the body's type would then make every `GET` a pass-through. A bodyless `GET` that an intermediary frames as chunked therefore is passed through uncached; `Cache-Status` shows `fwd=bypass` for it.

### 5.4 Storability (RFC 9111 §3, §3.5)

A response is stored only if all of the following hold. Each failed check increments the `not_stored` event with a reason.

- FR-STO-1. The forwarded method was `GET`.
- FR-STO-2. The status is in `Storable.Statuses`. Default: the RFC 9110 heuristically cacheable set `200, 203, 204, 300, 301, 308, 404, 405, 410, 414, 501` plus `302` and `307` (D39), which are stored only with explicit freshness and never heuristically. 206 and 304 are never stored as new entries.
- FR-STO-3. Neither the request nor the response carries `no-store`, except that a response with `must-understand` and a status in `Storable.Statuses` ignores `no-store` (RFC 9111 §5.2.2.3).
- FR-STO-4. The response has no `private` directive. The qualified form `private="field"` is treated as unqualified.
- FR-STO-5. If the forwarded request carried `Authorization`, the response has `public`, a valid `s-maxage` or `must-revalidate`. The permission also needs a well-formed `Cache-Control` field. A field is malformed when a quoted string in it is never closed, or when `public` or `must-revalidate` carries an argument (`public=no` is not the directive RFC 9111 §5.2.2.9 defines; `public, public=no` conflicts). Weir still reads such a field as strictly as it can, so `private`, `no-store` and `must-revalidate` keep their effect in any form and `public` with an argument is not `public` anywhere (FR-STO-8 included), but a guessed reading may only restrict: a response to an `Authorization` request under a malformed field is not stored (T-8). An `s-maxage` is valid when its argument is delta-seconds and no other rule of FR-FRS-2 makes the lifetime zero (no invalid or conflicting delta-seconds directive in the field). RFC 9111 §4.2.1 makes any other form unusable, so it grants no §3.5 permission: a zero-lifetime entry stored under it could be served stale to another user (T-8).
- FR-STO-6. The response has no `Set-Cookie` field, unless `Storable.StripSetCookie` is true, in which case `Set-Cookie` is removed before storing and still passed to the client that triggered the fetch.
- FR-STO-7. Vary checks FR-KEY-8 to FR-KEY-10 pass.
- FR-STO-8. The response has explicit freshness (`s-maxage`, `max-age`, or `Expires`), or a heuristic lifetime from §5.5, or `public`, or a validator (`ETag` or `Last-Modified`) together with `no-cache` or a zero lifetime. A response with none of these is not stored.
- FR-STO-9. The complete body was received (a body that ends before, or runs past, a declared `Content-Length` is an origin error, v1.2: a custom `Origin` can deliver one with a clean end of file) and its size plus header size is at most `Storable.MaxObjectBytes` (default 1 MiB). Oversized bodies are streamed to the requesting client and not stored.
- FR-STO-10. The `Cache-Groups` field, if present, parses as an RFC 9651 List of Strings with at most `Limits.MaxGroups` (32) members of at most `Limits.MaxGroupBytes` (128) bytes each. A response whose groups exceed these limits is not stored, because a purge could then miss it. This holds with `CacheGroups.Ignore` set too, so `Purge` by group works either way.
- FR-STO-11. Stored headers exclude hop-by-hop fields, fields named in `Connection`, `Proxy-Authenticate`, `Proxy-Authentication-Info`, `Age` (recomputed on serve), `Clear-Site-Data`, `Authentication-Info` and `Set-Cookie2` (since v1.3: they speak to the one client that got the response), and `Set-Cookie` (when stripped). A stored response carries a `Content-Length` that is the length of its stored body (not a 204): a stored body has a length even when the origin sent it chunked, so a hit is sent with it and a `HEAD` reports what a `GET` would. A length the origin declared is replaced by the body's own (v1.2; v1.1 added one only when it was missing), so an `Origin` that declares a length its body does not have cannot plant it in every hit.
- FR-STO-12. When a response is not storable, Weir stores a hit-for-miss marker under the coalescing key (FR-COA-1) for `Coalesce.HitForMissTTL` (default 30 s), unless the key holds a stored response other than the one the request found. A marker never displaces a response another fetch stored meanwhile, and a 304 or a response with an error status (400 or above, whatever its size) never displaces the response the request found, which can still be revalidated or served under stale-if-error. A successful or redirecting full response that is not storable does replace the response the request found (RFC 9111 §4.3.3; v1.1): left in place, that response kept every request waiting on a flight and then fetching again for as long as it was retained. Requests that find a marker skip coalescing and go straight to the origin (still through the limiter). When the response's headers already refuse storage (`private`, `no-store`, `Set-Cookie` and so on) it streams from its headers on instead of being read whole first, and renews the marker; one whose headers allow storage is read and stored as before (v1.3, PERF-2). A later storable response replaces the marker. A response over `Storable.MaxObjectBytes` writes a marker too (v1.1; not a 500, 502, 503 or 504, which is the origin failing), and a request that finds that marker is fetched unbuffered and streamed (coalesced with the others that find it, FR-COA-10), so the next attempt to store the URI comes when the marker has expired. A response whose `Content-Length` exceeds `MaxObjectBytes` is streamed without the buffered read. Markers are written only when the non-storability comes from the response under keyed inputs: never for a request that carried `Authorization` or a `no-store` request directive, never for a request that forwarded a `Forward.Allow` field, or a `Cache-Control` or `Pragma` field that `Key.Headers` does not name, and never under `ForwardAll`, because all of these reach the origin unkeyed and would let one client disable coalescing of a URL for everyone, renewably (T-31). `Cache-Control` and `Pragma` count whatever their value: they are forwarded as sent (FR-FWD-1), with no limit on length or bytes, so an origin or WAF that rejects one (431, 400) would otherwise answer on the shared key. Trace headers alone do not suppress markers, because their shape and byte set are restricted (FR-FWD-6). The cost: on those requests (a browser reload sends `Cache-Control: max-age=0` or `no-cache`, and operators who opt into unkeyed forwarding) an uncacheable URL gets no marker, so it coalesces and followers re-enter (FR-COA-5).
- FR-STO-13. A response without a valid `Date` gets `Date` set to the time it was received before it is stored or forwarded (RFC 9110 §6.6.1). `fetch` sets it, so a miss, a pass-through, a stream and the later hit carry the same value. The stamp has one-second precision, so the stored `Date` can be up to a second before the receipt time.
- FR-STO-14. Content codings (v1.1). The forwarded `Accept-Encoding` is one coding from `Key.AcceptEncoding` or `identity` (§5.2.3). A response with a `Content-Encoding` other than `identity` is stored as if its `Vary` named `Accept-Encoding`, whether or not it does, so each coding holds what the origin sends for it and a compressed body without `Vary` is never served to a client that asked for another coding. An unencoded response without `Vary` is stored once for every coding, as before, unless the URI is already stored per coding (its vary spec lists `Accept-Encoding`): then it becomes the variant of the coding that was asked for (since v1.3), so one request for `identity` no longer replaces the gzip variant. Every response stored per coding is served with `Accept-Encoding` in its `Vary`, the miss that stored it included (since v1.3, RFC 9110 §12.5.5), so a cache in front of Weir keys it too. A response in a coding the fetch did not ask for is stored like any other, under the coding that was asked for: Weir repeats what the origin does for that request and does not judge it (refusing it was tried and dropped, because it also refuses what the conformance suite stores).

### 5.5 Freshness and age (RFC 9111 §4.2)

- FR-FRS-1. Freshness lifetime, first match wins: `s-maxage`; `max-age`; `Expires` minus `Date` (response time if `Date` is absent or invalid); heuristic.
- FR-FRS-2. A directive that appears more than once with different values, or has a non-integer or negative argument, makes the lifetime zero. `delta-seconds` values above 2147483648 are clamped to 2147483648 (RFC 9111 §1.2.2). An invalid `Expires` (including `0`) is a time in the past.
- FR-FRS-3. Heuristic lifetime applies only to statuses in the heuristically cacheable set without explicit freshness, and is `Freshness.HeuristicFraction` (default 0.1) of `Date` minus `Last-Modified`, capped at `Freshness.HeuristicMax` (default 1 h). `Freshness.NoHeuristic` (v1.2) makes it zero: such a response is stored for its validator and revalidated before every use. Without `Last-Modified` the heuristic lifetime is `Freshness.DefaultTTL` (default 0, meaning not stored unless FR-STO-8 allows it via a validator).
- FR-FRS-4. Age follows RFC 9111 §4.2.3 using the `corrected_age_value` form the RFC permits: `corrected_initial_age = age_value + response_delay`, `current_age = corrected_initial_age + (now - response_time)`. The conservative `max(apparent_age, ...)` form is not used, because `apparent_age` compares the origin's `Date` with the local clock: an origin whose clock runs 10 minutes slow would otherwise make every `max-age=300` response stale on arrival and turn the cache off (T-30).
- FR-FRS-5. Jitter (T6.1): when a response is stored or freshened, Weir computes `lifetime_eff = lifetime × (1 − Freshness.Jitter × U)` with `U` uniform in [0, 1) and `Freshness.Jitter` defaulting to 0.10. Jitter applies only when `lifetime ≥ Freshness.JitterMinLifetime` (default 10 s) and is disabled by `Freshness.NoJitter`. It MUST NOT lengthen any lifetime. Stale windows are measured from the jittered expiry.
- FR-FRS-6. Early refresh (XFetch): on a fresh hit whose remaining lifetime is `r`, Weir starts a background refresh when `−Δ × Freshness.EarlyRefreshBeta × ln(U) ≥ r`, where `Δ` is the entry's last fetch duration clamped to [1 ms, 10 s] and `U` is uniform in (0, 1]. Default beta is 1.0. Disabled by `Freshness.NoEarlyRefresh`, and never triggered for lifetimes below `Freshness.JitterMinLifetime`, nor by a request that carries `Authorization` or a `no-store` directive: the refresh would forward that request, so its credentials would decide a shared entry (T-8) and its `no-store` would be overridden (T-31).
- FR-FRS-7. Every response served from a stored entry MUST carry an `Age` header equal to its current age in whole seconds (RFC 9111 §4).
- FR-FRS-8. In-process time arithmetic (age, staleness, epoch comparison in the memory store) uses Go's monotonic clock readings, so a wall-clock step does not extend freshness or make a purge miss entries. Negative intermediate ages clamp to zero. Wall-clock values are used only where they cross a process boundary (codec, remote stores) or come from the origin (`Date`, `Expires`, `Last-Modified`).

### 5.6 Serving from cache and validation

- FR-SRV-1. A fresh entry is served without contacting the origin unless it carries unqualified `no-cache`, in which case it is validated first.
- FR-SRV-2. For client conditional requests answered from a stored or freshened entry (a hit, a revalidated entry, a miss that was just stored, or a flight follower), Weir evaluates `If-None-Match` (weak comparison) and, if absent, `If-Modified-Since` against the stored response and answers 304 when the precondition fails (RFC 9111 §4.3.2, RFC 9110 §13.2.2). This applies only to stored 200 responses and to GET and HEAD; each request is judged by its own conditionals and against the final entry (after a strong-`ETag` mismatch, the retry's entry). An unstorable response passes through unchanged (FR-FWD-1). `If-Modified-Since` without a stored `Last-Modified` uses the stored `Date`. The 304 carries the stored `Cache-Control`, `Content-Location`, `Date`, `ETag`, `Expires` and `Vary` fields (RFC 9110 §15.4.5), plus `Age` and `Cache-Status`.
- FR-SRV-3. To validate a stored entry Weir sends `If-None-Match` with the stored `ETag` and `If-Modified-Since` with the stored `Last-Modified` when present. On 304, it freshens the entry per RFC 9111 §4.3.4 (stored headers updated from the 304 except `Content-Length`, `Content-Encoding`, `Content-Type`, `Content-Range`, `Content-Digest` and `Repr-Digest`, which describe the stored body, and `ETag`, which a matching 304 may send only in weaker form (since v1.3, RFC 9111 §3.2); RFC 9110 §15.4.5 says a 304 should not carry other representation metadata, and keeping the stored values keeps body and labels consistent even under a weak `ETag`), recomputes freshness with new jitter, and serves it. On a full response it applies §5.4. On an origin-health failure it applies §5.8. A 304 whose entity-tag does not match the stored one under the weak comparison (RFC 9110 §8.8.3.2) selects no stored response: it is discarded and the request repeated without conditionals, under the same timeout and slot (v1.1; before it only a strong tag was compared, so a 304 naming another weak tag put its headers on the old body).
- FR-SRV-4. `HEAD` requests are answered from `GET` entries without a body.
- FR-SRV-5. A request with `Range` is answered from a stored entry when the entry is fresh or servable under SWR: a single satisfiable range gets a 206 slice, and everything else the full 200 (FR-RNG-1 to FR-RNG-3; RFC 9110 lets a server ignore `Range`). Otherwise it is forwarded with its `Range` and `If-Range` fields (so the origin applies `If-Range`, RFC 9110 §13.1.5), is not coalesced, is not stored, and does not create hit-for-miss markers. The origin's 206 or 200 goes back as is, whatever conditional headers the client sent (FR-FWD-1 removes them from the forwarded request); that is compliant, since the response costs bandwidth but is not wrong, while a hit evaluates the client's preconditions (FR-SRV-2). FR-RNG-4 may start a background fill after the pass-through.
- FR-SRV-6. `only-if-cached` in the request is always honored: a usable stored response or `ErrOnlyIfCached`.
- FR-SRV-7. Request `no-store` is always honored: the response is not stored.
- FR-SRV-8. With `Client.HonorRevalidation` false (default), request `no-cache`, `max-age`, `min-fresh`, `max-stale` and `Pragma: no-cache` do not change lookup behavior. With it true, `no-cache`/`max-age=0` force validation of a stored entry, and so does `Pragma: no-cache` when the request has no `Cache-Control` field (RFC 9111 §5.4); the validation still goes through coalescing and the limiter. With `Client.HonorRevalidation`, a request `max-age` the entry is older than and a `min-fresh` it cannot meet also send it to validation (v1.1). `max-stale` is not honored: it loosens, and a shared cache may ignore it.
- FR-SRV-9. Unless `NoCacheStatus` is set, every response produced from cache or after forwarding carries a `Cache-Status` member (RFC 9211) named `CacheStatus` (default `"Weir"`) appended to any existing field value, with `hit` or `fwd`, `fwd-status`, `stored`, `collapsed`, `ttl`, and `detail` where applicable. The `key` parameter is never emitted. Negative responses (§5.14) carry `hit; detail=negative` even though RFC 9211 §2 advises against annotating locally generated responses; they are derived from a stored record, and operators need to tell them apart from origin errors.

### 5.7 Coalescing (T6.2, T6.2a)

- FR-COA-1. Concurrent requests that resolve to the same coalescing key share one flight. The coalescing key is the variant key when a vary spec is already stored, otherwise the primary key. A request that creates a flight looks its key up once more before it fetches, on an in-process store (v1.1): the flight it would have joined may have stored its response between this request's lookup and its join, and the entry is then served as a hit, to the creator and to whoever joined meanwhile, instead of being fetched a second time.
- FR-COA-2. The origin fetch of a flight runs on its own goroutine with a context detached from every requester (`context.WithoutCancel` plus `Timeouts.Origin`, or `Timeouts.Background` for background and warm flights). No requester's cancellation cancels the shared fetch.
- FR-COA-3. A flight older than `Coalesce.LeaderMaxAge` (default 10 s) is aged. New requests for that key do not join an aged flight; the first one starts a new flight. At most one new flight per key per `LeaderMaxAge` results.
- FR-COA-4. A follower waits at most `Coalesce.FollowerMaxWait` (default 10 s), bounded by its own context. On timeout it serves a stale entry if §5.8 permits (reason `coalesce-timeout`). Without one it keeps waiting for the flight, which `Limiter.MaxQueueWait` (once for a half-open probe, FR-CB-4, and once for a slot) and `Timeouts.Origin` already bound: fetching for itself would turn one slow fetch into `MaxPerPartition` fetches and shed the other waiters (decided 2026-10-13, v1.1). Only when the flight has still not published `max(Timeouts.Origin, Timeouts.Background) + 2 × Limiter.MaxQueueWait` after the follower joined (an origin that ignores its context) does the follower perform its own fetch through the limiter, and that fetch's storable result is stored. The longer timeout counts because the flight may be a background refresh, which `Timeouts.Background` bounds (v1.3): before, a follower of a refresh slower than `Timeouts.Origin` gave up on it and fetched again.
- FR-COA-5. When a flight's response is not reusable for a follower (not storable, oversized, or its Vary does not match the follower), the follower re-enters lookup once. A 500, 502, 503 or 504 flight response is an error condition, not an unreusable one: every waiter gets it through §7.2, as stale from its own lookup when stale-if-error permits, else the response itself, so followers never refetch from a failing origin (decided 2026-10-01). A follower's copy carries only what a shared cache could store: no `Set-Cookie`, no hop-by-hop or `Connection`-nominated fields, and no body when the response is `private` or `no-store` (v1.3, D-R1, T-8); the creator keeps the full response. On the second pass it may coalesce again only if its coalescing key changed (typically because the first flight stored a vary spec and the follower now resolves to a different variant key), otherwise it fetches independently. Followers never wait on each other serially. A storable flight response is shared even when it needs validation before its next reuse (`no-cache`, `max-age=0`), as Varnish and nginx do: a strict reading of RFC 9111 §4 would have each follower refetch, which ends coalescing for typical `no-cache` HTML (decided 2026-10-01).
- FR-COA-6. A panic in `Origin.Fetch` is recovered, converted to `*OriginError`, and delivered to every waiter. The limiter slot and flight entry are always released.
- FR-COA-7. The flight table is independent of the store. Coalescing keeps working while the store is unavailable.
- FR-COA-8. A request carrying `Authorization` that finds no usable stored entry is not coalesced; it fetches directly. A response fetched with one client's credentials is shared with another request only through the store, and only when FR-STO-5 allowed storing it.
- FR-COA-9. The flight's fetch context carries the values of the creating request's context (adapters may need them, for example Caddy's replacer) but none of its cancellation. Only `Close` cancels it.
- FR-COA-10. Over-size responses are shared (v1.2). When a flight's response is over `Storable.MaxObjectBytes` and is storable by every rule but its size (FR-STO-1 to FR-STO-10, with no purge since its request went out, FR-PRG-7), every request that waited on the flight reads the same origin stream instead of fetching the object again; a follower that selects another variant (FR-KEY-7) fetches for itself, a `HEAD` gets the headers, and a follower gets the header a stored entry would keep (FR-STO-11), so under `StripSetCookie` only the creator gets its `Set-Cookie` (FR-STO-6). Client preconditions and `Range` of a follower are not applied to the shared response, which is a full 200 as for the creator. Requests behind an over-size marker (FR-STO-12) coalesce on an unbuffered flight for the same reason. The readers pull from a ring at most `MaxObjectBytes` bytes long, at most that far apart, so a stream costs no more memory than a buffered fetch did before it found the body over-size; the ring grows with the distance between the slowest and the fastest reader, so a lone reader holds 64 KiB (v1.3: before, every stream allocated `MaxObjectBytes` on its first read). When the faster readers have waited one second in total on a full ring (the waits add up across pauses, so dripping a few bytes at a time does not reset it), every reader in the older half of the ring is moved off (v1.3: before, only the readers at the lowest offset were, so readers stalled at 30 distinct offsets cost the others 30 s): each continues on a range request of its own from its offset, with `If-Range`, when the origin advertised `Accept-Ranges: bytes` and gave a strong `ETag`, and is cut off otherwise (its client's response ends early, as at a stream idle timeout, FR-TMO-2). So one slow or hostile client costs the others about a second per time it is moved off (T-18). The range request runs under the moved-off reader's own request context: it carries that request's values and ends when that client leaves; it never starts after `Close`, and a reader whose range request failed is cut off without a second one (v1.3). The origin body is closed when the last reader closes; a warm or background request that joins the flight takes itself out of the count. Before v1.2 each waiter fetched the object, so `N` clients of a large file cost the origin `N` downloads.
- FR-COA-11. Coalescing across nodes (v1.2, opt-in). When the store implements `store.Locker` (the Valkey store with `CoalesceAcrossNodes`), a flight takes a lock on its key in the store before it fetches. The store keeps the lock while its holder holds it (the Valkey store renews it every second) and lets it lapse 3 s after a holder that dies stops renewing. The engine that gets it fetches and stores as usual and releases it; only its holder can release it (the lock carries a random token). An engine that does not get it polls the store from every 10 ms up to every 200 ms until the release. Then it looks the key up: a fresh response under the variant its own request selects is served to every waiter of its flight as a hit (followers compare their own variant key, FR-KEY-7); a negative entry the holder wrote for a failed fetch (FR-NEG-1) is served to every waiter; anything else (not storable, a marker, an expired lock) leads to a fetch of its own. If the lock is still held when the flight's bound (`Timeouts.Origin + 2 × Limiter.MaxQueueWait`, FR-COA-4) has passed since the flight began, the holder is alive and the origin is hanging, so the flight ends with `ErrOriginTimeout` instead of fetching: a fetch then would run past the bound its followers wait for, and each of them would fetch too (T-19). A lock call that fails, a store that fails while the flight waits, or an open store breaker leads to a fetch of its own (T-9: fail open). Lock calls count failures toward the store breaker but no success resets it, since a lock that is off answers without asking the server (FR-STF-2). A request that forces validation, a fetch behind an over-size marker and a warm fetch do not lock. If a purge applies to the stored response by the time the flight publishes, the waiting engine fetches for itself (FR-PRG-7). N nodes then cost the origin one fetch per key instead of N.

### 5.8 Stale serving and errors (T6.6)

- FR-STL-1. Stale-while-revalidate: a stale entry whose staleness is within its SWR window is served immediately and a background refresh is started (if none is in flight for the key), except for a request that carries `Authorization` or a `no-store` directive, which may not start the refresh for the reasons in FR-FRS-6. Since v1.3 a request with `Authorization` validates in the foreground (decision D-R2, RFC 5861 §3: stale is served only while a revalidation runs), and gets the stale entry when that validation fails while the entry is inside its SWR window; before, it was served the stale entry with no refresh at all, so traffic that always carried `Authorization` kept an entry stale for its whole window. These requests never coalesce (FR-COA-6), so an all-authenticated site sends one validation per request in the window, bounded by the limiter. A request `no-store` is still served the stale entry with no refresh: any client can send it, and a foreground fetch for it would let any client bypass the cache. With `only-if-cached` either is served the stale entry. While the circuit breaker refuses the entry's partition (FR-CB-2), a hit starts no refresh and the drop is counted (`EvRefreshDropped`, reason `circuit-open`); the first stale hit after the open period starts one (v1.3: before, every stale hit started a goroutine and a limiter wait that the breaker then refused). SWR is permitted by the response's `stale-while-revalidate`, or by `Freshness.DefaultStaleWhileRevalidate` when the response has none of `stale-while-revalidate`, `must-revalidate`, `proxy-revalidate`, `no-cache`, `s-maxage`.
- FR-STL-2. Stale-if-error: on an error condition, a stale entry whose staleness is within its SIE window is served. Error conditions are: origin-health failure, status 500, breaker open, shed, and follower coalesce timeout. SIE is permitted by the response's `stale-if-error`, or by `Freshness.DefaultStaleIfError` when the response has none of `stale-if-error`, `must-revalidate`, `proxy-revalidate`, `no-cache`, `s-maxage`. Each default is decided on its own: an origin `stale-while-revalidate` does not suppress `DefaultStaleIfError`, and the reverse.
- FR-STL-3. Stale serving is forbidden for entries with `must-revalidate`, `proxy-revalidate`, or unqualified `no-cache`, for entries whose freshness is unusable (FR-FRS-2; since v1.3, RFC 9111 §4.2.1), and for a request whose `no-cache` is honored (FR-SRV-8; since v1.3, RFC 9111 §5.2.1.4). `s-maxage` without an explicit stale directive also forbids it. An explicit origin `stale-while-revalidate` or `stale-if-error` is honored alongside `s-maxage`: the origin named a stale window for this response, which is more specific than the `proxy-revalidate` semantics `s-maxage` carries by implication (RFC 9111 §5.2.2.10), and `s-maxage=N, stale-while-revalidate=M` is the common way origins ask shared caches for exactly that. An explicit `proxy-revalidate` is the origin forbidding it, so it wins.
- FR-STL-4. A `must-revalidate` or `proxy-revalidate` entry whose validation cannot complete (origin-health failure, shed, or breaker open) yields `ErrMustRevalidate` (504), per RFC 9111 §5.2.2.2. When the origin itself answered with a 5xx response, that response is passed through instead.
- FR-STL-5. Entries invalidated by an unsafe method (§5.12) are never served stale.
- FR-STL-6. Background refreshes are only ever triggered by an incoming request or by `Warm` (RFC 5861 §5).

### 5.9 Bypass

- FR-BYP-1. `Bypass` rules (`Bypass.Cookies []string`: presence of any named cookie; `Bypass.Headers []string`: presence of any named header) mark a `GET`/`HEAD` request as bypassed. A cookie name matches wherever it stands in a `Cookie` line as a whole token, in any letter case: before `=` with or without whitespace, without `=`, after a comma, in quotes, or as a value. Percent-encoded bytes in the token are decoded before the comparison (`sess%69on` matches `session`), since some origins decode cookie names. Decoded bytes that are not token characters, and `+` (a space to a form decoder), are skipped before and after the name, so `%20session` and `+session` match too: origins that decode names also trim them. Inside a token they end the match, so an encoded value that only mentions the name (`q=cheap+session+tickets`, URL-encoded JSON) does not bypass; one such persistent cookie would otherwise switch the cache off for its visitor. A configured name that itself contains `%` or `+` matches its own spelling. The match is as wide as the most lenient origin parser on purpose: under `ForwardAll` the origin reads the lines as sent, so a missed session cookie would store the sender's personalized response for everyone (T-8), while a false match costs one uncached response. A name that is part of a longer token (`session2`, `my-session`) does not match. Bypassed requests are forwarded per FR-FWD-3, never stored, never coalesced, never served from cache, and still go through the limiter and breaker. `Cache-Status` reports `fwd=bypass`. A bypassed request with `only-if-cached` gets `ErrOnlyIfCached` and contacts nothing (FR-SRV-6: the client forbids the origin, and bypass forbids the cache).

### 5.10 Origin concurrency limiter (T6.3, T6.4, T6.5, T6.8)

- FR-LIM-1. Every origin fetch, including unsafe methods, bypass, background refresh and `Warm`, holds a limiter slot from before the request is sent until the response body is fully buffered. Streamed responses (pass-through and bodies over `MaxObjectBytes`) release the slot when response headers arrive, so a slow-reading client cannot pin origin slots; the stream itself stays bounded by `Timeouts.Origin`. At most `Limiter.MaxConcurrent` (default 64) fetches hold slots at once.
- FR-LIM-2. Foreground fetches that cannot start immediately queue, FIFO within a partition and round-robin across partitions (v1.3): a freed slot goes to the waiting partition that holds the fewest slots, ties in turn, so a path with one waiter is served within two releases however many waiters a flooded path holds (`TestLimiterFourFloodsLeaveRoom`). The queue holds at most `Limiter.MaxQueue` (default 8192) waiters, and its last quarter is open only to partitions with fewer than `MaxPerPartition` waiters (v1.3; four flooded paths at their queue share filled it whole, and every other path was shed at once); each waits at most `Limiter.MaxQueueWait` (default 5 s) or its context. A full queue or an expired wait is a shed. The wait is what bounds a client's latency; the count only bounds memory, so it is sized to hold what 64 slots drain in the wait from an origin that answers in 40 ms or more (v1.1: with 1024 places and 2 s, 5 000 keys that expired together shed 3 850 requests an origin answering in 20 ms would have served in 1.6 s). `MaxQueueWait` may exceed `Coalesce.LeaderMaxAge` and `FollowerMaxWait`: a patient queue is the right setting for a cold start over many distinct keys, which never coalesce. The cost is on one hot key under saturation, which then gets one more queued flight per `LeaderMaxAge` it waits, each counted against the queue and the partition cap.
- FR-LIM-3. At most `Limiter.MaxPerPartition` (default 16) fetches for one partition are in flight at once, with one exception: a foreground fetch, or a refresh that stale serving owes (FR-LIM-4), may start past the cap while more than `ReserveForeground + Limiter.PartitionHeadroom` slots (default `MaxPerPartition`) are free, so at the defaults such fetches start only while fewer than 32 of the 64 slots are in use, and a foreground or a background fetch for any other partition still starts at once. A slot taken past the cap is not counted against the cap. In v1.1 only a fetch for a URL under a hit-for-miss marker (FR-STO-12) could do this, and the requests of a cache-busting flood, distinct keys with no marker, were held to the cap. Since v1.2 every client's fetch can (decision D-H29): the cap cannot tell a flood from a search page with many honest queries, and in the second comparison round it refused 8,520 of 10,000 clients of one path while the origin had most of its capacity free. What a flood must not do is take slots another path needs, and the headroom is what guarantees that: one path can hold 32 of the 64 slots while the others are idle, and is back at 16 once they are not (T-11). The cap stays strict for a partition the miss-rate detector throttles (FR-MR-3), for early refreshes, range fills and warm fetches. `PartitionHeadroom` of `MaxConcurrent` or more makes the cap strict for every fetch. A request over its partition cap queues like any other, and its partition is skipped until it has room. At most max(`MaxPerPartition`, `MaxQueue`/4) waiters of one partition (2048 by default) are queued at once; a request past that is shed as a full queue, so a flood on one path cannot take more than a quarter of the queue places every other path shares (T-11). The quarter, not `MaxPerPartition`, keeps a legitimate cold start on one path with many query strings queueing: with 16 it served 32 of 2 000 such requests in a 2 s queue wait, against 656 with no cap.
- FR-LIM-4. Fetches no client waits for start only if in-flight fetches are below `MaxConcurrent − ReserveForeground`, where `ReserveForeground` defaults to 25% of `MaxConcurrent`. An early refresh (FR-FRS-6) or a range fill that finds no such slot is dropped and counted: nothing is owed for an entry that is still fresh. A refresh that a stale-while-revalidate hit starts (FR-STL-1) is owed, and since v1.2 it waits for a slot (decision D-H30): in a backlog of at most `Limiter.MaxQueue` refreshes, at most max(`MaxPerPartition`, `MaxQueue`/4) of one partition, apart from the queue clients wait in and granted only after every waiting client that can run. One refresh waits per key, it holds no flight while it waits (a request that needs the origin for that key fetches through the foreground reserve and is not parked behind it), it gives up after one minute or when `Close` begins (`Close` waits for fetches that have started, not for the backlog), and when it gets its slot it looks the entry up again and sends nothing if it is fresh. Past the backlog's bounds a refresh is dropped and counted as before. Before v1.2 every refresh past the free slots was dropped, and the entry stayed stale until a later request for it found a slot: after a soft purge of 1,000 URLs, 904 still served the purged content 4 s later.
- FR-LIM-5. On shed, Weir serves stale per FR-STL-2 (reason `shed`) or returns `ErrShed` with a `RetryAfter` hint of `MaxQueueWait`. The `Retry-After` of a shed request is `MaxQueueWait` plus a whole number of seconds from 0 to half of `MaxQueueWait`, drawn from `Config.Rand` (v1.1; a constant sent every client shed in one burst back in the same second). At the defaults it is 5 to 8 seconds.
- FR-LIM-6. Limiter state is bounded: memory is O(`MaxConcurrent` + `MaxQueue`) regardless of the number of distinct partitions seen.

### 5.11 Circuit breaker (T6.6)

- FR-CB-1. One breaker per `Engine`, which fronts one upstream: an `Engine` serving two independent backends opens its breaker for both when one fails, so each backend gets its own `Engine` (the `Engine` doc says so; `Serve` takes the `Origin` per call because an adapter's origin can be per request, not to share an `Engine` between backends). It counts outcomes of all origin fetches over a rolling window of `Breaker.Window` (default 10 s, 10 buckets). A fetch that failed because of the client's request body is not an outcome (v1.1): a body read that returned an error while the fetch was live fails the request with `ErrRequestBody`, and a body read still blocked when `Timeouts.Origin` fired fails it with `ErrRequestBodyTimeout`. An origin that is slow to read the body, or slow to answer after it, leaves no read blocked and counts as before.
- FR-CB-2. The breaker opens when the window holds at least `Breaker.MinRequests` (default 20) outcomes and the fraction of origin-health failures is at least `Breaker.FailureRatio` (default 0.5), and the failures come from at least `Breaker.MinPartitions` (default 2) distinct partitions. When no fetch in the window succeeded it opens anyway, but if fewer than `MinPartitions` partitions failed it opens for those partitions only (v1.3): requests for other partitions are still sent as ordinary fetches, the first of them to succeed closes the breaker, and one more failing partition opens it for all. One failing path, however many query strings it is asked with, therefore cannot open the breaker for every other path, and an origin that answers nothing still opens it from one URL (v1.1; before v1.3 that one URL opened it for every path; `MinPartitions` 1 is the rule before it, and the right setting for an origin whose traffic is one path, where a total failure is one failing path and any success elsewhere, a 404 included, keeps the breaker shut). The set of failing partitions is bounded: at most 8 per bucket, and a bucket that saw more counts as enough. Status 500 and 4xx never count as failures. `Breaker.CountStatus500` makes 500 count.
- FR-CB-3. Open lasts `Breaker.OpenFor` (default 1 s; 5 s before v1.2) with ±20% jitter. Each consecutive reopen doubles the duration up to `Breaker.MaxOpenFor`, which defaults to `OpenFor` (60 s before v1.2), so at the defaults there is no doubling and the breaker probes about once a second for as long as the origin is down (decisions D-H31, D-H32); closing resets it. The doubling delayed nothing but the discovery that the origin was back: a probe is one request, the doubling never applied to an origin that flaps (a probe that succeeds resets it), and in the second comparison round clients failed for up to 14.8 s against a healthy origin. A half-open period whose probes never end is given up after the longer of one minute and `Timeouts.Origin + Limiter.MaxQueueWait`, whatever `MaxOpenFor` is, so a probe can time out and be recorded first. `New` rejects a `MaxOpenFor` below `OpenFor`, which would make a reopen shorter than the first open.
- FR-CB-4. After the open period, up to `Breaker.HalfOpenProbes` (default 1) concurrent foreground fetches are admitted as probes. Each probe that succeeds doubles the number admitted at a time, and the breaker closes when that number reaches `Limiter.MaxConcurrent` (six successes at the defaults), or when a half-open period ends with a success and no failure, which is how it closes on a site too quiet to fill the ramp (v1.2, decision D-H31; before it, one success closed the breaker and released every waiting client at once). One failure reopens it, except that once a probe of the period has succeeded, a failure reopens it only when probes of `MinPartitions` distinct partitions have failed in that period (v1.3; one failing path no longer undoes a ramp the rest of the site is completing). A request with a body does not take the probe while another request could: during the first second of a half-open period (half of `OpenFor` when that is less), or while a probe is in flight, it gets `ErrCircuitOpen`, because a client that stalls its upload makes the fetch say nothing about the origin and would otherwise hold the probe (v1.3, T-39). After that second with no probe taken it may take it, so an origin that only receives uploads still recovers; once a probe of the period has succeeded, such a request runs as an ordinary fetch outside the probe count. Only a client's fetch may be the first probe of a period; once it has succeeded, the refreshes that stale serving owes may take probes of the ramp too. A partition whose probe failed is not admitted as a probe during the first second of a later half-open period (half of `OpenFor` when that is less, so 0.5 s at the default; a site whose every request is for one failing path therefore probes about every 1.5 s), until the breaker closes, so one failing path cannot take every probe (v1.1, off with `MinPartitions` 1); at most 8 such partitions are remembered. A foreground request refused because every probe is in flight waits for a probe to end, for at most `Limiter.MaxQueueWait`, and then asks again (v1.1): it is served when the probe succeeded and gets `ErrCircuitOpen` when it failed. At most max(1, `Limiter.MaxQueue`/4) requests wait at once, and one past that is refused immediately. Without the wait, 199 of 200 clients that arrived with the probe failed against an origin that had recovered. A request with a stale response to serve (FR-STL-2) does not wait, and neither does one refused by an open breaker or by the yield rule above.
- FR-CB-5. While open, no fetch reaches the origin. Foreground requests get stale per FR-STL-2 (reason `circuit-open`) or `ErrCircuitOpen`. Background refreshes are dropped. Unsafe methods get `ErrCircuitOpen`.
- FR-CB-6. Every state transition emits an event and a log line.

### 5.12 Invalidation (RFC 9111 §4.4, RFC 9875)

- FR-INV-1. A 2xx or 3xx response to an unsafe or unknown method invalidates the target URI, and the URIs in `Location` and `Content-Location` when they are same-origin (same scheme, host and port) as the target. A URI is scheme, normalized host, path and rewritten query; invalidating it reaches every stored variant and every keyed-header or keyed-cookie partition of that URI. On a store in this process that counts fetches in progress (`store.FetchTracker`, which the memory store implements), with no keyed header, no keyed cookie and no experiment, the primary key leads to every servable response of a URI: a variant is served only while the vary spec at the primary key lists it (FR-KEY-7), and the store counts each fetch that may store, for every engine that shares it, from before the request is sent until what it stored is in the store. There an invalidation whose URI has neither a record at its primary key nor a counted fetch writes no epoch (v1.1): it could change nothing, and before v1.1 such writes loaded the epoch sketch that all entries share, so 500 000 unsafe requests to uncached URIs sent about half of all other entries back to the origin (T-29). A store error on that check, any keyed input, a store without the capability and every remote store write the epoch as before. Engines that share one store are assumed to share their key settings. An epoch write that fails is not dropped (v1.3, D-R3): the engine applies it to its own lookups at once and retries it, at most once a second, until the store takes it; at most 1 024 are kept for the store, and past that a later one only sets a floor, of the same mode, on this engine's own lookups (every entry it holds from before that time is treated as soft-purged or invalidated once), never written to the store, so other nodes miss those invalidations (T-29, T-53).
- FR-INV-2. Unless `CacheGroups.Ignore` is set, a 2xx/3xx response to an unsafe method carrying `Cache-Group-Invalidation` soft-purges every stored response sharing a listed group on the same origin (RFC 9875 makes grouped invalidation a MAY; Weir applies it in the soft form so that one request cannot force blocking revalidation of a whole group, T-28). Responses to safe methods have their `Cache-Group-Invalidation` ignored. Grouped invalidation does not cascade.
- FR-INV-3. Target-URI, `Location` and `Content-Location` invalidation (FR-INV-1) marks entries invalid (validation required, never served stale). No invalidation deletes synchronously or iterates the store.

### 5.13 Purge (T6.12, T6.13)

- FR-PRG-1. `Purge` accepts any combination of `All`, `URLs` (absolute URLs, validated and rewritten exactly like requests) and `Groups`, and a `Mode` of `PurgeSoft` (default) or `PurgeHard`. `Groups` requires `Origin` (`scheme://host[:port]`) because RFC 9875 groups are scoped to an origin. Any invalid input rejects the whole call before any epoch is written. A URL without a query also purges every spelling and query of its path (v1.3, D-R10: dot-segments, duplicate and trailing slashes, `;` parameters and escapes of unreserved bytes are folded); a URL with a query purges that URI only.
- FR-PRG-2. Soft purge makes matching entries stale as of the purge time: an entry's expiry becomes the earlier of its original expiry and the purge time. Its SWR and SIE windows are measured from that expiry, and it is revalidated with conditional requests. The purge applies from the next lookup. A store may time it up to 1 s late ([05 E-7](05-storage-interface-spec.md)); the entry is stale at once all the same, and only the windows run up to 1 s long.
- FR-PRG-3. Hard purge makes matching entries unusable: treated as a miss, no stale serving, no conditional revalidation.
- FR-PRG-4. Purge cost is O(number of tags given), independent of how many entries match. Entries are evaluated lazily at lookup (epoch model, [05-storage-interface-spec.md §4](05-storage-interface-spec.md)).
- FR-PRG-5. `All` purges by bumping the global epoch. This is the generation mechanism for T6.13.
- FR-PRG-6. Group names are opaque strings compared byte-for-byte, scoped to origin (scheme, host, port) per RFC 9875.
- FR-PRG-7. An epoch applies to an entry when the entry's request time (the moment the request that produced it was sent) is not after the epoch. A fetch that started before a purge and finished after it therefore does not survive the purge. A stale fallback (stale-if-error, coalescing timeout, shed or open breaker) reads the entry's epoch again before serving it, so a purge that lands while the request's fetch is in flight reaches that request too (v1.3, D-R5).

### 5.14 Negative caching (T6.10)

- FR-NEG-1. When a foreground fetch ends in an origin-health failure and no stored response exists for the coalescing key (servable or not; a negative entry must never overwrite a response that could later be revalidated), Weir records a negative entry under the coalescing key for `Negative.TTL` (default 2 s). Disabled by `Negative.Disable`. A 502, 503 or 504 whose `Cache-Control` has `no-store` or `private` writes no negative entry (v1.1): the origin said the answer is for the client that got it, for example a 503 that throttles one caller.
- FR-NEG-2. A negative entry holds only a status (502, 503 or 504) and an optional `Retry-After`. It never holds the origin's body or headers, so it never stores anything the origin marked `no-store`.
- FR-NEG-3. Requests that find a live negative entry and no servable stale entry get a synthesized response with that status, `Cache-Status: Weir; hit; ttl=<seconds until the negative entry expires>; detail=negative`, and no origin contact.
- FR-NEG-4. Negative entries are never created for 500, 4xx, bypassed requests, range requests, unsafe methods, requests that carried `Authorization` or a `no-store` directive, or requests whose forward carried input the key does not cover (a `Forward.Allow` field, an unkeyed `Cache-Control` or `Pragma` field as in FR-STO-12, or `ForwardAll`) (T-17, T-31). Background refresh and warm fetches never create them (FR-NEG-1 says foreground).

### 5.15 Miss-rate signal (T6.8)

- FR-MR-1. Weir tracks requests and misses per partition in a Space-Saving summary of `MissRate.TopK` (default 64) counters per `MissRate.Window` (default 10 s). Memory is O(TopK). The summary is exact enough for heavy hitters only: a partition with less than 1/`TopK` of a window's requests may go untracked (ADR-9). A request is counted when it is cacheable (GET or HEAD, outside bypass rules and `ModeBypass`) and its outcome is known. It is a miss when it started an origin fetch of its own and was not answered from the store. That includes a fetch that was shed or failed, and requests whose responses are never stored (a hit-for-miss marker, `Authorization`, request `no-store`, a `Range` pass-through). A request answered from the store (fresh, stale or a negative entry) or by another request's fetch (a coalesced follower, whatever that fetch returned) is counted and is not a miss. A request refused by `only-if-cached` or by the open circuit breaker is not counted. The ratio is a signal, not a defense: a flood that mixes in one hit for every nine misses stays under the default `MinRatio`, and `Limiter.MaxPerPartition` is what bounds it (FR-LIM-3). A partition takes a counter at its first miss in a window, and its requests are counted from then on (v1.1): a request answered from the store for a partition without a counter is not recorded, so hits never replace a counter and take only a shared lock. The ratio a partition shows is therefore over its requests since its first miss, which is never lower than its true ratio.
- FR-MR-2. At the end of each window, a partition with at least `MissRate.MinMisses` (default 500) misses and a miss ratio of at least `MissRate.MinRatio` (default 0.9) raises a `miss_rate_anomaly` event and a warning log with the partition string truncated to 256 bytes.
- FR-MR-3. With `MissRate.Throttle` true (default false), an anomalous partition's limiter cap is set to 1 for the following window: from the window's report until the next window's report replaces it, and for at most two windows after the anomalous window's end when no report comes. A report that arrives a window or more after its window ended, because traffic stopped, sets no cap. Requests shed under the cap count as misses (FR-MR-1), so the cap holds for as long as the partition stays over both thresholds, flood or not. The cap counts the fetches under `MaxPerPartition`; fetches the partition already runs past it (FR-LIM-3) finish and are not replaced while the cap is in force, so for the length of those fetches the partition holds them plus the one.

### 5.16 Warm start (T6.4)

- FR-WRM-1. `Warm` runs each request through the lookup and fetch path at background priority with `Warm.Concurrency` concurrent fetches (default 4, lowered to `MaxConcurrent − ReserveForeground` when that is smaller). Unlike background refresh, warm fetches wait for a slot (they do not drop), but they never use the foreground reserve, and a warm fetch waiting for a slot holds no flight that foreground requests would join. Requests Weir never stores (unsafe methods, `Range`, `only-if-cached`, requests a bypass rule matches) are not sent and count as not stored.
- FR-WRM-2. `Warm` skips requests that already have a fresh entry, checked again once a slot is granted, and requests whose key another request's fetch stores; when such a fetch is abandoned by its own warm caller, `Warm` fetches the key itself. It returns counts of fetched, skipped, not-stored and failed requests.

### 5.17 Storage failure (T6.5)

- FR-STF-1. Every call to a remote store (`Info().Remote` true) is bounded by `Timeouts.Store` (default 50 ms). A timeout counts as `ErrUnavailable`. In-process stores are called with the request context only, so the hit path does not allocate a timer.
- FR-STF-2. A store breaker opens when `ErrUnavailable` results outweigh successes: each failure adds 2 to a score and each success takes 1 away, and the breaker opens at 10, so after 5 failures in a row or when the store fails more than a third of its calls for long enough (v1.3; before, 5 consecutive failures, so a store failing 60 % of calls never opened it). It stays open for 1 s (doubling to 30 s). While it is open, Weir skips store calls and treats lookups as misses. When an open period ends one call probes the store and the others are still refused until it answers or `Timeouts.Store` passes; a failed probe reopens it, a success closes it (v1.3). Epoch writes made by `Purge` return their error to the operator and do not count toward the 5: a store's refusal of a hard purge at its cap (05 E-6) is not an outage.
- FR-STF-3. Store unavailability never bypasses coalescing, the limiter or the origin breaker.
- FR-STF-4. `ErrNotFound` is a normal miss and never counts toward the store breaker.
- FR-STF-5. Local tier (v1.2, opt-in; the Valkey store's `LocalTier`). The store keeps copies of the records this node reads or writes in an in-process memory store (`MaxBytes`, default 64 MiB; retention clamped by the store's `MaxRetention`, E-11), and reuses the answer to each purge check for `EpochTTL` (default 1 s, at most a minute), so a hit costs no round trip. Writes, deletes and vary-spec swaps of this node update or drop the copy, and a record the server declined leaves none; a read that raced a write of this node does not put the older copy back. An epoch this node writes drops every cached answer at once; an epoch another node writes reaches this node's copies within `EpochTTL`. A node that waits for another's fetch of a key (FR-COA-11) drops its own copy of it, so it reads what the other stored. A copy of a record that another node replaced is otherwise served until its own expiry, as it was fresh when stored.

### 5.18 Observability (seed §7.5)

- FR-OBS-1. `Config.Observer`, if set, receives one `Event` per request outcome and one per notable internal event (fetch start and end, coalesce join, shed, stale served, breaker transition, store error, key rejection, not stored, vary overflow, eviction batch, purge, miss-rate anomaly). The full catalog is in [04-lld.md §9](04-lld.md).
- FR-OBS-2. Observers are called synchronously, from many goroutines at once (request goroutines and flight goroutines), and MUST be safe for concurrent use and MUST NOT block. Weir does not recover observer panics.
- FR-OBS-3. `Config.Logger` (`*slog.Logger`, default discard) receives state transitions and warnings only, never one line per request.
- FR-OBS-4. Prometheus and OpenTelemetry exporters are separate modules that implement `Observer`. Status: the Prometheus module (`observe/prom`) exists; the OpenTelemetry module does not, and no release has shipped one. Until it does, an OpenTelemetry user writes an `Observer` or scrapes the Prometheus metrics.

### 5.19 Lifecycle

- FR-LCY-1. `New` MUST reject invalid configuration: negative sizes, `Storable.MaxObjectBytes` larger than the store can admit (checked when the store implements `MaxObjectBytes() int64`, as the memory store does), `LeaderMaxAge` or `FollowerMaxWait` above `Timeouts.Origin`, `Jitter` outside [0, 0.5], `FailureRatio` outside (0, 1], `Limiter.ReserveForeground` at or above `Limiter.MaxConcurrent` (no slot would be left for background refresh or `Warm`), `Warm.Concurrency` above `MaxConcurrent − ReserveForeground`, a `Storable.Statuses` list containing 206, 304, 500, 502, 503 or 504 (those statuses have dedicated handling and are never stored as entries), or a `Key.Headers` or `Forward.Allow` entry that could never take effect: a name the cacheable fetch never carries (hop-by-hop fields, `Host`, the client preconditions and `Range`, the body fields `Content-Length`, `Expect` and `Trailer`, and `Cookie`, which goes only as the `Key.Cookies` pairs), or a `Forward.Allow` name that `Key.Headers` already lists. Rejecting beats ignoring: the operator learns the list is wrong.
- FR-LCY-2. After `Close` returns without an error, no goroutine started by the engine is running. `Close` waits for them until its context ends, cancels the rest, and waits 5 s more. An `Origin` that honors its context has returned by then. One that does not would hold `Close` forever, so `Close` then returns the context's error joined with one that says goroutines are still running, and they end when that `Origin` returns (v1.1; before it `Close` did not return). `Close` does not wait for `Serve` calls in progress: they run on their callers' goroutines, and the adapter drains them first (`http.Server.Shutdown`). A call still waiting on a flight when `Close` cancels it gets its stale entry or `ErrClosed`; a new call gets `ErrClosed`.
- FR-LCY-3. The engine is safe for concurrent use by any number of goroutines.

## 6. Configuration

All fields are optional. The zero value of `Config` is valid and yields the defaults below.

| Field | Default | Notes |
|---|---|---|
| `Store` | memory store, 16 shards (halved, down to 1, while a shard's small queue could not hold `Storable.MaxObjectBytes`, so the zero Config stays valid under a small `GOMEMLIMIT`), size (D35): 40% of `GOMEMLIMIT` clamped to [16 MiB, 8 GiB], or 256 MiB with a warning when `GOMEMLIMIT` is unset | engine closes it on `Close` only if it created it |
| `Key.QueryDrop`, `Key.QueryKeep` | empty | patterns, trailing `*` allowed |
| `Key.QuerySort` | false | |
| `Key.NormalizePath` | false | |
| `Key.Headers`, `Key.Cookies` | empty | deny by default. `Key.Headers` may name `Accept-Encoding` (the key then holds the bucket, §5.2.3); names that are never forwarded are rejected (FR-LCY-1) |
| `Key.Vary` | `VaryAuto` | or `VaryStrict` |
| `Key.VaryAllow` | empty | required for sensitive Vary names |
| `Key.MaxVaryHeaders` / `Key.MaxVariants` | 8 / 8 | |
| `Key.AcceptEncoding` | `["gzip"]` | set to what the origin produces, e.g. `["br","gzip"]` |
| `Forward.Mode` | `ForwardStrict` | `ForwardAll` logs a warning |
| `Forward.Allow` | empty | operator additions, on top of the trace defaults. `New` rejects an entry that names a `Key.Headers` field (it already goes, in its keyed form) or a field that is never forwarded (FR-LCY-1) |
| `Forward.NoTraceHeaders` | false | D29: true stops forwarding `traceparent`, `tracestate`, `X-Request-Id` (a boolean, because nil-versus-empty slices do not survive JSON or Caddyfile round trips) |
| `Bypass.Cookies`, `Bypass.Headers` | empty | |
| `Storable.Statuses` | 200, 203, 204, 300, 301, 302, 307, 308, 404, 405, 410, 414, 501 | 302/307 need explicit freshness (D39) |
| `Storable.MaxObjectBytes` | 1 MiB | body plus headers |
| `Storable.StripSetCookie` | false | |
| `Freshness.Jitter` | 0.10 | range [0, 0.5] |
| `Freshness.JitterMinLifetime` | 10 s | |
| `Freshness.NoJitter`, `NoEarlyRefresh` | false | |
| `Freshness.EarlyRefreshBeta` | 1.0 | |
| `Freshness.HeuristicFraction` / `HeuristicMax` | 0.1 / 1 h | |
| `Freshness.NoHeuristic` | false | v1.2; true makes the heuristic lifetime zero (FR-FRS-3) |
| `Freshness.DefaultTTL` | 0 | |
| `Freshness.DefaultStaleWhileRevalidate` / `DefaultStaleIfError` | 0 / 0 | decision D6 |
| `Freshness.Keep` | 5 min | extra retention after the last stale window, only for entries with a validator, so an expired entry can still be revalidated with a cheap 304 instead of refetched (the memory store evicts it earlier under pressure) |
| `Coalesce.LeaderMaxAge` / `FollowerMaxWait` | 10 s / 10 s | a default is lowered to `Timeouts.Origin` when that is shorter; an explicit value above it is rejected (FR-LCY-1) |
| `Coalesce.HitForMissTTL` | 30 s | |
| `Limiter.MaxConcurrent` / `MaxQueue` / `MaxQueueWait` | 64 / 8192 / 5 s | v1.0: 1024 and 2 s |
| `Limiter.PartitionHeadroom` | `MaxPerPartition` | FR-LIM-3; `MaxConcurrent` or more: strict cap |
| `Limiter.AdaptiveMax` | 0 (off) | FR-LIM-8; above `MaxConcurrent`: the ceiling of an adaptive limit |
| `Limiter.MaxPerPartition` | 16 | |
| `Limiter.ReserveForeground` | 25% of `MaxConcurrent` | at least 1 from 2 slots; an explicit value at or above `MaxConcurrent` is rejected (FR-LCY-1) |
| `Breaker.Window` / `MinRequests` / `FailureRatio` | 10 s / 20 / 0.5 | |
| `Breaker.OpenFor` / `MaxOpenFor` / `HalfOpenProbes` | 1 s / `OpenFor` / 1 | a `MaxOpenFor` above `OpenFor` doubles the open period per failed probe, as v1.1 did by default (5 s to 60 s) |
| `Breaker.CountStatus500` | false | |
| `Breaker.MinPartitions` | 2 | 1 turns the rule off (FR-CB-2) |
| `Breaker.Disable` | false | |
| `Negative.TTL` | 2 s | `Negative.Disable` turns it off |
| `MissRate.Window` / `TopK` / `MinMisses` / `MinRatio` | 10 s / 64 / 500 / 0.9 | `MinRatio` above 1 is rejected: no partition could reach it |
| `MissRate.Throttle` | false | |
| `MissRate.Disable` | false | |
| `CacheGroups.Ignore` | false | RFC 9875 honored by default. Set, it switches off `Cache-Group-Invalidation` (FR-INV-2); `Cache-Groups` is still read (FR-STO-10) |
| `Client.HonorRevalidation` | false | decision D5 |
| `Timeouts.Origin` / `Background` / `Store` | 30 s / 30 s / 50 ms | |
| `Warm.Concurrency` | 4 | a default is lowered to `MaxConcurrent − ReserveForeground` when that is smaller; an explicit value above it is rejected (FR-LCY-1) |
| `Limiter.MaxPerHost` | 0 (off) | per-host fairness (FR-FAIR-1); the Caddy adapter sets 25% for multi-host sites |
| `Limiter.MaxPerClient` | 0 (off) | FR-FAIR-4; needs `Request.Client` from a trusted source |
| `Limiter.MaxUpload` | 25% of `MaxConcurrent` | separate pool for requests with a body (D25) |
| `Timeouts.StreamIdle` | 60 s | D26 |
| `Bypass.ReportStrippedCookies` | 5 min | D31; a negative value disables |
| `Experiments.Cookie`, `Experiments.Header` | `weir_v`, `Weir-Variant` | The header name has no underscore and is not a reserved name (docs/10 §3, T-35) |
| `Experiments.MaxActive` | 4 | at most 8 |
| `Experiments.SigningKeys` | none | required when experiments are configured: 1 to 4 keys of 32 to 256 bytes, the first signs and all verify |
| `Limits.*` | see FR-VAL-1, FR-VAL-3, FR-STO-10 | |
| `CacheStatus` | `"Weir"` | member name |
| `NoCacheStatus` | false | true omits the header |
| `Observer` | nil | |
| `Logger` | discard handler | |
| `Rand` | `rand.Float64` from `math/rand/v2` | test hook; values outside [0, 1) are clamped (v1.2); must be safe for concurrent use |

## 7. Decision tables

### 7.1 Lookup outcome

Evaluated in order after validation, bypass check, and store lookup.

| Condition | Action | Cache-Status |
|---|---|---|
| unsafe or unknown method | forward (FR-FWD-3), invalidate on 2xx/3xx | `fwd=method` |
| bypass rule matches | forward, do not store | `fwd=bypass` |
| request has `Range` and no fresh or SWR-servable entry | forward with Range, do not store | `fwd=uri-miss`, `fwd=vary-miss` or `fwd=stale` |
| no stored response; negative entry live | synthesized error | `hit; detail=negative` |
| no entry, hit-for-miss marker | fetch without coalescing | `fwd=uri-miss; detail=hit-for-miss` |
| no entry (or vary miss) | coalesced fetch | `fwd=uri-miss` / `fwd=vary-miss` |
| fresh, no `no-cache` | serve; maybe early refresh | `hit; ttl=N` |
| fresh with `no-cache`, or stale outside SWR, or soft-purged outside SWR, or invalidated | coalesced validation | `fwd=stale; fwd-status=304` on success |
| stale within SWR | serve stale, background refresh | `hit; ttl=-N; detail=stale-while-revalidate` |

### 7.2 On fetch failure

| Failure | Stale within SIE and permitted | Otherwise |
|---|---|---|
| transport error | serve stale | `ErrOrigin` (502), negative entry |
| origin timeout | serve stale | `ErrOriginTimeout` (504), negative entry |
| 502/503/504 response | serve stale | pass the origin response through, negative entry |
| 500 response | serve stale | pass the response through, no negative entry |
| shed | serve stale | `ErrShed` (503) |
| breaker open | serve stale | `ErrCircuitOpen` (503) |
| follower wait expired | serve stale | keep waiting for the flight; fetch independently once it has outlived `max(Timeouts.Origin, Timeouts.Background) + 2 × Limiter.MaxQueueWait` (FR-COA-4) |
| any of the above on a `must-revalidate` or `proxy-revalidate` entry | not permitted | `ErrMustRevalidate` (504), except a 500/502/503/504 response is passed through |

"Negative entry" in this table means: written only by a foreground fetch, when no stored response exists for the key and none of the FR-NEG-4 exclusions apply (`Authorization`, request `no-store`, unkeyed forwarded input) (FR-NEG-1, FR-NEG-4).

## 8. RFC conformance summary

| Reference | Requirement | Weir |
|---|---|---|
| 9111 §3 | storage conditions | FR-STO-1..10, stricter status set by default |
| 9111 §3.1 | stored header exclusions | FR-STO-11 |
| 9111 §3.3–3.4 | incomplete and partial responses | never stored |
| 9111 §3.5 | Authorization | FR-STO-5 |
| 9111 §4 | Age on reuse; unsafe methods written through; collapsed requests | FR-FRS-7, FR-FWD-3, FR-COA-5 |
| 9111 §4.1 | Vary matching, `Vary: *` | FR-KEY-7..11 |
| 9111 §4.2.1–4.2.3 | lifetime, heuristic, age | FR-FRS-1..4 |
| 9111 §4.2.4 | stale serving only when permitted | FR-STL-1..5, D6 |
| 9111 §4.3 | validation and freshening | FR-SRV-2, FR-SRV-3 |
| 9111 §4.3.5 | freshening with HEAD | not implemented (HEAD misses are fetched as GET) |
| 9111 §4.4 | invalidation | FR-INV-1, FR-INV-3 |
| 9111 §5.2.1 | request directives (advisory) | `no-store` and `only-if-cached` honored; others per D5 |
| 9111 §5.2.2 | response directives | all honored; qualified `no-cache` and `private` treated as unqualified |
| 9111 §5.2 | proxies pass cache directives through | FR-FWD-1 |
| 5861 | stale-while-revalidate, stale-if-error | FR-STL-1, FR-STL-2, FR-STL-6 |
| 9110 §7.6.1 | hop-by-hop fields | FR-FWD-2, FR-FWD-7, FR-STO-11 |
| 9110 §12.5.3 | Accept-Encoding | §5.2.3 |
| 9110 §13.2.2 | precondition evaluation order | FR-SRV-2 |
| 9211 | Cache-Status | FR-SRV-9 |
| 9875 | Cache-Groups, Cache-Group-Invalidation | FR-STO-10, FR-INV-2, FR-PRG-6 |
| 9213 | targeted cache-control | not in Phase 1 |

## 9. Non-functional requirements

- NFR-1. Correctness under `go test -race` for every package, always.
- NFR-2. No panics from any request, response, or configuration value that passes `New`. Enforced by fuzz targets for every parser. A panic in engine-owned background work (an owed refresh, a warm worker, for example from an `Observer`) is recovered and logged at error level, and the limiter slot it held is released (v1.3).
- NFR-3. Every in-memory structure has a stated bound: store bytes (configured capacity), flights (≤ `MaxConcurrent + MaxQueue` plus the at most max(1, `MaxQueue`/4) that wait for a half-open probe, FR-CB-4), limiter waiters (≤ `MaxQueue`), miss-rate counters (`TopK`), epochs (fixed-size sketch for soft and invalid epochs, 4 MiB by default, plus a capped exact table for hard purges, [05 §4.4](05-storage-interface-spec.md)), variants per primary key (`MaxVariants`).
- NFR-4. Transient body memory while fetches hold their limiter slots is bounded by `MaxConcurrent × (MaxObjectBytes + 1)` (64 MiB at defaults). A live stream whose body exceeds `MaxObjectBytes` keeps that read-ahead after its slot is released, until its client reads it, so it adds up to `MaxObjectBytes + 1` per such stream.
- NFR-5. Hit path budget on the reference machine (Apple M-series, Go 1.27): `BenchmarkServeHitSmall` at most 1.25 µs/op and 16 allocs/op. The 16 allocs/op bound, and the rule that a regression over 20% against the previous recorded run on the same machine fails review, apply on any machine now. The ns/op ceiling is 1.5 times the median of the reference-machine run of 2026-10-11/12 at the optimized hit path, about 0.83 µs (docs/benchmarks.md), so 1.25 µs; the 20% rule is measured from that run. The first reference run of the release candidate (1.29 µs, +32% on M1) led to the optimization and is superseded. Measured for v1.1 on that machine: 669 ns, 8 allocations and 608 B per hit, where `v1.0.1` measured 964 ns, 12 and 1 536 B in the same run (benchmarks.md). `TestServeHitAllocations` holds a hit to 8 allocations in the ordinary test run.
- NFR-6. Zero third-party imports in the root module, checked in CI by `go list -deps`.
- NFR-7. Public API documented with godoc on every exported identifier; `go vet` and `golangci-lint` clean.

## 10. Failure-mode traceability

| Seed mode | Requirements | Milestone | Primary tests ([07-testing-strategy.md](07-testing-strategy.md)) |
|---|---|---|---|
| T6.1 synchronized expiry | FR-FRS-5, FR-FRS-6 | M3 | `TestJitterSpread`, `TestJitterNeverLengthens`, `TestEarlyRefreshProbability` |
| T6.2 hot key | FR-COA-1..3 | M2 | `TestCoalesceColdKey1000` |
| T6.2a lock starvation | FR-COA-3, FR-COA-4 | M2 | `TestCoalesceStuckLeader`, `TestCoalesceLeaderAging` |
| T6.3 cross-key stampede | FR-LIM-1..6 | M4 | `TestLimiterCap5000Keys`, `TestPartitionFairness` |
| T6.4 cold start | FR-LIM-*, FR-WRM-* | M4 | `TestColdStartBounded`, `TestWarm` |
| T6.5 storage outage | FR-STF-*, FR-COA-7 | M4 | `TestStoreOutageStillCoalescedAndLimited` |
| T6.6 origin outage | FR-STL-*, FR-CB-* | M5 | `TestStaleIfErrorOnOriginDown`, `TestBreakerOpensHalfOpenCloses`, `TestBreaker500DoesNotTrip` |
| T6.7 unkeyed inputs | FR-KEY-*, FR-FWD-* | M1, M7 | `TestForwardEqualsKey`, `TestVaryUnconfiguredHeader`, `TestKettleUserAgent` |
| T6.8 cache busting | FR-LIM-3, FR-MR-* | M4, M8 | `TestRandomQueryFloodBounded`, `TestMissRateAnomaly`, `TestMissRateThrottle`, `TestMissRateThrottleHoldsAcrossWindows`, `TestMissRateThrottleSkipsLateReport`, `TestMissRateIgnoresFreeRequests`, `TestMissRateCountsOwnFetchesOnly` |
| T6.9 malformed input | FR-VAL-*, §5.2.3 | M1, M7 | `FuzzAcceptEncoding`, `FuzzKeyEncodingInjective`, `TestCVE202435296` |
| T6.10 negative caching | FR-NEG-* | M6 | `TestNegativeCacheBurst` |
| T6.11 eviction storms | [05-storage-interface-spec.md §5](05-storage-interface-spec.md) | M1 (store), 2.5 | `TestS3FIFOScanResistance`, `TestOneHitWondersDoNotEvictHot` |
| T6.12 purge herd | FR-PRG-* | M9 | `TestSoftPurgeServesStaleWhileRevalidating`, `TestPurge5000KeysBounded` |
| T6.13 rolling deploy | FR-PRG-5 | M9 | `TestGlobalEpochSoft` |

## 11. Deviations from the seed

| Seed | This spec | Why |
|---|---|---|
| RFC 7234 | RFC 9111 and companions | 7234 was obsoleted in June 2022. |
| `Decide`/`Complete` API (§7.2) | `Serve(ctx, req, origin)` | D1. The split made background refresh, lock release and slot release depend on every adapter calling `Complete` correctly. |
| Jitter `base + random(0, window)` (§6.1) | `base × (1 − J·U)` | Lengthening an origin-declared lifetime serves stale content without permission (RFC 9111 §4.2.4). |
| Controllable `Clock` (§9 Phase 0) | `testing/synctest` | D9. The standard library now fakes time for the whole bubble, including timers inside the code under test, with no production indirection. |
| Sharded LRU with admission awareness (§6.11) | Sharded byte-weighted S3-FIFO | D2. S3-FIFO's small probationary queue is admission control; one-hit wonders from a busting flood never reach the main queue. |
| M1 without adversarial hardening | M1 includes injective key encoding, key-forward consistency and input limits | The seed's own §7.3 says the key is a security boundary "from the first line of code". Retrofitting in M7 would mean rewriting M1. |
| `KeyBuilder.Build(req, varyHeaders)` | primary key, vary spec, variant key | The `Vary` of a resource is unknown until a response is stored, so a one-step key cannot include it. |
| `Store.Set(..., ttl)` | retention = lifetime + max stale window + `Keep`; plus tag epochs | Stored entries must outlive freshness to support SWR, SIE and 304 revalidation. |
| Soft purge by marking entries | Lazy epoch per tag | O(1) purges with no scan, and the same mechanism gives T6.13 generations. |
| Breaker on N consecutive failures | Failure ratio with minimum volume, gateway failures only | An attacker who can trigger 500s (or one bad endpoint) could otherwise open the breaker for the whole origin. |
| Negative-cache the 5xx response | Synthesized status-only negative entry, gateway failures only | Avoids storing bodies the origin marked `no-store`, and avoids caching input-dependent 500s. |
| Global bulkhead | Global cap plus per-partition cap and a foreground reserve | A global cap alone protects the origin but lets one flooded path consume every slot. |
| Miss-rate tracking only for configured excluded params | Always on, per partition, Space-Saving top-K | Cheap, bounded, and attackers do not follow the operator's parameter list. |
| "Optionally a staleness header" | RFC 9211 `Cache-Status` | A standard exists. |
| Surrogate keys | RFC 9875 `Cache-Groups` plus `Purge` API | Published as a Proposed Standard in October 2025. |
| Warm-start interface only | `Warm` implemented as request replay; snapshots deferred | The replay path is the normal fetch path at background priority, a few dozen lines. |

## 12. Open questions

Resolved on 2026-09-27:

- OQ-1 single-range 206: D11, §13.1.
- OQ-2 targeted fields: D12, §13.2.
- OQ-3 adaptive limits: D13, closed in v1.2 by FR-LIM-8 (opt-in).
- OQ-4 experiment bucketing: decisions E1 to E9 in [10-experiments-spec.md](10-experiments-spec.md).

Open: none.

## 13. Phase 1.x requirements (M11 to M15)

### 13.1 Single-range responses (M11, D11)

- FR-RNG-1. For a `GET` with `Range` whose stored entry is fresh or servable under SWR and has status 200, Weir ignores `Range` when the stored response says `Accept-Ranges: none` (RFC 9110 §14.3; the full 200 is sent), and otherwise evaluates `If-Range` first (RFC 9110 §13.1.5: only a strong `ETag` match, or a `Last-Modified` date that is a strong validator, lets the range apply; otherwise the full 200 is sent).
- FR-RNG-2. A single `bytes` range (`a-b`, `a-`, `-n`) that is satisfiable is answered with 206, `Content-Range: bytes a-b/len`, and a body sliced from the stored bytes without copying. The range applies to the stored representation bytes (after any content coding).
- FR-RNG-3. An unsatisfiable single range yields 416 with `Content-Range: bytes */len`. A non-zero suffix range of an empty body is satisfiable but names no byte, so it gets the full 200 too (RFC 9110 §14.1.2; since v1.3). Invalid specifiers, unknown units, and requests with more than one range get the full 200 (RFC 9110 §14.2 permits ignoring Range). `HEAD` ignores `Range`.
- FR-RNG-4. A range request with no usable entry is passed through as in FR-SRV-5. If the origin answers 206 with `Content-Range: bytes a-b/total`, `total` plus the 206's header bytes is at most `Storable.MaxObjectBytes`, and the 206 would pass every storability rule except its status, Weir starts one background full-object fetch for the key (coalesced, background class) so later range requests are served from cache. `Content-Range` must be `bytes first-last/total` with `first <= last < total`; `*` totals and the 416 form do not qualify. Requests with `Authorization` or `no-store`, HEAD requests, and keys under a hit-for-miss marker never start a fill. A fill whose body turns out larger than `MaxObjectBytes` writes a hit-for-miss marker so it is not repeated. Range requests never trigger foreground full fetches (T-37).
- FR-RNG-5. Responses produced by FR-RNG-2 and FR-RNG-3 carry `Cache-Status: Weir; hit` (RFC 9211 §2.1 counts 206 built from a stored response as a hit).
- FR-RNG-6. A request with `Range` and `If-Match` or `If-Unmodified-Since` is handled as if it had no `Range`: it gets the full 200 from a stored entry, and on a miss it is fetched, stored and answered like any other cacheable request. Weir does not evaluate those two preconditions (RFC 9110 §13.1.1 and §13.1.4 let a cache ignore them) and removes them from the forwarded request (FR-FWD-1), so a 206 would be a slice nobody checked against the bytes the client already holds, from the cache or from the origin. RFC 9110 §14.2 lets a server ignore `Range`.

### 13.2 Targeted cache-control fields (M12, D12)

- FR-TCC-1. Target list, in priority order: `Weir-Cache-Control`, `CDN-Cache-Control`. Each is parsed as an RFC 9651 Dictionary. An empty or unparsable field is ignored (RFC 9213 §2.1). Parser: `internal/sfv`, fuzzed.
- FR-TCC-2. The first valid field on the list determines lifetime, stale windows, `must-revalidate`, `proxy-revalidate`, `s-maxage` and `public` for this cache, and `Cache-Control` freshness directives and `Expires` are ignored.
- FR-TCC-3. Deviation from RFC 9213, toward caching less: `private`, `no-store` and `no-cache` found in either the targeted field or `Cache-Control` all apply. A framework that sets `CDN-Cache-Control` globally but marks per-user pages `private` only in `Cache-Control` therefore does not leak them (T-34). `must-understand` lifts only the `no-store` of the field it appears in; a `no-store` kept from an ignored targeted field always applies (since v1.3).
- FR-TCC-4. `Weir-Cache-Control` is removed from responses sent to clients and kept in stored headers (needed to recompute freshness after 304s). `CDN-Cache-Control` is passed through unless an experiment rewrite applies ([10 §2](10-experiments-spec.md) E7).
- FR-TCC-5. Weir does not rewrite `Age` or `Date` to hide the longer targeted lifetime from downstream caches (RFC 9213 §2.3 "age penalty"); downstream browsers revalidate against Weir, which answers 304 cheaply. Documented for operators.

### 13.3 Snapshots (M13, D15)

- FR-SNP-1. `memory.Config.SnapshotPath`, when set, makes the memory store write a snapshot when it is closed: every live response and vary-spec record plus all hard epochs, in the store codec with a per-record CRC-32C, to a temporary file in the same directory created with mode 0600, then `fsync` and atomic rename. Markers, negative entries and the soft/invalid sketch are not written. Writing stops at the `Close` deadline (`memory.Config.SnapshotTimeout`, default 5s, or the context given to the optional `CloseContext`); an incomplete snapshot is discarded, never renamed.
- FR-SNP-2. `memory.New` with `SnapshotPath` loads an existing snapshot: records failing CRC or decoding are skipped and counted (internal counters; no public accessor yet), records past `Expires` are dropped, request times after load time are clamped to it, hard epochs are restored, and then the store writes a global invalid epoch at load time, so every loaded entry is stale as of the restart and is revalidated before any use, never served stale (T-33, FR-STL-5; soft and invalid epochs are not persisted, so an entry invalidated before the restart cannot be told apart). If a record that may have held a hard epoch is lost (bad CRC, unknown kind, bad length, rejected epoch, fewer records than the trailer counts) or the file cannot be removed, the store also writes a global hard epoch at load time. The file is removed after load so a crash later cannot reload old content; a file without the snapshot magic is never touched.
- FR-SNP-3. Load respects `MaxBytes` and per-owner quotas; records beyond capacity are dropped in file order (the writer emits main-queue records before small-queue records so hot entries are admitted first; queue placement is not restored, every loaded record starts in the small queue). Per-owner quotas apply once M14-01 adds them, and M14-01 must make the loader honor them.
- FR-SNP-4. `Config.KeyGeneration()` (v1.1) returns a digest, 64 hex characters, of the settings that change what an unchanged key means: `Forward.Mode`, `Forward.Allow`, `Storable.StripSetCookie` and (v1.3, written only when set, so earlier digests keep their value) `Bypass.Cookies` and `Bypass.Headers`. An entry stored while one of them was looser can hold a response shaped by a header the key never covered, or a `Set-Cookie`, and a loaded snapshot is only revalidated, so a 304 would bring it back (R-3). A library user who sets `memory.Config.SnapshotPath`, or shares a remote store, puts the digest in the file name or key prefix, so entries stored under other rules are not found. The Caddy adapter keeps its own record (08 §3) and needs nothing. The digest does not change with settings that only move a request to another key, and it is stable across releases for equal settings.
- FR-SNP-5. `memory.Config.SnapshotKeepFreshness` (v1.2, off by default; `snapshot_keep_fresh` in Caddy) keeps the cache warm across a restart. With it, `Close` leaves out of the snapshot every entry that a soft, invalidating or hard epoch covers at that moment (soft and invalidating epochs live in a sketch keyed with a per-process seed and cannot be written out, so such an entry comes back as a miss, never as a fresh hit), and marks the file. A load skips the load-time invalid epoch of FR-SNP-2, so entries keep the freshness they had, only when all of these hold: the loading store has the option on, the file carries the mark, no record was lost, and the clock is not behind the time the file was written. Otherwise the load is exactly FR-SNP-2. The price is part of T-33: a purge sent while the process was down, which it could not receive, is not applied to what the snapshot brings back, so the option is for operators who purge again after a restart or do not purge during one. The same holds for an unsafe request still in flight when the store closes: its invalidation is refused, not lost silently (the store takes no epoch once the snapshot has begun, so every epoch it acknowledged is reflected in the file), but the entry it would have invalidated is in the file. A version before v1.2 that reads a marked file counts a lost record and starts cold. Without the option a restart costs one origin call per stored URL on first use (2,000 of 2,000 in the second comparison round, where nginx's disk cache cost none); with it, none.

### 13.4 Per-host fairness (M14, D16)

- FR-FAIR-1. `Limiter.MaxPerHost` caps in-flight origin fetches per normalized host, in addition to the partition cap. 0 (library default) disables it. Memory stays O(`MaxConcurrent`).
- FR-FAIR-2. `store.Entry.Owner` is an opaque `Tag` the engine sets to the entry's origin tag. `memory.Config.MaxBytesPerOwner` (0 disables; library default 0) caps bytes per owner per shard. A `Set` that would push its owner over the cap first evicts that owner's own entries, scanning at most 64 nodes from the small-queue tail and then at most 64 from the main-queue tail for same-owner victims; if that frees too little, the `Set` is declined (S-4). A tenant can therefore turn over its own quota, but can never evict another tenant's entries (T-32). Declining outright was rejected: a legitimate tenant whose working set exceeds its quota would keep its oldest entries for up to `MaxRetention` while its new pages went uncached.
- FR-FAIR-3. The Caddy adapter enables both at 25% (of `MaxConcurrent` and of shard bytes) when the site sets `multi_host` (one site serving more than one host, or using on-demand TLS; docs/08 §2 explains why the operator states it). Without it both stay at the library default, off.
- FR-FAIR-4. `Limiter.MaxPerClient` (v1.1; 0, the default, turns it off) caps how many requests of one client may be at the origin, or waiting for another request's fetch, at once. The client is `Request.Client`, any string the adapter supplies (`weirhttp` uses the peer address, the Caddy adapter Caddy's `client_ip`); an IPv6 address counts as its /64, and a request with an empty `Client` is never capped. A request over the cap waits up to `Limiter.MaxQueueWait` for one of its client's requests to finish and is then shed like any other (stale when §5.8 permits). It takes its place before it joins or creates a flight, so a client over its cap never leads a fetch whose shed other waiters would share. Hits take no place. `Client` is never keyed, never part of an event, and never in the request an `Origin` receives for a cacheable fetch (INV-1); a pass-through request carries it, so an `Origin` can report the client to the origin server. Memory is bounded by `Limiter.MaxQueue` waiters and by the requests in progress. Off by default because behind a load balancer every client has the balancer's address.

### 13.5 Eager hard purge (M15, D18)

- FR-PRG-8. `Purge{Mode: PurgeHard, Eager: true}` also deletes matching records immediately when the store implements the optional `store.Scrubber` interface (`Scrub(ctx, tags []Tag) (int, error)`). The memory store scans one shard at a time under its lock and deletes response records whose tags intersect, which reaches every variant and every keyed-header partition. The epoch is still written first, so reachability never depends on the scan finishing. `Eager` with `PurgeSoft` is an error. Stores without `Scrubber` return `ErrEagerUnsupported` after the epoch is written.

## 14. Request, stream and operations requirements (decisions D25 to D42)

### 14.1 Upload pool (D25)

- FR-LIM-7. A request whose body is non-empty or of unknown length (any method) takes its slot from a separate upload pool of `Limiter.MaxUpload` slots with its own queue rules, never from the main pool. Bodyless requests, including bypassed `GET`s from logged-in users, use the main pool. Total origin concurrency is therefore bounded by `MaxConcurrent + MaxUpload`. A slow uploader can exhaust only the upload pool (T-39), and one partition holds at most half of it (at least 1 slot; v1.1), so slow uploads to one URL leave slots for uploads to others. Adapters MUST enforce a request body size limit and a body read timeout (Caddy `request_body max_size` and server `read_body` timeout; `http.Server.ReadTimeout` for weirhttp); the adapter docs say so.
- FR-LIM-8. Adaptive limit (v1.2, off by default; D13 closed). With `Limiter.AdaptiveMax` above `MaxConcurrent`, the limit of FR-LIM-1 is no longer fixed: it starts at `MaxConcurrent`, never goes below it and never above `AdaptiveMax`. It is judged once per window of as many completed fetches as the limit. A window with an origin-health failure (the breaker's definition, FR-CB-2), or whose answered fetches took more than twice the baseline time on average, takes a quarter off the limit; the level that failed is remembered for 10 s, during which the limit grows back only to one step below it, and as many of the next reports as that level are ignored, being fetches that started under it. Otherwise, if in that window some fetch found no slot (the limit itself, or the margin FR-LIM-3 keeps below it for a partition that wants to borrow), the limit grows by an eighth. A limit nobody waited on does not move. The baseline is the lowest window mean seen, following slow drift upward from windows that were not overloaded; refused fetches are not timed. After 10 s with no fetch reported the limit is `MaxConcurrent` again. A drop never takes the limit closer than `ReserveForeground + PartitionHeadroom` to the number of fetches in flight, so the room FR-LIM-3 keeps for other partitions survives it; the rest of the drop follows as those fetches end. The upload pool is not adaptive. With the option off the origin never sees more than `MaxConcurrent` requests at once; with it on, finding the origin's limit means crossing it now and then, so a few clients in a busy spell get the origin's own error. In the second comparison round's `busting-flood` (an origin that serves 128 at once), `AdaptiveMax` 256 cut the flooded path's failures from 8,520 to between 3,856 and 4,793 of 10,000, with 0 to 17 of 1,000 bystanders failing where the other caches failed 280 to 607.

### 14.2 Timeouts (D26)

- FR-TMO-1. `Timeouts.Origin` bounds the time from sending the request to receiving response headers, and, for buffered bodies (at most `MaxObjectBytes`), the whole body read. A drip-feeding origin therefore cannot hold a limiter slot beyond it (T-41). `Timeouts.Background` (default 30 s) replaces `Timeouts.Origin` for background refresh and `Warm`, which no request waits on, so an operator can fail foreground fetches fast and still give refreshes a slow origin's full answer time.
- FR-TMO-2. Streamed bodies (pass-through, oversized, fetched behind an over-size marker) have no total deadline. A stream on which nothing moves for `Timeouts.StreamIdle` (default 60 s) is cancelled: an origin read that makes no progress for that long fails with `ErrOriginTimeout`, and a stream whose consumer starts no read for that long is cancelled too, so a client that stopped reading does not hold the origin connection (v1.1; before it only the origin's silence counted). `weirhttp.WriteResponse` gives every write of such a body a deadline of the same length, and none to a stored body, which holds nothing at the origin. Their limiter slot was already released at headers (FR-LIM-1).

### 14.3 Upgrades and CONNECT (D27)

- FR-UPG-1. `Serve` returns `ErrUpgradeNotSupported` (status 501 via `StatusCode`, but adapters should never get there) for requests with method `CONNECT` (which also covers HTTP/2 and HTTP/3 extended CONNECT WebSockets, RFC 8441 and RFC 9220) or with `Connection: upgrade` and an `Upgrade` field holding a `websocket` token (any case, with or without a version). RFC 9110 §7.8 lets a server ignore `Upgrade`, so a request whose `Upgrade` names anything else (`h2c`, `TLS/1.0`, a made-up value) is served, keyed and forwarded like a plain one; `Upgrade` and `HTTP2-Settings` are hop-by-hop and never reach the origin (FR-FWD-2). Before v1.3 every `Upgrade` value but a lone `h2c` went around the engine, so a client could take any cacheable request past the cache, the limiter and the breaker by adding two fields. `weirhttp` and the Caddy adapter detect these first and hand them to the next handler directly, outside the limiter.

### 14.4 Event streams (D28)

- FR-STR-1. A response with `Content-Type: text/event-stream` (or a type in `Storable.StreamTypes`) is streamed to the requester immediately: never buffered, never stored, never shared with followers (followers re-enter per FR-COA-5), no marker.

### 14.5 Trace headers (D29)

- FR-FWD-6. Unless `Forward.NoTraceHeaders` is set, fetches forward `traceparent`, `tracestate` and `X-Request-Id` in addition to `Forward.Allow`. `traceparent` must match the W3C Trace Context version-00 format (`00-<32 hex>-<16 hex>-<2 hex>`, not all-zero ids) or it is dropped together with `tracestate`. `tracestate` combined across its lines longer than 512 bytes (the W3C limit) or containing a byte outside letters, digits and `-_.:/=+@,;*~!|` is dropped on its own, `traceparent` kept. `tracestate` is also dropped when it has more than 32 lines (the W3C limit on list members), an empty line, or `..` anywhere; a space is outside the set, so the W3C-legal `a=1, b=2` is dropped as well. `X-Request-Id` in more than one line, empty, longer than 128 bytes, containing `..` or containing a byte outside that set is dropped. The set is narrower than visible ASCII on purpose: these fields reach the origin unkeyed and do not suppress hit-for-miss markers or negative entries (FR-STO-12), so they must not carry bytes a WAF rule is likely to reject (quotes, angle brackets, brackets, backslash, `%`, `&`, `#`, `$`, `?`); a rejected request would plant a marker on the shared key (T-31). The set covers W3C `tracestate` keys, the vendor values in use, UUIDs, base64 and hierarchical ids. The cost of a value outside it is that one field for that one request. Coalesced followers' trace headers are not forwarded (only the flight creator's reach the origin). Echoing these into cacheable bodies is an origin bug, documented as T-40.

### 14.6 Stripped-cookie report (D31)

- FR-OBS-5. For `Bypass.ReportStrippedCookies` after `New` (default 5 minutes), Weir counts cookie names (never values) stripped by strict forwarding in a Space-Saving summary of 32 names, then logs the top names once and stops. Names are logged only if they match the RFC 6265 token grammar. The report is a sample with fixed bounds, so no request can make it cost more: a name longer than 64 bytes is cut to 64 and marked `...` (session cookies of some identity providers are longer, and the part cut off is the part that names a user); at most 256 pairs are read per request (browsers send the oldest cookies first, so a session cookie comes late; 256 is five times RFC 6265 §6.1's floor of 50 per domain); a name counts once per request however often it repeats; and a request that arrives while another is being counted is not counted. There is no timer: the first cacheable request carrying a `Cookie` field after the window writes the log line, and nothing is logged when no name was counted. Bypassed and pass-through requests strip nothing and are not counted.

### 14.7 Incident modes (D33)

- FR-MODE-1. `Engine.SetMode(m Mode, ttl time.Duration) error` switches between `ModeNormal`, `ModeStaleOnError` and `ModeBypass`. `ttl` is required for the incident modes, at most 24 h, and ignored for `ModeNormal`; the mode reverts to normal when it expires. `Engine.Mode()` returns the mode in effect and its expiry. After `Close` starts, `SetMode` returns `ErrClosed`. Modes are not persisted across restarts. Every change emits `EvMode` and a log line.
- FR-MODE-2. `ModeStaleOnError`: on any error condition (FR-STL-2), a stored entry may be served stale even without an SIE window, up to 24 h of staleness. It still never serves entries that are hard-purged, invalidated, or marked `must-revalidate`, `proxy-revalidate`, `no-cache` or `s-maxage` (RFC 9111 §4.2.4 allows stale when disconnected but not against those directives; §5.2.2.10 gives `s-maxage` the semantics of `proxy-revalidate`); an explicit `stale-if-error` still applies within its own window on an `s-maxage` entry, and never on a `must-revalidate`, `proxy-revalidate` or `no-cache` one (FR-STL-3). The mode widens what may be served, not what is kept: retention (04 §4.2) holds an entry past its lifetime only for its SWR or SIE window plus `Freshness.Keep` (5 min) when it has a validator, so by default the reach is minutes, not 24 h. Operators who want deeper incident reach raise `Freshness.Keep` or `Freshness.DefaultStaleIfError` ahead of time.
- FR-MODE-3. `ModeBypass`: every request is handled as pass-through (FR-FWD-3), still through the limiter and breaker, never stored. Existing entries are untouched. The one exception is `only-if-cached`, which gets `ErrOnlyIfCached` without contacting the origin (FR-SRV-6); the stored entry is not served, since the mode exists for when the cache is suspect.

### 14.8 Memory sizing (D35)

- FR-MEM-1. With `Config.Store` nil, the memory store size is 40% of `debug.SetMemoryLimit(-1)` when that is below `math.MaxInt64`, clamped to [16 MiB, 8 GiB]; otherwise 256 MiB and a startup warning recommending `GOMEMLIMIT`. The Caddy adapter splits the 40% budget across named stores that do not set `max_bytes`: Caddy provisions handlers one at a time, so each new store takes half of the budget the live auto-sized stores have not claimed (20%, 10%, 5% of the limit, the budget being capped at 8 GiB), never below the 160 MiB floor. A lone auto-sized site therefore gets half of the budget (20% of the limit, at most 4 GiB), not all of it; operators who want more set `max_bytes`. Several sites cannot overcommit until the floor binds (T-43).

