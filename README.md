# Weir

Weir is a Go library for shared HTTP caching in front of an origin that has to stay up. The request it forwards is the request it keyed, so a header the cache ignores cannot poison an entry, and a stampede cannot reach the origin faster than a budget you set.

A weir is a low dam that regulates flow without stopping it. Adapters for `net/http` and Caddy handle the wire; Weir makes the decision for each request.

[![ci](https://github.com/AshwinSathian/weir/actions/workflows/ci.yml/badge.svg)](https://github.com/AshwinSathian/weir/actions/workflows/ci.yml) [![Go reference](https://pkg.go.dev/badge/github.com/AshwinSathian/weir.svg)](https://pkg.go.dev/github.com/AshwinSathian/weir) [![release](https://img.shields.io/github/v/release/AshwinSathian/weir)](https://github.com/AshwinSathian/weir/releases) [![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

Documentation: [weir.ashwinsathian.com](https://weir.ashwinsathian.com)

## See it work

```go
package main

import (
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/weirhttp"
)

func main() {
	target, _ := url.Parse("http://localhost:9000") // scheme and host; a path is ignored
	// The zero Config is valid, but its nil Logger discards every warning
	// Weir gives about risky settings and dropped cookies.
	e, err := weir.New(weir.Config{Logger: slog.Default()})
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{
		Addr:              ":8080",
		Handler:           weirhttp.Handler(e, &weirhttp.TransportOrigin{Target: target}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Fatal(srv.ListenAndServe()) // on shutdown: srv.Shutdown(ctx), then e.Close(ctx)
}
```

`examples/weirproxy` is this program with flags. Run it in front of an origin that answers `Cache-Control: max-age=60` and ask twice:

```console
$ go run github.com/AshwinSathian/weir/examples/weirproxy@v1.3.1 -listen :8080 -origin http://localhost:9000
$ curl -si localhost:8080/ | grep -i -e '^age' -e cache-status
Cache-Status: Weir; fwd=uri-miss; fwd-status=200; stored
$ curl -si localhost:8080/ | grep -i -e '^age' -e cache-status
Age: 13
Cache-Status: Weir; hit; ttl=43
```

The first request went to the origin and was stored. The second, 13 seconds later, never left the process. Its `ttl` is 43 and not 47 because jitter took four seconds off this entry's lifetime, so entries stored together do not expire together. On Caddy the same thing is a `weir { name site-a }` block in front of `reverse_proxy`; see the [quickstart](https://weir.ashwinsathian.com/docs/quickstart/).

## What you get

- Coalescing. Concurrent requests for one key share one origin fetch, with a bound on how long followers wait and on how long a slow leader keeps the flight. [Coalescing](https://weir.ashwinsathian.com/docs/concepts/coalescing/)
- Jitter and early refresh. Each lifetime is shortened by up to 10%, and a hot entry is refreshed in the background shortly before it expires. [Freshness and staleness](https://weir.ashwinsathian.com/docs/concepts/freshness-and-staleness/)
- An origin budget. Every fetch holds a slot from a limiter (64 by default) with a per-path share, so 10,000 keys expiring at once reach the origin 64 at a time. [Origin protection](https://weir.ashwinsathian.com/docs/concepts/origin-protection/)
- Stale serving and a breaker. Stale-while-revalidate, stale-if-error and a circuit breaker turn an origin outage into stale content or a fast 503. Same page.
- Purges that do not stampede. A soft purge marks entries stale and lets them revalidate through the limiter, so the origin sees at most 64 refetches at once; a hard purge removes them. By URL, by RFC 9875 group, or everything. Revalidation is not instant: in the third comparison round 88 of 1,000 URLs still served the purged copy 4 s after a soft purge. [Purging](https://weir.ashwinsathian.com/docs/concepts/purging/)
- A cache key that is a security boundary. On a cacheable request the origin receives only keyed, allowed and protocol headers. [The cache key](https://weir.ashwinsathian.com/docs/concepts/cache-key/)
- Large objects fetched once. Clients waiting for the same object over the size limit read one origin download together, and a slow client cannot hold the others. [Coalescing](https://weir.ashwinsathian.com/docs/concepts/coalescing/)
- Several nodes, one fetch. With the Valkey store, nodes can fetch a missing key once among them and keep an in-process copy in front of the server. [Stores](https://weir.ashwinsathian.com/docs/concepts/stores/)

## What Weir is not

A CDN, a WAF, a rate limiter, a private (browser) cache, or a cache for application data. `Limiter.MaxPerClient` caps how many of one client's requests may wait on the origin at once; it does not limit how many requests a client sends, and hits are not counted. It does not store 206 responses (it answers single ranges from complete objects), has no prefix purge, and the memory store does not share a cache between nodes: several nodes need the Valkey store. It bounds origin load, not client traffic: under a flood of distinct query strings on one path it refuses that path's clients while the origin still has room (8,260 of 11,000 clients failed in the third comparison round's `busting-flood`, more than the no-cache control). Put a rate limiter in front of it for floods.

## Install

```sh
go get github.com/AshwinSathian/weir@v1.3.1                    # the engine, weirhttp, the memory store
go get github.com/AshwinSathian/weir/observe/prom@v1.3.1       # Prometheus metrics
go get github.com/AshwinSathian/weir/store/valkey@v1.3.1       # shared store for several nodes
xcaddy build --with github.com/AshwinSathian/weir@v1.3.1 --with github.com/AshwinSathian/weir/caddy@v1.3.1   # Caddy with the weir handler
```

The four modules are tagged together and share a version number, so use the same one for all of them. The Caddy module has the import path `github.com/AshwinSathian/weir/caddy` and the Go package name `weircaddy`; it is tested only against the root module at its own version, which is why xcaddy gets both pinned.

The minimum is Go 1.26.0, and CI tests Go 1.26 and 1.27, the two supported releases. Deploy with Go 1.27.5 or 1.26.12 or later: earlier patches carry standard library vulnerabilities (`net/http`, HTTP/2, `encoding/json`) that `govulncheck` reports against the paths `weirhttp` uses. The root module builds for every target Go supports, `js/wasm` and `wasip1/wasm` included.

## Two things to know before production

Strict forwarding. If your origin reads `Accept-Language`, a device header or a cookie to build a page, it will not see it until you say so. Key it (`Key.Headers`, `Key.Cookies`: one entry per value), allow it (`Forward.Allow`: the origin sees it, the key does not, so only for a header that cannot change the response), or lose it. For the first five minutes Weir counts the cookie names it dropped and logs the common ones once, to `Config.Logger`. A nil `Logger` discards that report and every other warning, so set one.

Settings that take a protection back. `Forward.Mode: weir.ForwardAll` returns every header to the origin unkeyed. `Storable.StripSetCookie` stores responses that set cookies. `Freshness.DefaultStaleIfError` serves stale content the origin never allowed. Each is right for some site, and each returns a risk the defaults remove. The [tuning page](https://weir.ashwinsathian.com/docs/tuning/) lists all of them with what you give up.

Set `GOMEMLIMIT` (the memory store takes 40% of it) and read the [production guide](https://weir.ashwinsathian.com/docs/guides/production/) first.

## Status and stability

Implemented: the engine, single-range responses, targeted cache-control (RFC 9213), snapshots across restarts, the Caddy module, the Valkey store and experiment-aware keys. Not implemented: the OpenTelemetry module the specification describes (FR-OBS-4); metrics come from `observe/prom` and the `Observer` interface. A pointer-light memory layout is deferred until a deployment exceeds the GC budget at 1M entries.

From `v1.0.0` the exported Go API of the root module, `store`, `store/memory`, `store/storetest`, `weirhttp` and `observe/prom` follows semantic versioning. So do the metric families and labels, the `Cache-Status` parameter names, the Caddyfile directives and the Caddy JSON field names. Free-text values (`detail` and `fwd` strings, `Event.Reason`) and event kinds may gain values in a minor release, so match on them with a default case. Construct structs with field names: fields can be added in a minor release. Defaults that decide what is shared and how safely (strict forwarding, `Vary` handling, which responses are stored, how long stale content may be served) change only in a major release. Tuning defaults (limits, timeouts, breaker timing) may change in a minor release; `v1.2.0` changed four, and the changelog lists each such change under "Changed behavior" with the way back. Security fixes ship in a new patch of the latest minor only ([SECURITY.md](SECURITY.md)), so taking a fix may also bring that minor's tuning changes: read its "Changed behavior" list before upgrading.

## Security

Weir decides what a shared cache stores and serves, so a bug can hand one user's response to another. The [threat model](docs/06-threat-model.md) lists 52 threats with the answer and the test for each, 7 invariants and 15 residual risks; the [security page](https://weir.ashwinsathian.com/security/) puts the residual risks in plain language. Report a vulnerability privately through the repository's Security tab ([SECURITY.md](SECURITY.md)).

## Performance

Measured on an Apple M4 Pro (12 cores), in-process, with no network or TLS. Other hardware gives other numbers.

| What | Result | Command |
|---|---|---|
| One cached hit (`BenchmarkServeHitSmall`, `v1.2.0`, Go 1.27.3) | 615 ns, 608 B, 8 allocations (`v1.1.0` in the same run: 636.8 ns) | `make bench` |
| Hits from 12 goroutines (`BenchmarkServeHitParallel/missrate-on`) | 195 ns per hit | `make bench` |
| 10,000 keys expiring together, limit 32 | origin peak in flight 32, 0 client errors | `make load` |
| Origin brownout | every request 2xx, 55,834 served stale | `make load` |

The hit benchmark is one response header and no `Vary`; a response with `Vary: Accept-Encoding` takes 12 allocations (`BenchmarkServeHitVary`, 1.11 µs). These are in-process numbers. No latency through Caddy or a socket is published: every timing run of the third comparison round failed the drift gate of the comparison specification. In those unpublished runs `caddy-weir`'s p99 at its top 64 KiB rate was 84 times the no-cache control's, and `weirproxy`'s 13 times. The control served 1 KiB bodies at a lower rate, so the ratio overstates the gap. The tail is not Weir's: at that rate nginx and Varnish collapsed the same way while each cache used under 1 of its 2 cores, and at every lower rate `caddy-weir` matched them. A CPU profile of a 64 KiB hit through Caddy puts Weir's engine at 0.15% of the CPU and socket I/O at 88% ([benchmarks](docs/benchmarks.md)).

Method, raw output and what these do not show: [benchmarks](https://weir.ashwinsathian.com/benchmarks/).

## Compared with

| | Choose it when | Choose Weir when |
|---|---|---|
| Varnish | you want a standalone cache with VCL and years of production use | the cache lives inside a Go server or Caddy, configured with a struct, with unkeyed request input hidden from the origin by default |
| nginx `proxy_cache` | nginx is already your proxy and `proxy_cache_lock` covers your herds | you need jitter, a breaker and strict forwarding |
| Souin, Caddy cache-handler | you need its storage backends or surrogate keys today | key hardening and origin protection matter more than backend choice |
| `x/sync/singleflight`, sturdyc | you are deduplicating function calls, not HTTP responses | you need HTTP semantics: `Vary`, validation, `Cache-Control` |
| CDN request collapsing | you want a managed edge | you need the behavior at your own origin tier, in code you control |

Details and sources: [compare](https://weir.ashwinsathian.com/compare/).

## Documentation

The site has the [quickstart](https://weir.ashwinsathian.com/docs/quickstart/), concept pages, guides for `net/http` and Caddy, and the [configuration reference](https://weir.ashwinsathian.com/docs/reference/config/). In this repository: the [runbook](docs/runbook.md) and [troubleshooting](docs/troubleshooting.md) for operators, the [design documents](docs/README.md), the [changelog](CHANGELOG.md), and [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
