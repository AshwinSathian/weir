# Troubleshooting

Updated: 2026-12-19

Symptoms an operator sees, their usual causes, and how to tell them apart. Start every case from the `Cache-Status` response header and, with `observe/prom`, the metrics in [runbook §2](runbook.md#2-what-to-watch). Settings are in [01 §6](01-technical-spec.md). The last section is capacity planning.

## Warnings never appear in the logs

`Config.Logger` is nil, and a nil `Logger` discards everything Weir logs: forwarding settings that return a risk (`ForwardAll`, a credential header in `Forward.Allow`), a missing `GOMEMLIMIT`, experiments without consent, miss-rate anomalies, invalid `Cache-Group-Invalidation` fields, and the report of cookies stripped from cacheable requests. Pass a logger, for example `weir.Config{Logger: slog.Default()}`. The Caddy adapter passes Caddy's logger, so this applies to library use only.

## Nothing is cached

Every response shows `Cache-Status: Weir; fwd=uri-miss` and none says `stored`. Look at `weir_not_stored_total{reason}`. The reasons come from the storability rules (`storable.go`):

| Reason | Cause | What to do |
|---|---|---|
| `no-freshness` | the response has no `max-age`, `s-maxage`, `Expires` or `Last-Modified` | have the origin send `Cache-Control: max-age=N`, or set `Freshness.DefaultTTL`, which applies only to responses with no freshness information at all |
| `private`, `no-store` | the origin said not to share it | correct, unless the origin is wrong; there is no override |
| `set-cookie` | the response sets a cookie | stop the origin setting cookies on public pages, or set `Storable.StripSetCookie` (read the [tuning page](https://weir.ashwinsathian.com/docs/tuning/) first: it returns a risk) |
| `authorization` | the request carried `Authorization` and the response is not `public`, `s-maxage` or `must-revalidate` | correct for per-user responses (RFC 9111 §3.5) |
| `status` | the status is not in `Storable.Statuses` | add it if the response is the same for everyone |
| `too-large` | the body is over `Storable.MaxObjectBytes` (1 MiB by default) | raise it; in Caddy, `max_object_bytes` |
| `vary-star`, `vary-too-many`, `vary-sensitive`, `vary-strict` | the response's `Vary` names `*`, too many headers, a credential header, or a header the key does not hold | key the header (`Key.Headers`) or stop the origin varying on it |
| `stream` | `text/event-stream` and other `Storable.StreamTypes` are never buffered | correct |

If nothing shows up there either, the request never reached the storability rules: see the next section.

## Every request is bypassed

`fwd=bypass` means a `Bypass` rule matched (a cookie in `Bypass.Cookies`, a header in `Bypass.Headers`) or the engine is in bypass mode (`SetMode`). `fwd=method` means the method is not `GET` or `HEAD`, or the `GET` carried a body, which is passed through unstored (D-H16). A request with `Connection: Upgrade` goes to the next handler without the engine at all.

## The origin does not see a header or cookie

Strict forwarding (README, "Two things to know before production"). On a cacheable request the origin receives only headers that are keyed (`Key.Headers`, `Key.Cookies`), allowed (`Forward.Allow`) or required by the protocol. The stripped-cookie report (`Bypass.ReportStrippedCookies`, logged once after 5 minutes) lists cookie names it removed; it needs a `Logger`.

## 503 with Retry-After, and the breaker is open

`weir_breaker_state` is 2 and misses get 503 (`ErrCircuitOpen`) or a stale entry with `detail=circuit-open`. The breaker opens when origin fetches fail (transport errors, 502, 503, 504) from at least `Breaker.MinPartitions` paths (2 by default) in its window, or when no fetch in the window succeeded. It probes again after `Breaker.OpenFor` (1 s by default). Look at `weir_origin_fetches_total{result}` to see which failures counted, then [runbook §4.1](runbook.md#41-the-origin-is-down-or-slow). A 503 with `detail=shed` or without a stale entry and with the breaker closed is the limiter refusing a request instead: `weir_shed_total{reason}` and [runbook §4.8](runbook.md#48-defaults-that-shed).

## 502 that the origin did not send

Weir answers 502 when the origin's response could not be used: a transport error, a body shorter or longer than its `Content-Length`, or a panic in a custom `Origin`. A later request for the same key within `Negative.TTL` gets a cached 502 (`detail=negative`) without reaching the origin. Errors from `Engine.Serve` wrap `ErrOrigin`; check with `errors.Is`.

## Memory is over budget

- One process, several engines. An engine with a nil `Store` builds its own memory store sized at 40% of `GOMEMLIMIT` (16 MiB to 8 GiB; 256 MiB when `GOMEMLIMIT` is unset). Three engines take 120%. Build one `memory.Store` and pass it to each engine, or size each store yourself. The Caddy adapter splits the budget between its stores; library code does not.
- `MaxBytes` counts what the store accounts per entry, not the Go heap. For small objects the heap is larger; see the next section.
- Go keeps garbage until the next collection. With the default `GOGC` the process can hold about twice its live heap. `GOMEMLIMIT` makes the collector run harder as the process approaches it.

## Caddy: the cache does nothing

Caddy orders directives inside a site block by a fixed list, not by where you wrote them. `weir` sits directly before `reverse_proxy`, which puts it after `handle`, `handle_path` and `route`. A site-level `weir` with the proxy inside `handle { }` never runs, and Caddy loads the config without a warning. Put `weir` in the same block as `reverse_proxy`, and check the order with `caddy adapt --pretty` ([runbook §7.3](runbook.md#73-order-of-handlers)).

## Capacity planning

Process memory per stored entry is the number to plan with, and it is not `MaxBytes` divided by object size:

| Measured | Memory per entry | Source |
|---|---|---|
| 100-byte bodies behind Caddy, container memory after a fill, comparison round 3 | about 3.7 KB (Varnish about 1.1 KB) | [benchmarks](benchmarks.md), "Where Weir is behind" in the round 3 section |
| 1 KiB bodies, 1M entries, live heap after the fill (`TestGCAt1MEntries`, `v1.2.0`) | about 2.2 KB (2 128 MiB for 1M entries) | [benchmarks](benchmarks.md), "v1.2.0 release" |

The first figure includes heap not yet collected; the second is live heap only. For small objects the fixed cost of an entry (the `store.Entry` struct, its header map, the store's index and queue node) is several times the body, and the store's byte accounting undercounts it, so a store set to `MaxBytes` of small objects uses more heap than `MaxBytes`. Size `GOMEMLIMIT` from the table above and the number of entries you expect, not from `MaxBytes`.

Other sizes to plan:

- Origin connections: up to `Limiter.MaxConcurrent` (64) fetches at once, plus responses still streaming to clients, which release their slot at the headers.
- A buffered miss holds its body in memory until it is stored: up to `MaxConcurrent` times `Storable.MaxObjectBytes` at once.
- GC cost per request at 1M entries was 0.44 µs on the reference machine ([benchmarks](benchmarks.md), "v1.2.0 release"). Raise `GOGC` to trade memory for less GC work.
