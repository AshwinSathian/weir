# Weir low-level design

Status: v1.0
Date: 2026-12-19
Depends on: [01-technical-spec.md](01-technical-spec.md), [02-architecture.md](02-architecture.md), [03-hld.md](03-hld.md)

This document is written for the person (or agent) implementing a milestone. It gives exact type definitions, algorithms, locking rules and pseudo-code. Code may differ in naming of unexported identifiers; exported names, behavior, bounds and locking rules may not change without updating this document in the same commit.

Pseudo-code is Go-flavored and omits error plumbing where it adds nothing.

## 1. Public types (package `weir`)

### 1.1 Config

```go
type Config struct {
	Store         store.Store // nil: memory store with memory.Config{} defaults
	Key           KeyConfig
	Forward       ForwardConfig
	Bypass        BypassConfig
	Storable      StorableConfig
	Freshness     FreshnessConfig
	Coalesce      CoalesceConfig
	Limiter       LimiterConfig
	Breaker       BreakerConfig
	Negative      NegativeConfig
	MissRate      MissRateConfig
	CacheGroups   CacheGroupsConfig
	Client        ClientConfig
	Timeouts      TimeoutsConfig
	Warm          WarmConfig
	Limits        LimitsConfig
	Experiments   ExperimentsConfig // zero value: off (docs/10)
	CacheStatus   string // Cache-Status member name; "": "Weir"
	NoCacheStatus bool   // omit the Cache-Status header (T-27)
	Observer      Observer
	Logger        *slog.Logger
	Rand          func() float64 // [0,1), values outside clamped; must be safe for concurrent use; default rand.Float64 (math/rand/v2)
}

type KeyConfig struct {
	QueryDrop      []string // exact names or "prefix*"
	QueryKeep      []string // allowlist; empty means keep all
	QuerySort      bool
	NormalizePath  bool
	Headers        []string // canonicalized with http.CanonicalHeaderKey at New
	Cookies        []string
	Vary           VaryMode // VaryAuto (zero value) or VaryStrict
	VaryAllow      []string
	MaxVaryHeaders int      // 0: 8
	MaxVariants    int      // 0: 8
	AcceptEncoding []string // 0-len: ["gzip"]; lowercase tokens
}

type ForwardConfig struct {
	Mode           ForwardMode // ForwardStrict (zero value) or ForwardAll
	Allow          []string
	NoTraceHeaders bool // D29, FR-FWD-6
}

type BypassConfig struct {
	Cookies               []string
	Headers               []string
	ReportStrippedCookies time.Duration // FR-OBS-5; 0: 5m; negative disables
}

type StorableConfig struct {
	Statuses       []int // nil: default set
	MaxObjectBytes int64 // 0: 1 MiB
	StripSetCookie bool
	StreamTypes    []string // FR-STR-1: streamed like text/event-stream
}

type FreshnessConfig struct {
	Jitter                      float64 // 0: 0.10 unless NoJitter
	NoJitter                    bool
	JitterMinLifetime           time.Duration // 0: 10s
	EarlyRefreshBeta            float64       // 0: 1.0
	NoEarlyRefresh              bool
	HeuristicFraction           float64       // 0: 0.1
	NoHeuristic                 bool          // the Last-Modified heuristic gives 0 (FR-FRS-3)
	HeuristicMax                time.Duration // 0: 1h
	DefaultTTL                  time.Duration // 0: none
	DefaultStaleWhileRevalidate time.Duration // 0: none
	DefaultStaleIfError         time.Duration // 0: none
	Keep                        time.Duration // 0: 5m; applies only to entries with a validator
}

type CoalesceConfig struct {
	LeaderMaxAge    time.Duration // 0: min(10s, Timeouts.Origin)
	FollowerMaxWait time.Duration // 0: min(10s, Timeouts.Origin)
	HitForMissTTL   time.Duration // 0: 30s
}

type LimiterConfig struct {
	AdaptiveMax       int           // 0: off; above MaxConcurrent: ceiling of the adaptive limit (FR-LIM-8)
	MaxConcurrent     int           // 0: 64
	MaxQueue          int           // 0: 8192
	MaxQueueWait      time.Duration // 0: 5s
	MaxPerPartition   int           // 0: 16 (clamped to MaxConcurrent)
	PartitionHeadroom int           // 0: MaxPerPartition; >= MaxConcurrent: strict cap (FR-LIM-3)
	ReserveForeground int           // 0: MaxConcurrent/4 (at least 1 when MaxConcurrent >= 2)
	MaxPerHost        int           // 0: off (M14)
	MaxPerClient      int           // 0: off (FR-FAIR-4)
	MaxUpload         int           // D25; 0: MaxConcurrent/4, at least 1
}

type BreakerConfig struct {
	Window         time.Duration // 0: 10s (10 buckets)
	MinRequests    int           // 0: 20
	FailureRatio   float64       // 0: 0.5
	OpenFor        time.Duration // 0: 1s
	MaxOpenFor     time.Duration // 0: OpenFor (no doubling); at least OpenFor
	HalfOpenProbes int           // 0: 1
	CountStatus500 bool
	Disable        bool
	MinPartitions  int           // 0: 2; 1: off (FR-CB-2)
}

type NegativeConfig struct {
	TTL     time.Duration // 0: 2s
	Disable bool
}

type MissRateConfig struct {
	Window    time.Duration // 0: 10s
	TopK      int           // 0: 64
	MinMisses int           // 0: 500
	MinRatio  float64       // 0: 0.9; at most 1
	Throttle  bool
	Disable   bool
}

type CacheGroupsConfig struct{ Ignore bool } // zero value honors RFC 9875; Ignore switches off Cache-Group-Invalidation only
type ClientConfig struct{ HonorRevalidation bool }
type WarmConfig struct{ Concurrency int } // 0: min(4, MaxConcurrent-ReserveForeground); at most that

// Experiments (docs/10). On when Experiments or SigningKeys is non-empty.
type ExperimentsConfig struct {
	Cookie      string   // "": "weir_v"
	SigningKeys [][]byte // 1 to 4 keys of 32 to 256 bytes; first signs, all verify
	Header      string   // "": "Weir-Variant"; no '_'
	MaxActive   int      // 0: 4; at most 8
	Consent     ExperimentConsent
	Experiments []ExperimentConfig

	DownstreamKeysOnVariant bool // caches in front key on the variant: matched responses keep public, s-maxage and CDN-Cache-Control, except those setting the cookie (docs/10 E7)
}
type ExperimentConsent struct{ Cookie, Value string } // Value is one '&', '|' or ',' separated element of the cookie value; zero value: no gate (logs a warning at New)
type ExperimentConfig struct {
	Name, Salt, Winner, Host, Path string
	Variants                       []VariantConfig // the first is the control
}
type VariantConfig struct {
	Name   string
	Weight int
}

type TimeoutsConfig struct {
	Origin     time.Duration // 0: 30s
	Background time.Duration // 0: 30s
	Store      time.Duration // 0: 50ms (remote stores only, see §5.2)
	StreamIdle time.Duration // 0: 60s (D26, FR-TMO-2)
}

type LimitsConfig struct {
	MaxPathBytes        int // 0: 8192
	MaxQueryBytes       int // 0: 8192
	MaxQueryParams      int // 0: 256
	MaxKeyedHeaderBytes int // 0: 1024
	MaxGroups           int // 0: 32
	MaxGroupBytes       int // 0: 128
}
```

Note: the spec's `CacheGroups.Honor` default of true is expressed as a zero-value `Ignore` flag so the zero `Config` is correct. Every boolean in `Config` is written so that `false` is the default.

`New` copies the config, applies defaults, canonicalizes header names (and lowercases `Key.AcceptEncoding`), drops repeated names keeping the first, rejects header, cookie and coding names that are not RFC 9110 tokens (T-3, T-13), compiles query patterns, sorts nothing that the user ordered (for example `Key.Cookies` order is the forwarded order), and validates per FR-LCY-1. It returns `fmt.Errorf("%w: field %s: %s", ErrInvalidConfig, name, reason)`.

### 1.2 Request, Response, Purge, WarmStats

As in [01-technical-spec.md §4](01-technical-spec.md), plus:

```go
type Purge struct {
	Mode   PurgeMode // PurgeSoft (zero value) or PurgeHard
	All    bool
	URLs   []string  // absolute http(s) URLs; parsed and rewritten exactly like requests
	Origin string    // "scheme://host[:port]"; required when Groups is non-empty
	Groups []string
	Eager  bool      // M15: with PurgeHard, also delete matching records now (store.Scrubber)
}

type WarmStats struct{ Fetched, Skipped, NotStored, Failed int }

type EngineStats struct {
	Inflight     int // origin fetches holding limiter slots
	Queued       int // fetches waiting for a slot
	BreakerState BreakerState // Closed, HalfOpen, Open
	StoreBytes   int64 // -1 when the store does not implement Bytes() int64
}
```

`Purge` validates every URL with the same validator as `Serve` and returns `ErrInvalidRequest` for a bad one without writing any epoch. Purge is all-or-nothing at the validation stage; epoch writes are independent (a store failure mid-way returns the error and the epochs already written stay written, which errs toward purging).

### 1.3 Errors

```go
var (
	ErrInvalidConfig  = errors.New("weir: invalid config")
	ErrInvalidRequest = errors.New("weir: invalid request")
	ErrShed           = errors.New("weir: origin capacity exhausted")
	ErrCircuitOpen    = errors.New("weir: origin circuit open")
	ErrOriginTimeout  = errors.New("weir: origin timeout")
	ErrMustRevalidate = errors.New("weir: must-revalidate response could not be validated")
	ErrOnlyIfCached   = errors.New("weir: only-if-cached and no stored response")
	ErrRequestBody        = errors.New("weir: request body read failed")
	ErrRequestBodyTimeout = errors.New("weir: request body timed out")
	ErrOrigin         = errors.New("weir: origin error")
	ErrClosed         = errors.New("weir: engine closed")
	ErrUpgradeNotSupported = errors.New("weir: connect and protocol upgrades not supported") // FR-UPG-1
	ErrEagerUnsupported = errors.New("weir: store cannot scrub; epoch written, delete skipped") // M15
)

type RequestError struct{ Reason string } // Is(ErrInvalidRequest) == true
type OriginError struct{ Err error }       // Is(ErrOrigin) == true; Unwrap returns Err
```

`StatusCode`: `ErrInvalidRequest`, `ErrRequestBody` 400; `ErrRequestBodyTimeout` 408; `ErrUpgradeNotSupported` 501; `ErrShed`, `ErrCircuitOpen`, `ErrClosed` 503; `ErrOriginTimeout`, `ErrMustRevalidate`, `ErrOnlyIfCached`, `context.DeadlineExceeded` 504; `ErrOrigin` 502; `context.Canceled` 499 (the client is gone; adapters write the bare status and no body, for access logs); anything else 502. The outermost recognized error in the chain decides, in `errors.Is` walk order, and an `*OriginError` maps to 502 whatever it wraps. An origin that returns weir errors (another engine used as origin) or its own `context` errors (an `http.Client` timeout matches `context.DeadlineExceeded`) cannot turn an origin failure into 400, 499, 503 or 504, and its `RetryError` hint is not returned by `RetryAfter`. So `timeoutOrOrigin(err, ctx, tctx)` (§6.7) decides from the contexts, never from `err`. When `ctx` is done, it returns `ctx.Err()` unwrapped for direct and pass-through fetches, whose `ctx` is the request context, and `ErrClosed` for flights and background fetches, whose context ends only on `Close` (§6.4). Otherwise, when `context.Cause(tctx)` is `ErrOriginTimeout`, it returns `ErrOriginTimeout`. In every other case it returns `*OriginError{err}`. A waiter on a flight cut short by `Close` therefore gets 503, not 499.

```go
type RetryError struct {
	Err   error         // ErrShed or ErrCircuitOpen
	After time.Duration // RetryAfter rounds it up to whole seconds, never negative
}
```

The engine wraps shed errors with `After = MaxQueueWait` and circuit-open errors with the breaker's remaining open time. `RetryAfter(err)` returns `After` only when a `*RetryError` directly wraps the `ErrShed` or `ErrCircuitOpen` that decided `StatusCode` under the chain rule above. `errors.Is(err, ErrShed)` still works through `Unwrap`.

## 2. Package `store`

Full contract in [05-storage-interface-spec.md](05-storage-interface-spec.md). Types:

```go
type Key [32]byte
type Tag [32]byte

type Kind uint8
const (
	KindResponse Kind = iota + 1
	KindVarySpec
	KindHitForMiss
	KindNegative
)

type Flags uint16
const (
	FlagMustRevalidate Flags = 1 << iota
	FlagProxyRevalidate
	FlagNoCache     // unqualified or qualified, treated the same
	FlagSMaxAge
	FlagHeuristic
	FlagPublic
	FlagFromAuthorized // stored from a request that carried Authorization
)

type Entry struct {
	Kind         Kind
	StoredAt     time.Time // keeps its monotonic reading in process; the codec strips it (FR-FRS-8)

	// KindResponse
	Status              int
	Header              http.Header // immutable after Set
	Body                []byte      // immutable after Set
	RequestTime         time.Time
	ResponseTime        time.Time
	Date                time.Time
	CorrectedInitialAge time.Duration
	Lifetime            time.Duration // jittered
	SWR, SIE            time.Duration // effective windows, 0 when not permitted
	Flags               Flags
	ETag                string
	LastModified        time.Time // zero when absent
	FetchDuration       time.Duration
	VaryNames           []string  // canonical names this variant was keyed on; nil when no Vary
	Tags                []Tag     // [global, URI, path, groups...] in this order; storeGuard splits after URI (05 E-12)
	Owner               Tag       // origin tag; opaque to stores, used for per-owner quotas (M14)

	// KindVarySpec
	// VaryNames (shared field) plus:
	Variants []VariantRef // bounded by MaxVariants, copy-on-write

	// KindNegative
	// Status (shared field) plus:
	RetryAfter time.Duration

	// every kind
	Expires time.Time // absolute retention deadline; the store drops the record after this
}

type VariantRef struct {
	Key     Key
	Expires time.Time
}

type Epoch struct {
	At   time.Time
	Mode EpochMode // EpochSoft, EpochInvalid, EpochHard (ordered by severity)
}

type Info struct {
	Name   string
	Remote bool // true: the engine wraps calls in Timeouts.Store and the store breaker
}

type Store interface {
	Get(ctx context.Context, k Key) (*Entry, error)
	Set(ctx context.Context, k Key, e *Entry) error // retention is e.Expires
	Delete(ctx context.Context, k Key) error
	SetEpoch(ctx context.Context, t Tag, ep Epoch) error
	// NewestEpoch returns the most severe, then newest, epoch among tags whose
	// At >= since; ok=false when none qualifies.
	NewestEpoch(ctx context.Context, tags []Tag, since time.Time) (ep Epoch, ok bool, err error)
	Info() Info
	Close() error
}

var (
	ErrNotFound    = errors.New("store: not found")
	ErrUnavailable = errors.New("store: unavailable")
)
```

`Entry.Size()` returns `cap(Body) + header bytes + 320 for a non-empty header map + 48 per header name + 16 per header value + vary name bytes + 16 per vary name + 32 per tag + 56 per variant ref + 640` (fixed overhead) and is what byte-weighted stores account. The 640 and the 320 were measured (store/memory `TestSizeTracksHeap`): the Entry struct, the memory store's node and index slot, and a small header map's first group. With 256 and no map charge a 100-byte response held about 2.5 times its accounted bytes, so `MaxBytes` did not bound memory (NFR-3). The body counts by capacity, and the engine copies a body read from the origin to its exact size when more than an eighth of its buffer is spare. Header bytes are the name plus the value, for every value. The 48 and the 16 are what a header costs in memory beyond its bytes on a 64-bit platform (a map slot with the name's string header and the value slice header; one string header per value): without them a response made of thousands of one-byte values held about 16 times the memory it was charged (T-21). A typical entry with 15 header fields is charged about 1 KiB more than its bytes, so a response within 1 or 2 KiB of the store's largest record can be storable by the engine's rule (body plus header bytes) and still declined by the store. Vary specs have no body, so leaving out their names and refs would let up to `MaxVariants` refs per record go uncounted against the store's byte bound (NFR-3).

Tags are computed by `internal/keys`, except `TagGlobal`, which `store.TagGlobal()` defines so stores can recognize it (05 E-5) without importing `internal/keys`:

```
TagGlobal         = sha256("weir/tag/v1\x00global")
TagOrigin(o)      = sha256("weir/tag/v1\x01" + len-prefixed(o))
TagURI(o, p, q)   = sha256("weir/tag/v1\x02" + len-prefixed(o) + len-prefixed(p) + len-prefixed(q))
TagGroup(o, name) = sha256("weir/tag/v1\x03" + len-prefixed(o) + len-prefixed(name))
TagPath(o, p)     = sha256("weir/tag/v1\x04" + len-prefixed(o) + len-prefixed(PurgePath(p)))   // D-R10
```

`o` is `scheme://host[:port]` after host normalization (default port removed).

## 3. `internal/keys`

### 3.1 Classification

Deferred forward (v1.1). `Serve` calls `keys.ClassifyDeferred`, which leaves `Forwarded.Header` and `Unkeyed` unbuilt (`fwdPending`) for a cacheable request when the configuration keys no header, no cookie and no experiment. The primary key is then method, scheme, host, path and query, all set at classification, so the key does not depend on the header and INV-1 holds by construction; with anything keyed the key is read from the forward itself and the forward is built at once, as `Classify` does. `(*Classified).Forward` builds it with the same `forwardHeader` and the `Config` the value was classified with. Three places call it, all on the request's goroutine before the value is shared: `shared` (below, §6.2), the vary branch of `lookup`, and `AsRangePass`. `Classify` itself stays eager and is what `Warm`, `Purge` and invalidation use. `TestDeferredForwardEqualsClassify` and `FuzzDeferredForward` assert that deferring and then building equals classifying eagerly; `TestCacheableFetchAlwaysHasForward` fails if an origin-bound path skips the build.

```go
type Class uint8 // ClassCacheable, ClassPass

type Classified struct {
	Class      Class
	FwdReason  FwdReason // for ClassPass: FwdMethod or FwdBypass
	Head       bool      // client method was HEAD
	Range      bool      // request carried Range
	Authorized bool      // request carried Authorization
	Unsafe     bool      // unsafe or unknown method: invalidate on 2xx/3xx
	HasBody    bool      // the forwarded request carries a body (upload pool)
	Unkeyed    bool      // the forward carries an unkeyed Forward.Allow field, Cache-Control or Pragma, or ForwardAll (FR-STO-12, T-31)
	Forwarded  Request   // keys.Request, see note
	Primary    store.Key // zero for ClassPass
	URITag     store.Tag
	OriginTag  store.Tag
	Origin     string    // scheme://host[:port]
	Partition  string    // origin + path, truncated to 512 bytes
	PartitionH uint64    // maphash of Partition, per-process seed
	ReqCC      httpcc.RequestDirectives // no-store, only-if-cached; the rest only with HonorRevalidation (FR-SRV-8)
	ClientCond ClientConditionals
	RangeValue string // the single Range line, "" when absent or repeated (FR-RNG-1)
	HasIfRange bool   // request carried If-Range
	IfRange    string // its value, "" when repeated (never applies)
	rangeHdr, ifRange []string // client's Range and If-Range lines, only for AsRangePass (FR-SRV-5)
}

func (c *Classified) AsRangePass() *Classified // ClassPass copy whose forwarded header (cloned) adds Range and If-Range; method stays GET (FR-FWD-4)

type ClientConditionals struct {
	IfNoneMatch     []string  // entity-tags as sent, or just "*"; nil when absent, any element is malformed, or the lines exceed MaxKeyedHeaderBytes (bound, P5)
	IfModifiedSince time.Time // zero when absent, repeated or not an HTTP-date
}
```

A nil `Request.Header` is treated as empty. A header with any non-canonical key (`x-custom`, possible for library callers; net/http canonicalizes) is replaced, in a shallow copy of the request, by `keys.CanonicalHeader`, which merges duplicates canonical-first, the same function `Serve` applies to origin responses. Every keyed, Vary and hop-by-hop read uses canonical names, so without it a lowercase field would reach the origin under `ForwardAll` while the key read it as absent (INV-1, T-15). `internal/keys` cannot import `weir` (import cycle). It defines its own `Request` struct with the same fields, and the root package converts with a field copy. The copy is cheap (strings and a header map reference).

Classification order:

1. Detect `CONNECT` (any form) and `Connection: upgrade` with a `websocket` token in `Upgrade` (any other `Upgrade` value is ignored and the request served as a plain one) first and return `keys.ErrUpgrade`, which the root maps to `ErrUpgradeNotSupported` (FR-UPG-1, T-44); a CONNECT path is authority-form and would otherwise fail as `path`. Then validate per FR-VAL-1. Any failure returns `RequestError{Reason}` with reasons from a fixed list (`scheme`, `host`, `path`, `path-escape`, `query`, `query-params`, `method`).
2. Method: `GET`, `HEAD` are cacheable. `OPTIONS`, `TRACE` are safe but not cacheable: `ClassPass`, `FwdMethod`, no invalidation. Everything else (including lowercase `get`) is unsafe or unknown: `ClassPass`, `FwdMethod`, invalidation on 2xx/3xx.
3. Bypass: any `Bypass.Headers` present, or any `Bypass.Cookies` present in any `Cookie` line: `ClassPass`, `FwdBypass`. A cookie name matches any maximal run of token characters in a `Cookie` line that equals it ignoring ASCII case, with each valid `%XX` in the run read as the byte it encodes (FR-BYP-1, T-8), so no pair parsing is involved: one pass over the line bytes, times `len(Bypass.Cookies)` for the comparison. Unsafe methods keep `FwdMethod` from step 2.
4. Otherwise build the forwarded request and keys (§3.2 to §3.5).

For `ClassPass`, the forwarded request is the client request with hop-by-hop fields and any `Host` field removed (the host is `Forwarded.Host`), path and query untouched, body attached. No key is built except the URI tag (needed for invalidation). The URI tag is computed from the path and query after applying the same rewrite rules as cacheable requests (§3.4, and path normalization when enabled), even though the forwarded query stays untouched; otherwise `POST /p?utm_source=x` would invalidate a URI that no cached `GET` is stored under.

### 3.2 Canonical primary-key encoding

```
buf = "weir/key/v1"                 // domain separation and version
field(0x01, methodClass)            // "GET"
field(0x02, scheme)                 // lowercase
field(0x03, host)                   // normalized
field(0x04, path)                   // as forwarded
field(0x05, query)                  // as forwarded, may be empty
for each name in Key.Headers (config order):
    field(0x10, name); presence(0 or 1); if 1: field(0x11, normalizedValue)
for each name in Key.Cookies (config order):
    field(0x20, name); presence(0 or 1); if 1: field(0x21, value)
for each cookie left unmatched (a caller bug; see note):
    field(0x20, name); 0x01; field(0x21, value)
for each experiment dimension (config order, none when no experiment matches):
    field(0x30, experiment); field(0x31, variant)
Primary = sha256(buf)

field(tag, b) = tag byte, uvarint(len(b)), b
presence(p)   = 0x00 or 0x01
```

Because every variable-length field is length-prefixed and every field is tagged, the encoding is injective. Cookie values arrive in `Key.Cookies` order, so the encoder pairs them with names in one pass. A value it cannot pair is still keyed after the loop: the same values build the forwarded `Cookie` header, so a caller bug splits the cache instead of forwarding an unkeyed cookie (INV-1). A property test ([07-testing-strategy.md §4](07-testing-strategy.md)) generates random field tuples and asserts that distinct tuples produce distinct buffers.

Implementation uses a pooled `[]byte` builder (`sync.Pool` of `*[]byte`, reset length to 0) and `sha256.Sum256`. No `fmt`, no string concatenation.

### 3.3 Variant key

```
buf = "weir/variant/v1" + Primary[:]
for name in VaryNames (canonical form as http.CanonicalHeaderKey, sorted, deduplicated at spec creation):
    field(0x30, name); presence; if present: 0x31, uvarint(len(lines)), then each line length-prefixed (fwd.Header[name], as forwarded)
Variant = sha256(buf)
```

Values are keyed exactly as forwarded, with no whitespace or line normalization (FR-KEY-11): the forwarded request already carries the registered normal forms (`Accept-Encoding` bucket, keyed cookies), and any other field reaches the origin as received, so the key must not equate renderings the origin can tell apart. The line count is encoded so `["a", "b"]` and `["a,b"]` differ. Names are kept in canonical form rather than lowercased so the hit path reads `fwd.Header[name]` without converting each name. With no names the variant key is `Primary` itself.

### 3.4 Query rewrite

```
func rewriteQuery(raw string, cfg) string:
    if raw == "" and no rules: return ""
    segs := split(raw, '&')                // no decoding
    out := segs[:0]
    for s in segs:
        if s == "": continue
        name := s[:indexOrLen(s, '=')]
        if len(cfg.keep) > 0 && !cfg.keep.match(name): continue
        if cfg.drop.match(name): continue
        out = append(out, s)
    if cfg.sort: slices.SortStableFunc(out, bytes-compare)
    return join(out, '&')
```

Matching compares raw bytes. `utm_source` and `utm%5Fsource` are different names; the second is kept (and therefore keyed and forwarded), which is safe because the origin receives exactly what was keyed. The validator already rejected malformed percent escapes and control bytes, so the raw segments are safe to forward.

### 3.5 Forwarded headers (strict mode)

```
out := http.Header{}
copy if present: Authorization, Cache-Control, Pragma, traceparent, tracestate, X-Request-Id
for name in Forward.Allow: copy all lines if present
for name in Key.Headers: if v, ok := normalized(name); ok { out[name] = []string{v} } else { delete(out, name) }
delete hop-by-hop fields, fields named in Connection, Host, conditionals, Range, Content-Length, Expect and Trailer (an Allow entry cannot bring them back)
if v := cookieHeader(keyedCookies()); v != "": out["Cookie"] = []string{v}
filter trace fields (FR-FWD-6)
out["Accept-Encoding"] = []string{aeBucket}  // always, set last, e.g. "gzip" or "identity"
```

The `Key.Headers` values of the key (§3.2) are read back from `out` after it is complete, not from the client's lines. The key then holds what the origin sees by construction (INV-1), also for a keyed name that a later step rewrites (`Accept-Encoding` becomes the bucket, `Cookie` the keyed cookies), filters (trace fields) or deletes (hop-by-hop fields, `Range`); such a name costs at most a cache split, never an unkeyed value. Keyed names are written after the `Forward.Allow` copy so a name in both lists goes in its normalized form; `New` rejects that configuration, and any `Allow` or `Key.Headers` entry for which `keys.Unforwardable` is true (hop-by-hop fields, `Host`, the dropped fields, `Cookie`), so the operator learns the entry does nothing (FR-LCY-1). The deletions below stay as they are: `keys.Config` can be built without `New`, and a `Connection` option can name any field. `ForwardAll` applies the same `Key.Headers` step to its copy: normalization rewrites the request, never just the key (P2).

The generic normalizer (`normalizeHeader`, 01 §5.2.3) refuses lines over `MaxKeyedHeaderBytes` combined before it copies anything, so its buffer is at most twice that limit (P5), and its output normalizes to itself, which `FuzzForwardEqualsKey` checks by classifying the forwarded request again.

The hop-by-hop fields are RFC 9110 §7.6.1's list plus `HTTP2-Settings` (FR-UPG-1: a lone `h2c` upgrade is served as a plain request). `DropHopByHop` also serves stored and served responses, where dropping `HTTP2-Settings` is intended: it never belongs in a response.

`keyedCookies` scans every `Cookie` line once, so its cost is linear in the received header size, times `len(Key.Cookies)` for the name lookup, and the server's header limit bounds that size (P5; net/http defaults to 1 MiB). `MaxKeyedHeaderBytes` applies to the keyed pairs joined as `cookieHeader` writes them, not to the received lines (FR-VAL-3); over it, every keyed cookie is absent. The per-name state is two slices of `len(Key.Cookies)`.

`ForwardAll` copies all fields, then deletes hop-by-hop fields, the fields named in `Connection`, `Host`, `If-None-Match`, `If-Modified-Since`, `If-Match`, `If-Unmodified-Since`, `If-Range`, `Range`, and the body fields `Content-Length`, `Expect` and `Trailer` (the fetch has no body), filters trace fields, and sets `Accept-Encoding` to the bucket. The `Cookie` field stays as received.

Trace filtering drops `traceparent` and `tracestate` together unless there is exactly one `traceparent` line in version-00 form with lowercase hex and non-zero ids, drops `tracestate` when it has more than 32 lines, an empty line, `..`, lines over 512 bytes combined or a byte outside the FR-FWD-6 set (letters, digits and `-_.:/=+@,;*~!|`, `traceByte`), and drops `X-Request-Id` unless it is one non-empty line of at most 128 bytes from that set without `..`. With `NoTraceHeaders` all three go.

With experiments on (docs/10 §4 step 4), `forwardHeader` also removes the experiment cookie from the `Cookie` field (every mode, and pass-through requests) and replaces the variant header: every client spelling is deleted (case-folded, `_` read as `-`), then `exp=variant;exp2=variant` is set when an experiment matches. `keys.Config.Assign` receives the normalized host, the path and the Cookie lines and returns the dimensions plus an opaque decision, kept in `Classified.Decision` for the Set-Cookie step (P3-03).

The client conditionals (`If-None-Match`, `If-Modified-Since`) are parsed into `ClientConditionals` before being dropped, so the engine can answer 304 itself.

### 3.6 Accept-Encoding normalizer

```
func aeBucket(lines []string, supported []string) string:
    if len(lines) == 0: return "identity"
    // RFC 9110 §12.5.3 rule 1 would allow any coding here; FR-KEY normalizer picks identity
    // because clients that omit the header often cannot decode compressed bodies.
    q := map[string]float64{}; star := -1.0
    for each member in splitList(lines joined by ","):   // splitList trims OWS, drops empties
        coding, params := cutParams(member)
        coding = asciiLower(coding)
        if !isToken(coding): continue                     // malformed member skipped
        w, ok := parseQ(params)                           // default 1; qvalue grammar per RFC 9110 §12.4.2
        if !ok: continue
        if coding == "*": star = w; continue
        if _, seen := q[coding]; seen: continue           // first occurrence wins
        q[coding] = w
    best, bestQ := "identity", 0.0
    for c in supported:
        w, ok := q[c]; if !ok && star >= 0 { w, ok = star, true }
        if ok && w > bestQ { best, bestQ = c, w }
    return best
```

Total input size above `MaxKeyedHeaderBytes` returns `"identity"` without parsing. An empty header value (`Accept-Encoding:`) means no coding wanted, and the loop returns `identity`. The function never allocates more than one small map; a later optimization may replace it with a fixed array since `supported` is at most a handful of codings.

### 3.7 Host normalization and validation

Lowercase ASCII; reject any byte other than `a`–`z`, `0`–`9`, `.`, `-`, `:`, `[` and `]` after lowercasing (percent-encoded reg-names are rejected); split port; validate IPv6 literal with `net/netip.ParseAddr`; strip port equal to the scheme default; strip one trailing dot. Maximum 255 bytes before normalization. The port is 1–65535 in at most five decimal digits; an empty port is rejected and leading zeros are dropped (`:0443` becomes `:443`, then stripped for `https`). A bracketed literal must parse as IPv6 (`[1.2.3.4]` is rejected) and is rewritten to `netip.Addr.String()` form (`[0:0::1]` becomes `[::1]`). A name that still ends in a dot after the one strip (`a..`) is rejected, so normalization is idempotent and every accepted host has one spelling. `Validate` returns the normalized host; key and forwarded request both use it (P2).

## 4. `internal/httpcc`

### 4.1 Parsing

```go
type ResponseDirectives struct {
	MaxAge, SMaxAge, SWR, SIE   Seconds // Seconds{V int64; Set, Invalid bool}
	NoStore, NoCache, Private   bool
	Public, MustRevalidate      bool
	ProxyRevalidate, MustUnderstand bool
	Duplicates                  bool // a delta-seconds directive (max-age, s-maxage, SWR, SIE) repeated with different values (FR-FRS-2)
	Malformed                   bool // an unclosed quoted string, or an argument on public or must-revalidate; no Authorization permission (FR-STO-5)
}

func ParseResponse(h http.Header) ResponseDirectives
func ParseRequest(h http.Header) RequestDirectives // no-store, no-cache, max-age, min-fresh, max-stale, only-if-cached, plus Pragma: no-cache only when no Cache-Control line is present (RFC 9111 §5.4)
```

Parser rules: split on commas outside quoted strings (a quote opens only as the first byte of an argument; an unclosed quote rescans the rest of the line so a later `private` or `no-store` still counts); directive names compared case-insensitively; arguments accept token or quoted-string; unknown directives ignored (RFC 9111 §5.2.3); `delta-seconds` parse rejects signs and non-digits, clamps above 2147483648.

### 4.2 Lifetime, age, permissions

```go
// Config carries the defaulted FreshnessConfig fields httpcc reads; httpcc cannot import the root package.
type Config struct {
	HeuristicFraction      float64
	HeuristicMax           time.Duration
	DefaultTTL             time.Duration
	DefaultSWR, DefaultSIE time.Duration
}

func Lifetime(d ResponseDirectives, h http.Header, status int, respTime time.Time, cfg Config) (lt time.Duration, heuristic bool)
func CorrectedInitialAge(ageHdr string, reqTime, respTime time.Time) time.Duration // age_value + response_delay (FR-FRS-4); Date is not used
func CurrentAge(e *store.Entry, now time.Time) time.Duration
func Jitter(lt time.Duration, frac float64, min time.Duration, u float64) time.Duration
func StaleWindows(d ResponseDirectives, cfg Config) (swr, sie time.Duration)
```

`StaleWindows` implements FR-STL-1 to FR-STL-3: returns (0, 0) when `MustRevalidate`, `ProxyRevalidate` or `NoCache`; origin values when set (even with `s-maxage`); otherwise each operator default applies per directive, when the origin did not send that directive and `s-maxage` is absent (an origin `stale-if-error` alone still gets `DefaultStaleWhileRevalidate`, and the reverse).

`Lifetime` returns 0 when any of the four delta-seconds directives is invalid or duplicated (FR-FRS-2), and when `Expires` is invalid or repeated. Lifetimes and stale windows, operator defaults included, are clamped to [0, 2147483648 s]. HTTP-dates in a zone other than GMT (for example `PST` or `GMT-8` in the RFC 850 form) are invalid, because `http.ParseTime` resolves zone abbreviations against the host's TZ.

`Jitter` returns `lt` unchanged when `lt < min` or `frac == 0`, else `lt - time.Duration(float64(lt) * frac * u)`. Pure, so the distribution test drives it with a deterministic `u` sequence.

Retention (`Entry.Expires`): `StoredAt + (Lifetime - CorrectedInitialAge) + max(SWR, SIE) + (Keep if the entry has an ETag or Last-Modified, else 0)`, and at least `StoredAt + 1s` so a zero-lifetime entry with a validator can still be revalidated once. For hit-for-miss markers: `StoredAt + HitForMissTTL`. For negatives: `StoredAt + Negative.TTL`. For vary specs: the maximum `Expires` among its variants.

### 4.3 Entry evaluation

```go
type State uint8 // Fresh, StaleSWR, NeedsValidation, Unusable

func Evaluate(e *store.Entry, ep store.Epoch, epOK bool, now time.Time) (st State, staleness time.Duration, sieOK bool)
```

```
age := CurrentAge(e, now)
expiry := lifetime_eff                      // relative to generation
if epOK:
    switch ep.Mode:
    case EpochHard:    return Unusable
    case EpochInvalid: return NeedsValidation, sieOK=false
    case EpochSoft:    // stale as of the purge time, windows capped at original expiry
        purgeAge := age - max(now.Sub(ep.At), 0)   // the entry's age at purge time; an epoch timed ahead of now (05 E-7 rounding, §4.3 skew) counts as now
        expiry = min(expiry, purgeAge)
    default:           return Unusable      // zero or unknown mode fails closed (T-9)
staleness := age - expiry
if staleness < 0 && !e.Flags.Has(FlagNoCache): return Fresh
if e.Flags.Has(FlagNoCache): return NeedsValidation, sieOK=false
swrOK := staleness <= e.SWR (and e.SWR > 0)
sieOK  = staleness <= e.SIE (and e.SIE > 0)
if swrOK: return StaleSWR
return NeedsValidation
```

`SWR` and `SIE` are already zero for entries that forbid stale serving, so `must-revalidate` and friends need no special case here. The `must-revalidate` 504 rule is applied by the engine on fetch failure (§6.6).

## 5. `store/memory`

### 5.1 Engine-facing rules

Algorithm, sizing and invariants are specified in [05-storage-interface-spec.md §5](05-storage-interface-spec.md). The LLD rules that matter to the engine:

- `Get` returns the stored pointer. Callers never mutate it (P4). The conformance suite checks that the memory store never mutates an entry after `Set` either.
- `Info().Remote` is false, so the engine calls it with the request context directly and does not allocate a timeout context on the hit path.

### 5.2 Store guard (engine side)

```go
type storeGuard struct {
	s       store.Store
	remote  bool
	timeout time.Duration
	obs     Observer
	fails   atomic.Int32 // failure score; read without mu, so a healthy store's calls never lock
	mu      sync.Mutex
	openTil time.Time
	backoff time.Duration // 1s doubling to 30s
	probing bool          // a half-open probe was admitted and has not answered
	// pending invalidations (v1.3, D-R3): pmu, pend, floor, active, retryAt, spawn
}
```

`get`, `set`, `newestEpoch`, `setEpoch`: if the guard is open, return `ErrUnavailable` immediately. If `remote`, wrap the context with `Timeouts.Store` (`context.WithTimeoutCause`). Any error other than `ErrNotFound` is a failure (05 S-3), except when the caller's context ended before the guard's own deadline: a store then returns `ErrUnavailable` (S-2), but a client leaving says nothing about the store, and counting it would let disconnecting clients open the breaker. On a failure emit `EvStoreError` with the operation and add 2 to the score `fails` (capped at `storeBreakerScore`, 10); at 10, or when the half-open probe fails, open for `backoff`, double it and emit `EvStoreBreaker{open}`. A call already in flight that fails while the breaker is open neither reopens it nor doubles the backoff. When an open period has ended, `gate` lets the first call through as the probe and sets `openTil` to now plus `Timeouts.Store`, so the others are refused until the probe answers or that deadline passes (v1.3; before, every call went through and each waited the full timeout). The probe runs on `context.WithoutCancel` of its caller's context plus the store deadline, so a caller that leaves cannot use the probe up without a verdict. Calls counted only one way (`purgeEpoch`, `lock`, `held`, `scrub`) go through `enterNoProbe`: refused while open, never the probe. On success take 1 from the score, or, when the breaker had opened (the probe, or a call from before it opened finishing late), reset `fails`, `openTil` and `backoff` and emit `EvStoreBreaker{closed}`. `ErrNotFound` is a success for guard purposes.

`invalidateEpoch` is `setEpoch` for invalidations (FR-INV-1, FR-INV-2, v1.3, D-R3). A failed write goes into `pend` (tag to epoch, the more severe and newer kept), bounded by `pendingMax` (1 024). A new tag past the bound only raises `floor[mode]`, one time per epoch mode (so a dropped soft group epoch leaves a soft floor and stale windows survive; only a dropped invalid epoch forces validation), applied to every lookup of this engine, never cleared (entries fetched after it are unaffected) and never written to the store, and emits `EvStoreError{pending-overflow}`: written as a global epoch it would let one client flooding distinct URIs during a store blip invalidate every node's cache (T-29). The cost is that other nodes miss the overflowed invalidations; this node revalidates every entry older than the floor once. `newestEpoch` folds `pend` into the store's answer for the entry's tags, also when the store call failed (T-9 fails open only on what it does not know), and at most once per `pendingRetry` (1 s) starts `retryPending` through `goBackground`; a retry stops at its first failure and removes each written epoch unless a newer failure replaced it. `active` is set while `pend` or a floor is non-empty, so the hit path pays one atomic load while nothing is pending.

`purgeEpoch` is `setEpoch` for `Engine.Purge`: a failed write emits `EvStoreError` and is returned, but does not increment `fails`. The memory store refuses a new hard tag past `MaxHardEpochs` with `ErrUnavailable` (05 E-6); counted, five refusals in a retry loop would open the breaker, turn lookups into misses and refuse `Purge{All}`, the remedy E-6 names. A store that is really down is counted by the requests that find it so. A successful write resets `fails` like any other call. `scrub` (the eager half of `Purge`) runs under the caller's context, without the `Timeouts.Store` deadline (a keyspace scan of a remote store takes far longer than one key; v1.3, D-R4), and follows the same rule: a failure emits `EvStoreError{op: "scrub"}` and is returned, but is not counted, because a keyspace-wide scan is the call most likely to time out on a remote store and the epochs it follows already made the entries unreachable.

## 6. Engine internals (package `weir`)

### 6.1 Engine struct

```go
type Engine struct {
	cfg      Config        // defaults applied, immutable after New
	kcfg     keys.Config   // compiled key config
	sg       *storeGuard
	ownStore bool
	flights  *coalesce.Table
	lim      *limiter.Limiter
	cb       *breaker.Breaker // nil when disabled
	mr       *missrate.Tracker // nil when disabled
	obs      Observer
	log      *slog.Logger
	rnd      func() float64

	mu        sync.Mutex         // orders setting closed against wg.Add
	closed    atomic.Bool        // written under mu; read without it on the Serve path
	closeDone chan struct{}      // closed when the first Close finishes
	bgCtx     context.Context    // canceled after Close's grace period
	bgCancel  context.CancelFunc
	wg        sync.WaitGroup     // every engine-owned goroutine
}
```

Engine goroutines start only through `goBackground(f)`, which checks `closed` and calls `wg.Go` while holding `mu`. `Close` sets `closed` under `mu`, so once it starts waiting no `wg.Add` can follow; without the lock, a `goBackground` racing `Close` could panic the WaitGroup (Add concurrent with Wait) or start a goroutine after `Close` returned. `mu` is never held across a wait (P8). A second `Close` waits on `closeDone` or its own context.

### 6.2 Serve

Where the request's state lives (v1.1). `Serve` holds its `keys.Classified` in a local variable and the hit path only reads it, so the compiler keeps it on the stack. Every path that hands the request to the origin or to another goroutine (`pass`, `miss`, which is the part of `cacheable` after the lookup found nothing servable, and `background`) first calls `shared(c)`, which builds the forward and returns a heap copy; the address of `Serve`'s own value is never stored. The copy shares the maps and slices, which nothing writes after classification. A hit thereby allocates 608 B in 8 objects instead of 1 536 B in 12.

`fetchCoalesced` calls `storedMeanwhile` when it has created a flight: one more `lookup`, for in-process stores, not for a request that forced validation, and only when the record is still under the same key and is not the one the first lookup found. A fresh entry is published as the flight's result with `fromStore` set, and every waiter serves it as a hit (FR-COA-1).

```
func (e *Engine) Serve(ctx, req, origin):
    if e.closed.Load(): return nil, ErrClosed
    c, err := keys.Classify(req, &e.kcfg)
    if err != nil: e.emit(EvKeyRejected, reason); return nil, err
    if c.Class == ClassPass: return e.pass(ctx, c, origin)
    return e.cacheable(ctx, c, origin, 0)

func (e *Engine) cacheable(ctx, c, origin, attempt):
    now := time.Now()
    lk := e.lookup(ctx, c, now)      // §6.3

    if lk.entry != nil:
        st, _, sieOK := httpcc.Evaluate(lk.entry, lk.epoch, lk.epochOK, now)
        switch st:
        case Fresh:
            e.maybeEarlyRefresh(c, lk, origin, now)
            return e.fromEntry(c, lk.entry, now, hitInfo(lk.entry, now))
        case StaleSWR:
            e.backgroundRefresh(c, lk, origin)
            return e.fromEntry(c, lk.entry, now, staleInfo(StaleWhileRevalidate))
        }
        if st == Unusable: lk.entry = nil            // hard-purged: behave exactly like a miss
        // NeedsValidation falls through with lk.entry kept for conditional headers and SIE
    if c.ReqCC.OnlyIfCached: return nil, ErrOnlyIfCached
    if lk.negative != nil && !(lk.entry != nil && sieOK): return e.fromNegative(lk.negative)
    if c.Range: return e.pass(ctx, c.AsRangePass(), origin)   // FR-SRV-5: even with a stale entry (T-37); adds the client's Range and If-Range lines
    if lk.marker || c.Authorized || c.ReqCC.NoStore || attempt > 0 && lk.ck == prevCK:
        return e.fetchDirect(ctx, c, lk, origin)          // §6.5, no coalescing
    return e.fetchCoalesced(ctx, c, lk, origin, attempt)  // §6.4; prevCK is the previous attempt's coalescing key
```

With `Client.HonorRevalidation`, a request `no-cache`, `max-age=0` or `Pragma: no-cache` (only without `Cache-Control`) turns a `Fresh` or `StaleSWR` result into `NeedsValidation` before the switch.

### 6.3 Lookup

```
func (e *Engine) lookup(ctx, c, now) lookupResult:
    rec, err := e.sg.get(ctx, c.Primary)
    lk := lookupResult{ck: c.Primary, fwd: FwdURIMiss}
    if err != nil: return lk                          // ErrNotFound or ErrUnavailable: miss
    switch rec.Kind:
    case KindResponse:   lk.entry = rec
    case KindHitForMiss: lk.marker = true
    case KindNegative:   lk.negative = rec
    case KindVarySpec:
        vk := keys.VariantKey(c.Primary, rec.VaryNames, c.Forwarded.Header)
        lk.ck, lk.spec = vk, rec
        v, err := e.sg.get(ctx, vk)
        if err != nil: lk.fwd = FwdVaryMiss; return lk
        switch v.Kind { case KindResponse: lk.entry = v; case KindHitForMiss: lk.marker = true; case KindNegative: lk.negative = v }
    if lk.entry != nil:
        if lk.entry.Expires.Before(now): lk.entry = nil; return lk   // stores may return expired records lazily
        lk.epoch, lk.epochOK, _ = e.sg.newestEpoch(ctx, lk.entry.Tags, lk.entry.RequestTime)
        lk.hit = true
        lk.fwd = FwdStale                             // used only if we end up forwarding
    return lk
```

Epochs are compared against `RequestTime` (when the request that produced the entry was sent), not `StoredAt`. A fetch that started before a purge and finished after it would otherwise store pre-purge content that survives the purge. For a 304-freshened entry `RequestTime` is the time the validation request was sent, so a validation racing a purge also counts as purged, which errs toward purging.

Negative and marker records are also checked against `Expires`. Epoch lookup errors are treated as "no epoch": failing open here serves an entry that might be purged, which is preferable to turning a store outage into a miss storm; the event `EvStoreError{op: "epoch"}` makes it visible. This choice is recorded in [06-threat-model.md](06-threat-model.md) T-9.

### 6.4 Coalesced fetch

```
func (e *Engine) fetchCoalesced(ctx, c, lk, origin, attempt):
    f, created := e.flights.Join(lk.ck, time.Now(), e.cfg.Coalesce.LeaderMaxAge)
    if created:
        spec := e.fetchSpec(c, lk, classForeground)
        e.wg.Add(1); go func() { defer e.wg.Done(); e.runFlight(f, spec, origin) }()
    else:
        e.emit(EvCoalesceJoin)

    timer := time.NewTimer(e.cfg.Coalesce.FollowerMaxWait); defer timer.Stop()
    select:
    case <-f.Done():
        res := f.Result()
        if created && res.stream != nil:
            if f.ClaimStream(): return e.fromStream(c, res)   // oversized body, creator only
        if res.bgDropped: return e.cacheable(ctx, c, origin, attempt+1)   // joined a background flight that got no slot: fetch as foreground
        if res.err != nil: return e.onFetchError(c, lk, res)  // §6.6
        if created && res.entry != nil:
            return e.fromFetched(c, res, collapsed: false)     // the creator's own request was forwarded; storable or not
        if res.shareable && keys.VariantKey(c.Primary, res.entry.VaryNames, c.Forwarded.Header) == res.vk:   // res.vk: the creator's variant key
            return e.fromFetched(c, res, collapsed: true)
        return e.cacheable(ctx, c, origin, attempt+1)          // FR-COA-5; once: a second pass fetches directly
    case <-timer.C:
        if f.Done() is closed: use the result as above   // the flight published as the timer fired
        if lk.entry != nil && staleIfErrorOK(lk):
            if created: e.leaveFlight(f)
            return e.fromEntry(c, lk.entry, staleInfo(StaleCoalesceTimeout))
        if created: wait for f.Done() or ctx.Done() as above   // the creator keeps waiting on its own fetch
        // a follower keeps the flight until the flight's own bound has passed (FR-COA-4)
        timer.Reset(max(Timeouts.Origin, Timeouts.Background) + 2*Limiter.MaxQueueWait - FollowerMaxWait)
        on the second expiry: e.emit(EvCoalesceTimeout{direct}); return e.fetchDirect(ctx, c, lk, origin)
    case <-ctx.Done():
        if created: e.leaveFlight(f)
        return nil, ctx.Err()
```

`staleIfErrorOK(lk)` re-runs `Evaluate` at the current time and checks `sieOK`.

The timer covers the creator too, so it can serve stale under stale-if-error like any follower. Without a stale entry the creator does not fetch again: its fetch is the flight, already bounded by `Timeouts.Origin`, and the default `FollowerMaxWait` equals `Timeouts.Origin` whenever that is under 10 s, so a second fetch would start just as the first one times out and double the origin load of every slow request.

A follower without a stale entry does not fetch at `FollowerMaxWait` either (v1.1). The flight it waits on ends within `2 × Limiter.MaxQueueWait + Timeouts.Origin` (a wait for a half-open probe, a wait for a slot, the fetch) unless its origin ignores the context, so the follower waits that long, counted from when it joined, and fetches for itself only after that. A background flight's fetch is bounded by `Timeouts.Background`, and a follower cannot tell the two apart without a field on the flight, so it waits for the longer of the two timeouts (v1.3, CON-11). Before v1.1 it fetched at `FollowerMaxWait`: with the defaults, 100 requests for one key behind an origin that answered in 15 s made 16 fetches and shed 84 requests.

Across nodes (FR-COA-11, v1.2). `runFlight` calls `fetchStoredOnce`, which is `fetchStored` unless the store implements `store.Locker` (`storeGuard.locker`), the request does not force validation (`FwdRequest`), the fetch is not behind an over-size marker and holds no warm slot. It takes the lock for the coalescing key with `lockTTL` (3 s), which the store renews while it is held; on success it fetches and releases (deferred, so a panic or Goexit releases too). Otherwise `waitUnlocked` polls `Held` (10 ms doubling to 200 ms, timers, P8) and returns how the wait ended: released (look the key up), the flight's bound from its start (publish `ErrOriginTimeout`, T-19), the context ended, or a store error (fetch, T-9). After a release `storedByAnother` looks the key up: a fresh entry becomes a `fromStore` result under the variant key the lookup selected, a negative entry a `neg` result, anything else falls through to `fetchStored`. `fetchCoalesced` serves `neg` to every waiter with `fromNegative`, and `fromStore` to the creator as a hit (followers compare their variant key as for any shared entry). A `fromStore` entry that `purgedSince` finds purged makes `runFlight` fetch instead. `storeGuard.lock` and `held` go through the guard (deadline, breaker) but report only failures (`exitFailOnly`), with `EvStoreError` reason `lock`.

Shared over-size streams (FR-COA-10, v1.2). `fetchStored` marks an over-size response (`over` or `unbuffered`) `shareable` when `storability` passes with the body left out, and records its Vary names and tags. `runFlight` then wraps the live body in a `sharedStream` (share.go), unless an epoch newer than the request time applies to those tags, and publishes with `Flight.PublishCounted`, which hands the stream the number of requests counted on the flight: the creator, one per `Join`, less each `Leave` before the publish (`CreatorGone` leaves for background and warm creators; a background or warm request that joins instead of creating calls `Leave`, or releases after `Done`). Every counted request then either attaches (a reader from byte 0) or releases (a `HEAD`, another variant, a request that left: `leaveFlight`, `leaveAsFollower`); `Leave` after the publish returns the result so the request can release it. Nothing is dropped while a counted request has not attached. Readers pull under one mutex and `sync.Cond` (P8) from a ring of at most `window` (`MaxObjectBytes`) bytes: the reader that needs bytes past `end` reads the origin into it, at most `window` past the slowest reader. The ring starts at `shareRingMin` (64 KiB) on the first fill and doubles, re-laid out by offset modulo its length, when the bytes from `base` to `end` would not fit (`grow`), so it holds about what the readers are apart (v1.3, CON-2). The stream keeps the lowest reader offset `lo` and the count `atLo` of readers there; a reader that leaves `lo` decrements it and only the last one scans the readers (`findLo`), so readers that move together cost O(1) each, and a `Read` broadcasts only when `lo` moved, which is the only change a reader waiting on a full ring can use (v1.3, PERF-3: before, every `Read` scanned every reader and woke every waiter; `BenchmarkSharedStreamReaders` with 512 readers of 4 MiB went from 1.35 s to 0.14 s). A reader that finds the ring full waits; the time spent so adds up in `waited`, and when it reaches `shareLagGrace` (1 s) every reader with an offset below `end − window/2` is moved off and `waited` starts again: they held the ring full together, and moving off only the lowest offset cost a grace per distinct offset (v1.3, CON-8). The decision runs in the waiting reader's `Read`; the one timer only broadcasts, so no goroutine of the stream's acts after `Close`. A moved-off reader calls `resume(c, off)` (`Engine.resumer`), with `c` its own request, so the fetch is charged to that client's partition, host and breaker partition and not the creator's: a range pass-through from `off` with `If-Range` and the one strong `ETag` (`keys.AsResume`), through `fetch` (P3), accepted only as a 206 whose `Content-Range` starts at `off`; with no `bytes` token in `Accept-Ranges`, no strong `ETag` or more than one, it is cut off with `errSharedTooSlow`. The reader keeps its own request context (`attach(ctx, c)`): it is that request's response body, so it never outlives the request. `resume(ctx, c, off)` runs the fetch on an engine goroutine (`goBackground`, so none starts after `Close`) under a child of that context, cancelled also by `Close`, and waits for its result; the client leaving ends the wait. A failed resume sets `failed`, and later reads return `errSharedTooSlow` with no second fetch (v1.3, CON-13). A `Close` of the reader that runs while the fetch is on its way leaves `resumeOwn` to close the body that arrives. Followers get `storedHeader` of the fetch's header, the creator the header itself (FR-STO-6). The origin body closes when no reader and no pending request remains. Bounds (P5): one stream per live over-size flight result, a ring of at most `window` bytes each, readers bounded by the flight's waiters, themselves bounded by the limiter queue (`MaxQueue`).

Before publishing, `runFlight` checks the built entry against epochs newer than its `RequestTime` (FR-PRG-7). If one applies, the entry is not shared: a follower may have arrived after the purge, and every follower arrived before `Publish`, so one check covers them all. The creator still gets its own response. If the origin calls `runtime.Goexit`, the flight publishes an `*OriginError` instead of leaving its waiters blocked.

`runFlight`:

```
func (e *Engine) runFlight(f, spec, origin):
    // Values (for example a Caddy replacer) come from the creator's request
    // context; cancellation comes only from Close. No requester can cancel it.
    ctx, cancel := context.WithCancel(context.WithoutCancel(spec.reqCtx))
    stop := context.AfterFunc(e.bgCtx, cancel)
    defer stop(); defer cancel()
    res := e.fetch(ctx, spec, origin)   // §6.7; the fetch adds the origin timeout
    f.Publish(res)                          // closes Done, removes the table entry if still current
    if res.stream != nil && f.CreatorIsGone() && f.AbandonStream(): res.stream.Close()
```

Stream hand-off uses one atomic state on the flight (`unclaimed`, `claimed`, `abandoned`). `ClaimStream` and `AbandonStream` both CAS from `unclaimed`; exactly one wins, so the stream is closed exactly once and never leaked, whichever of the creator and the flight goroutine finishes first.

The creator can give up (timer or `ctx`) after `runFlight` published and checked `CreatorIsGone`, but before the creator marked itself gone. `CreatorGone` therefore reports whether the flight had already published, and the creator closes the stream in that case:

```
func (e *Engine) leaveFlight(f):
    if f.CreatorGone():                      // published before we left; runFlight may have missed us
        if res := f.Result(); res.stream != nil && f.AbandonStream(): res.stream.Close()
```

`Publish` stores `published`, and `runFlight` loads `creatorGone` (through `CreatorIsGone`) only after `Publish` returns. `CreatorGone` stores `creatorGone` before loading `published`. Go atomics are sequentially consistent, so at least one side sees both flags; the CAS keeps the close single.

### 6.5 Direct fetch

`fetchDirect` runs `e.fetch` on the request goroutine with `ctx` (plus the origin timeout). Used for markers, authorized-request misses, requests with a `no-store` directive (their response is never shared, so leading a flight would make followers wait and then refetch; T-31), the second attempt after a non-reusable flight result, and follower timeouts. The result is stored if storable, exactly like a flight's. It never creates a flight, so it never blocks anyone else.

### 6.6 Fetch failure handling

```
func (e *Engine) onFetchError(c, lk, res):
    if lk.entry != nil:
        st, _, sieOK := Evaluate(lk.entry, lk.epoch, lk.epochOK, time.Now())
        if sieOK: return e.fromEntry(c, lk.entry, staleInfo(res.staleReason()))
        if lk.entry.Flags.Has(FlagMustRevalidate|FlagProxyRevalidate) && res.resp == nil:
            return nil, ErrMustRevalidate
    if res.resp != nil: return e.passResponse(c, res)   // origin's 5xx: fresh reader over res.respBody per waiter
    return nil, res.err                                 // ErrOrigin, ErrOriginTimeout, ErrShed, ErrCircuitOpen
```

The epoch is read again before `Evaluate` (`staleNow`, v1.3, D-R5; a read error keeps the lookup's): a request's fetch can run a whole origin timeout after its lookup, and a hard purge in between must not be undone by its fallback (FR-PRG-7). `staleOnTimeout` does the same.

`res.staleReason()` maps: shed to `StaleShed`, breaker open to `StaleCircuitOpen`, everything else to `StaleIfError`.

A 500 response goes through the same function: it is an error condition for stale serving (RFC 5861) but not an origin-health failure, so it never writes a negative entry.

The negative entry is written by `fetchStored`, right after `fetch` returns and before the flight publishes, so a flight writes it once for all its waiters (FR-NEG-1, FR-NEG-4, T-17, T-31):

```
func (e *Engine) setNegative(ctx, sp, res):
    if Negative.Disable || sp.class != Foreground || sp.lk.entry != nil ||
       c.Authorized || c.ReqCC.NoStore || c.Unkeyed || c.Range: return
    st := healthStatus(ctx, res)   // 502/504 from ErrOrigin/ErrOriginTimeout, or the 502/503/504 response; 0 otherwise or when ctx ended
    if st == 0: return
    e.setUnlessResponse(ctx, c.Primary, sp.purged,
        Entry{Kind: KindNegative, Status: st, RetryAfter: parsed Retry-After (whole seconds), Expires: now + Negative.TTL})
```

`setUnlessResponse` is the marker write's guard (§6.7): it re-reads the key and never replaces a live response other than the one its caller names (§6.7; for a negative entry, the hard-purged response this request found). `lookup` returns a live negative record as `lk.neg`; `cacheable` serves it before the only-if-cached and Range checks with `fromNegative`: the status, the recorded `Retry-After` less the entry's age (rounded up; omitted once it has passed), an empty body, `Cache-Status: Weir; hit; ttl=<remaining>; detail=negative`, and `EvNegativeServed`.

### 6.7 The fetch function (P3)

This is the only caller of `Origin.Fetch`.

```go
type fetchSpec struct {
	class     limiter.Class // Foreground, Background, Warm
	permit    *limiter.Permit // Warm: a slot acquired before the flight was joined; fetch releases it
	partition uint64        // keys.Classified.PartitionH
	fwd       keys.Request  // forwarded request (GET for HEAD clients)
	prior     *store.Entry  // for conditional headers and 304 merge; may be nil
	c         *keys.Classified
	ck        store.Key
	spec      *store.Entry  // current vary spec, may be nil
	streaming bool          // pass-through: do not buffer, release slot at headers
	reqCtx    context.Context // creator's request context, used for values only in flights
}

type fetchResult struct {
	resp      *Response     // pass-through (streamed, single consumer) or 5xx head to pass through
	respBody  []byte        // buffered body of a 5xx; each waiter gets its own reader
	entry     *store.Entry  // built entry when storable or shareable
	shareable bool
	stored    bool
	stream    io.ReadCloser // oversized body continuation (creator only)
	err       error
	bgDropped bool          // background class found no slot; foreground waiters must retry, not fail
	originHealthFailure bool
	fwdStatus int
}
```

```
func (e *Engine) fetch(ctx, s, origin) fetchResult:
    probe, err := e.breakerAdmit(...)       // ErrCircuitOpen when open; waits for a half-open probe, see §8.3
    if err: return errResult(ErrCircuitOpen)
    pool := e.lim; if s.hasBody: pool = e.upl   // FR-LIM-7, T-39
    permit, err := pool.Acquire(ctx, s.class, s.partition)
    if err: e.cb.Cancel(probe); return errResult(ErrShed, bgDropped: s.class == Background)
    released := false
    release := func() { if !released { released = true; permit.Release() } }
    defer release()

    tctx, cancelCause := context.WithCancelCause(ctx)   // ctx: request ctx for direct/pass, detached ctx for flights
    deadline := time.AfterFunc(timeoutFor(s.class), func() { cancelCause(ErrOriginTimeout) })   // the cause tells the origin timeout from the caller's deadline
    defer { deadline.Stop(); cancelCause(nil) }   // not deferred for streaming; see below
    req := toWeirRequest(s.fwd); addConditionals(req, s.prior)
    t0 := time.Now()
    resp, err := safeFetch(origin, tctx, req)      // recovers panics into *OriginError; (nil, nil) and statuses outside 200..999 (1xx, and what net/http would reject) become *OriginError; nil Header becomes empty, nil Body becomes http.NoBody
    outcome := classify(resp, err, tctx)            // success | gateway failure | other
    e.cb.Record(probe, outcome)                     // a buffered fetch records after its body instead (§8.3)

    if err != nil: return errResult(timeoutOrOrigin(err, ctx, tctx), originHealth: true)   // §1.3
    recv := clone(resp.Header) if it has Connection    // decisions read recv: storability, buildEntry (Age, Date), isEventStream, invalidate (FR-FWD-7, T-8); a 304's is freshened too
    resp.Header = clone(resp.Header); dropHopByHop(resp.Header)   // FR-FWD-7: every path below, streams included
    if s.streaming:
        release()                            // slot released at headers (FR-LIM-1)
        deadline.Stop()                      // FR-TMO-2: no total deadline on a stream
        resp.Body = newIdleBody(tctx, resp.Body, cancelCause, StreamIdle)
        return fetchResult{resp: resp}
    if resp.StatusCode == 304 && s.prior != nil:
        drain(resp.Body)
        if strongETagMismatch(resp, s.prior):         // RFC 9111 §4.3.4: must not update
            retry once without conditionals under the same permit and continue below with that response
        ent := freshen(s.prior, resp, t0, time.Now(), e.rnd)   // 304 fields replace stored ones except Content-Length, Content-Encoding, Content-Type (FR-SRV-3)
        e.store(s, ent)
        return fetchResult{entry: ent, shareable: true, stored: ..., fwdStatus: 304}
    body, over, rerr := readUpTo(resp.Body, e.cfg.Storable.MaxObjectBytes)
    if rerr != nil: return errResult(ErrOrigin, originHealth: true)   // truncated body is never stored
    if over:
        deadline.Stop()
        return fetchResult{resp: resp, stream: newIdleBody(tctx, multiReader(body, resp.Body), cancelCause, StreamIdle)} // cancel deferred to stream close
    if isGatewayFailure(resp.StatusCode) || resp.StatusCode == 500:
        return fetchResult{resp: headOnly(resp), respBody: body, err: statusErr, originHealthFailure: gateway}
    decision := storability(s, resp, body)    // FR-STO-1..10
    ent := buildEntry(s, resp, body, t0, time.Now(), decision, e.rnd)
    if decision.ok: e.store(s, ent)
    else if s.prior == nil && decision.responseDriven:
        e.setUnlessResponse(s.ck, marker) // FR-STO-12, T-31: storability clears responseDriven under Authorized, request no-store or Unkeyed
    return fetchResult{entry: ent, shareable: decision.ok, stored: ...}
```

Both stream paths stop the origin deadline at headers and hand the context to `idleBody`, which cancels it on `Close` or after a `Read` makes no progress for `StreamIdle` (§14); the deferred cancel is skipped on those paths.

`e.store(s, ent)` first reads the record currently at the target key; if it is a response whose `Date` (then `ResponseTime`) is later than the new entry's, the write is skipped, so a slow, aged flight finishing late never replaces a newer response (RFC 9111 §4: the most recent response wins). The record the request itself found at lookup is exempt: it was already judged stale or unusable, and an origin whose clock once ran ahead would otherwise pin a purged or invalidated entry until it expires. A record past its `Expires` that a store still returns lazily is exempt too. The read-then-write is not atomic; the race window can only let an older response win when two writes land within the same store round trip, and the next refresh corrects it. It then writes the variant entry first, then the vary spec (or the entry under the primary key when there is no `Vary`), so a concurrent reader that finds the spec usually finds the variant. When the response's `Vary` differs from the stored spec, the new spec replaces it and older variants age out.

`fetchStored` brackets its work with `FetchBegin(c.Primary)` and `FetchEnd` on the store when it implements `store.FetchTracker` (05 §1): a count per primary key of the fetches that may still store under it, bounded by the fetches in progress (P5). It lives in the store, not the engine, because engines can share a store (the Caddy adapter's pool) and one engine's fetch must be visible to an unsafe request another serves. `invalidate` reads it through `needsEpoch` (§7): the count is by primary key, not coalescing key, because a variant's flight is keyed by the variant key while the question is about the URI.

Marker and negative writes share `setUnlessResponse`, a read-before-write: they skip the write when the current record at the key is a response that has not passed its `Expires` (an expired one a store returns lazily is a miss to `lookup`), so a marker or negative entry never replaces a response that a concurrent fetch just stored. The one response it may replace is named by the caller and matched by request and response time, so a store that decodes a copy per `Get` matches too: the hard-purged response the request found, and, for the marker of a full response that is not storable, the response the request found (`fetchSpec.found`), which that full response supersedes (FR-STO-12). A 304 whose merged headers fail storability and a 5xx name no response, so the stored one stays. An over-size body (`res.over`) writes its marker with `Status` 413, which `lookup` reads as `lookupResult.oversize`: `fetchStored` then calls `fetch` unbuffered, the response streams, and nothing is stored until the marker has expired. An engine that does not know the status reads the marker as any other. `fetch` skips the buffered read when one `Content-Length` line of digits is above `MaxObjectBytes`. A live vary spec is kept the same way, since a record at the primary key would hide every variant. Both are written under the lookup's key (`lk.ck`), the variant key when a spec exists.

`fromStream` for a `HEAD` client closes the stream immediately and returns headers only; the origin transfer is canceled rather than downloaded for nothing.

Adapters must not write into header value slices in place (`h[k][0] = v`); `Set`, `Add` and `Del` are safe (§6.10).

When the vary spec already lists `MaxVariants` live variants and the new variant is not among them, the entry is not stored (`EvVaryOverflow`). With a store that implements `store.VarySetter` (05 V-1) the spec write is a compare-and-set: the engine reads the spec, builds the next one, and swaps it in only if the record is unchanged, retrying up to 16 times, so concurrent writers never lose each other's references and `MaxVariants` holds. The variant record is written before the first swap; a writer whose variant ends up unlisted (the spec is full, a store call failed, or 16 swaps were lost in a row) deletes it again, best effort, so normally nothing is reachable by variant key that the spec does not list. The delete can race a concurrent writer of the same variant that has just listed it; the spec then holds a ref without a record, which the reclaim path frees, and one request misses. If the delete itself fails, the variant is served until it expires. A store without the capability keeps plain read-modify-write: concurrent writers of different variants can then exceed `MaxVariants`, bounded by `MaxPerPartition` because all writers for one URI share a partition. The mechanism is a capability, not a field on `Entry` (P25-05): the codec and the entry layout stay as they are.

### 6.8 Background refresh and early refresh

```
func (e *Engine) backgroundRefresh(c, lk, origin):
    if e.closed.Load(): return
    f, created := e.flights.Join(lk.ck, time.Now(), e.cfg.Coalesce.LeaderMaxAge)
    if !created: return                       // someone is already fetching this key
    f.CreatorGone()                           // no requester will claim an oversized stream; runFlight closes it
    spec := e.fetchSpec(c, lk, classBackground)
    e.wg.Add(1)
    go func() { defer e.wg.Done(); e.runFlight(f, spec, origin) }()
```

Owed refreshes (v1.2, FR-LIM-4): a stale-while-revalidate hit calls `owedRefresh` in background.go, not `backgroundRefresh`. It records the key in `e.owed` (one waiting refresh per key), and on an engine goroutine takes a slot with the limiter's `Refresh` class under a one-minute deadline, looks the entry up again, and only then joins a flight and runs the fetch with the slot it holds (`fetchSpec.permit`), exactly as a warm fetch does (§6.8, FR-WRM-1). So no flight exists while it waits. `e.owed` holds at most the refreshes waiting or running: `MaxQueue` in the limiter's backlog, `MaxConcurrent` in flight, and those between the map and the limiter. Early refreshes and range fills keep the path below. While the breaker refuses the entry's partition (`cb.Blocked`, state `Open` before `openUntil`, in scope), `owedRefresh` drops at once with `EvRefreshDropped` reason `circuit-open`, so a stale hit during an outage costs no goroutine and no limiter wait; the bound on retries is the open period itself (v1.3, CON-9). The goroutine recovers a panic (`recoverBackground`, logged at error level) and releases its slot in a `defer`, as the warm worker does (NFR-2).

The limiter's `Background` class never queues: `Acquire(ctx, Background, part)` returns `ErrShed` at once when no slot is free outside the reserve. If it fails, `fetch` returns `ErrShed` with `bgDropped` set, the flight publishes that result, and nothing else happens (`EvRefreshDropped`). Foreground requests that joined this flight in the meantime see `bgDropped` and re-enter lookup as a direct foreground fetch (they may queue), rather than being shed by a rule meant only for background work.

`maybeEarlyRefresh` draws `u := 1 - e.rnd()` (so `u` is in (0, 1]) and calls `backgroundRefresh` when `-float64(Δ) * beta * math.Log(u) >= float64(remaining)`. It returns first when `NoEarlyRefresh` is set, when the entry's (jittered) lifetime is below `JitterMinLifetime`, and for the requests that never lead a flight in `cacheable`: one carrying `Authorization` or `no-store`. Their forwarded request would put one client's credentials, or a request that refused storage, behind a refresh of a shared entry (T-8, T-31). A `StaleSWR` entry found by such a request is turned into `NeedsValidation` in `cacheable` (decision D-R2) and validated in the foreground, unless the request carries `only-if-cached`, which is served the stale entry without a refresh.

### 6.8a Warm

`Warm` (warm.go) feeds `reqs` from the caller's goroutine to `Warm.Concurrency` workers started with `goBackground`. Their context is the caller's, canceled also when `bgCtx` is (Close after its grace period). Workers `select` on that context as well as the work channel, so a caller's iterator that never yields again cannot hold `Close` (FR-LCY-2). Once `closed` is set, a worker takes no new request and signals the feed loop to stop; fetches already running finish within Close's grace, requests never tried are not counted, and `Warm` returns `ErrClosed`. Each worker classifies, looks up and evaluates like `cacheable`, then:

- pass-class, `Range` and `only-if-cached` requests are not sent and count as `NotStored`; classification errors count as `Failed` (with `EvKeyRejected`);
- a fresh entry counts as `Skipped`; `no-cache` and `max-age=0` do not force validation here;
- otherwise the worker acquires a `Warm` slot first (§8.2: no reserve, waits on ctx only; `queue-full` sheds with `EvShed` and counts `Failed`). Only then does it join a flight, so a queued warm fetch never holds a flight that foreground requests would join and wait `FollowerMaxWait` on. With the slot held it looks up again (`warmSpec`): live traffic may have stored the key during the wait, which then counts as `Skipped` with nothing sent.
- A flight already running: the worker releases the slot and waits for that flight; stored counts as `Skipped`, not stored as `NotStored`, an error as `Failed`. A flight published with `bgDropped` (another warm caller left) is retried once from the Acquire; two dropped in a row count `Failed`.
- A created flight, or for the requests `cacheable` never lets lead one (`Authorization`, `no-store`, a marker) a `coalesce.NewFlight()` outside the table: marked creator-gone, `fetchSpec.permit` carries the slot into `fetch`, and `runFlight` runs on its own engine goroutine with the warm context as both cancellation and values. Its recovery turns an origin panic or `Goexit` into a published error (NFR-2); the worker waits on `Done`.

Queue places: each `Warm` call has at most `Warm.Concurrency` waiters queued, and `New` keeps that at or below `MaxConcurrent − ReserveForeground` (FR-LCY-1). Warm waiters have no `MaxWait`, so concurrent `Warm` calls each take up to that many of the `MaxQueue` places foreground requests share; callers should run one at a time.

A warm flight that ends because its context did publishes `bgDropped`, so foreground followers fetch for themselves as in §6.8. The outcome is `Fetched` when the response was stored, `NotStored` when not, `Failed` on error; a request the caller left mid-fetch is not counted.

### 6.9 Pass-through

```
func (e *Engine) pass(ctx, c, origin):
    res := e.fetch(ctx, fetchSpec{class: Foreground, partition: c.PartitionH, fwd: c.Forwarded, streaming: true}, origin)
    if res.err != nil: return nil, res.err
    if c.Unsafe && res.resp.StatusCode < 400: e.invalidate(ctx, c, res.resp)   // §7
    res.resp.Cache = CacheInfo{Fwd: c.FwdReason, FwdStatus: res.resp.StatusCode}
    return res.resp, nil
```

### 6.10 Building responses

`fromEntry` clones the stored header map shallowly (a new map whose value slices are shared). This is safe only because `buildEntry` and `freshen` store every header value slice clipped with `slices.Clip`, so `len == cap` and a caller's `Header.Add` (which appends) always reallocates instead of writing into the stored backing array. `Header.Set` and `Del` replace or remove the map entry and never touch the shared slice. A test (`TestServedHeaderMutationDoesNotLeak`) mutates a served response's headers every way `http.Header` allows and asserts the next hit is unchanged. After cloning, `fromEntry` sets `Age`, appends `Cache-Status`, evaluates client conditionals (FR-SRV-2) and returns either a 304 with no body, a 206 whose body is `entry.Body[start:end+1]` with `Content-Range` and `Content-Length` (§13.1), a 416 built from the 304 header subset plus `Age` and `Content-Range: bytes */len`, or the status with `io.NopCloser(bytes.NewReader(entry.Body))`. For `HEAD` the body is `http.NoBody`. Header cloning is the main allocation on the hit path; it is required because adapters may add headers to the response. `respond` (the creator and the direct fetch) also goes through `fromEntry` when `fr.entry` is set and the client's `If-None-Match` or `If-Modified-Since` precondition leads to a 304, so a revalidated or just-stored entry answers like a hit (FR-SRV-2). A hit with `Range` and a matching `If-None-Match` also answers 304 (RFC 9110 §13.2.2 evaluates it before `Range`); on a miss `Range` takes the pass-through first, which drops the client's preconditions (FR-FWD-1), so `respond` never sees it.

## 7. Purge and invalidation

`invalidate` (unsafe methods, FR-INV-1) reads the epoch time first, then asks `needsEpoch(primary)` for the target and for each same-origin `Location` and `Content-Location` URI, each classified as the `GET` it would be stored under. `needsEpoch` answers true unless `exactInvalidation` holds (a store in this process with `store.FetchTracker`, no `Key.Headers`, no `Key.Cookies`, no experiment: set once in `New`), `FetchInProgress(primary)` is false and `Get(primary)` is `ErrNotFound`. Why the skip loses no invalidation: a fetch sent at or before the epoch time called `FetchBegin` before it was sent, so it is either still counted, or it has ended and what it stored is visible to the `Get`; a fetch sent later is outside the epoch (FR-PRG-7). A vary spec, a marker and a negative entry are records, so they write the epoch. And nothing servable hides behind an empty primary key: `lookup` serves a response under a variant key only while the spec at the primary key lists it (`lists`), so a variant whose spec was evicted or replaced is a miss. Both halves were added after review: the count was first per engine, which two engines on one store defeat, and an orphaned variant was first still served.

```
func (e *Engine) Purge(ctx, p):
    tags := []
    if p.All: tags += TagGlobal
    for u in p.URLs: c := e.classifyURL(u) (validation errors abort); tags += c.URITag
        if c.TagQuery == "": tags += c.PathTag   // D-R10: every spelling and query of the path
    if p.Eager and p.Mode != PurgeHard: return RequestError{"purge-eager"}   // FR-PRG-8
    if len(p.Groups) > 0 or p.Origin != "":
        if p.Origin == "": return RequestError{"purge-origin"}
        o := e.classifyURL(p.Origin, origin only).Origin   // anything but scheme://host[:port] aborts
        for g in p.Groups: tags += TagGroup(o, g)
    mode := EpochSoft; if p.Mode == PurgeHard: mode = EpochHard
    at := time.Now()
    for t in tags: if err := e.sg.setEpoch(ctx, t, Epoch{at, mode}); err != nil { return err }
    e.emit(EvPurge{...})

func (e *Engine) invalidate(ctx, c, resp):
    tags := [c.URITag]
    for h in [Location, Content-Location]:
        if u, ok := resolveSameOrigin(c, resp.Header.Get(h)); ok: tags += TagURI(u)   // u validated and query-rewritten like a request; invalid values are ignored
    write EpochInvalid for each tag so far                // RFC 9111 §4.4
    emit EvPurge{invalid}
    if !e.cfg.CacheGroups.Ignore:
        groups, err := groupList(resp.Header["Cache-Group-Invalidation"])   // parsed under Limits, sorted, deduped
        if err != nil: warn once per engine; emit EvPurge{group-invalid}; return
        for g in groups: write EpochSoft for TagGroup(c.Origin, g)          // FR-INV-2, T-28
        if len(groups) > 0: emit EvPurge{group, Status: len(groups)}
```

`NewestEpoch` returns the most severe mode among epochs newer than the entry, so a soft purge after a hard purge never resurrects the hard-purged entry.

`classifyURL` (purge.go) cuts the URL at `://`, the first `/` or `?`, and the `?` by hand, then runs `keys.Classify` on a GET for it. It does not use `net/url`, which re-escapes path bytes such as `|` and `"` that a request keeps as sent, so the purge tag would differ from the entry's. Userinfo and fragments are not stripped: `@` in the host and `#` anywhere fail request validation, while `@` in a path or query is kept, as in a request. An empty path is `/`, and the scheme is lowercased. `Origin` is validated whenever it is set, with or without `Groups`. Rejections are a `RequestError` with reason `purge-mode`, `purge-eager`, `purge-origin`, `purge-group`, `purge-url` (no `://`) or the request validation reason of the URL; a URL error also carries the URL's index, never its text, and no `EvKeyRejected` is emitted because the input is the operator's. A `Purge` with nothing to purge is a `RequestError` with reason `purge-empty` (an operator tool that dropped its arguments must not look like it purged); a store error stops the loop and is returned, with the epochs already written left in place, and `EvPurge` is still emitted when at least one was written. A store error after `Close` started is `ErrClosed`. With `Eager` and `PurgeHard`, `Purge` then calls `Scrubber.Scrub` through `storeGuard.scrub` (same breaker as other store calls, but the caller's deadline rather than `Timeouts.Store`, v1.3, D-R4) and emits one `EvPurge{hard}` whose `Status` is the number deleted. A store without `Scrubber` gets the epochs and `ErrEagerUnsupported` (`Status` 0); a scrub error is returned wrapped, with the epochs in place. If an epoch write fails part-way, nothing is scrubbed, including the tags already written (repeat the call; it is safe). A scrub is not ordered against fetches in flight: a response requested after the epoch and stored before the scan reaches its shard is deleted too (an extra miss), and one a flight stores after the scan passed stays, unreachable, until evicted (FR-PRG-7).

Groups (M9-03). `storability` parses `Cache-Groups` with `sfv.ParseStringList` under `Limits.MaxGroups` and `Limits.MaxGroupBytes`; an error is `EvNotStored{groups}`, response-driven, so a hit-for-miss marker may follow (FR-STO-10). `groupList` (storable.go) sorts the names and drops repeats, since equal names give equal tags, and `buildEntry` appends one `TagGroup(c.Origin, g)` per distinct name after the three implicit tags (global, URI, path), so an entry carries at most 3 + `MaxGroups` tags. The path tag (D-R10, `keys.TagPath`) hashes the origin and `keys.PurgePath` of the keyed path: unreserved escapes decoded (`.` included, since the result is only hashed and never forwarded), other escapes uppercased, each segment's `;parameters` dropped, empty and dot-segments removed, no trailing slash; a segment with a malformed escape is kept as is. A `Purge` of a URL without a query raises the URI tag and the path tag, so `/article/`, `//article`, `/x/../article`, `/%61rticle`, `/article;v=1` and `/article?ref=x` go with `/article`; a URL with a query raises its URI tag only, so purging one search does not empty every search. Unsafe-method invalidation (FR-INV-1) raises URI tags only. A hard purge of a URL without a query therefore writes two hard epochs (05 E-6 cap). Entries stored before v1.3 carry no path tag and are reached by their URI tag only. The origin tag is `Entry.Owner` only and is not in `Tags`: no purge names an origin, and all entries of an origin would share it, so one false positive of the memory store's sketch (05 E-8) would revalidate the whole origin. An origin-wide purge, if one is added, needs an exact epoch like the global one (05 E-5), never a sketch tag. `CacheGroups.Ignore` switches off `Cache-Group-Invalidation` only (FR-INV-2). `Cache-Groups` is parsed, limited and tagged either way (FR-STO-10 is unconditional), so an operator who sets `Ignore` for T-25 keeps `Purge` by group, the only way to purge a section (D32). T-25 stays closed: a tenant can add only its own responses to a group, and nothing a response carries can invalidate one. `Purge` rejects with `purge-group` a group name no stored response can carry, one longer than `Limits.MaxGroupBytes` or with a byte outside 0x20 to 0x7E; the empty name is a valid member and is accepted, and the number of names is not capped (`MaxGroups` is per response). `invalidate` runs only for unsafe methods, so `Cache-Group-Invalidation` on a GET response is never read. After the `EvPurge{invalid}` of the URI epochs, a field that names at least one group emits `EvPurge{group}` with `Status` set to the number of distinct groups, and a refused field emits `EvPurge{group-invalid}`; an empty or absent field emits neither. The first refused field an engine sees also logs one warning naming the origin, never the field's text; the log stays silent after that (FR-OBS-3) and the event carries the rate. A rejected `Purge` emits no event: the caller is the operator and gets the error. RFC 9875 §2 requires support for at least 32 groups per field, so the per-response count cannot be capped lower; `EvPurge{group}` with its `Status` is how an operator sees a flood of them (06 T-23).

Every purge shows at the next lookup. The memory store times a soft purge by URL or group to the next whole second (05 E-7), and `Evaluate` (§4.3) counts an epoch timed ahead of now as now, so the entry is stale at once. Two bounded costs follow from the rounding, both in the over-invalidating direction (05 E-8): the SWR and SIE windows of such a purge can run up to 1 s long, and a refresh sent inside that second is purged again when its request time is not after the newest epoch the store has seen (another purge or invalidation arrived since, or the refresh went out in the purge's own clock tick). The repeats end when the second has passed (`TestSoftPurgeRepeatsEndWithTheSecond`). `Purge` writes through `storeGuard.purgeEpoch` (§5.2), so a refusal at the hard-epoch cap does not count toward the store breaker.

## 8. Other internal packages

### 8.1 `internal/coalesce`

```go
type Table struct {
	shards [64]shard // index: first byte of key & 63 (keys are SHA-256 output)
}
type shard struct {
	mu sync.Mutex
	m  map[store.Key]*Flight
}
type Flight struct {
	done    chan struct{}
	res     any        // set before done is closed; read only after <-done
	started time.Time  // monotonic
	stream  atomic.Uint32
	creatorGone atomic.Bool
	published   atomic.Bool // set by Publish; read by CreatorGone (§6.4)
}

func (t *Table) Join(k store.Key, now time.Time, maxAge time.Duration) (f *Flight, created bool)
func (f *Flight) Publish(res any)     // closes done exactly once and removes itself from the table if still current
func (f *Flight) CreatorGone() (published bool) // marks the creator gone; reports whether Publish already ran (§6.4)
```

`Join` under the shard lock: if an entry exists and `now.Sub(started) < maxAge`, return it; otherwise create a new flight, replace the map entry, return `created = true`. The aged flight keeps a back-pointer to its shard so `Publish` deletes the map entry only if `m[k] == f`.

Shard selection by key byte is safe here (unlike the store) because flights are short-lived and bounded by the limiter; an attacker grinding keys into one shard only contends one mutex among at most `MaxConcurrent + MaxQueue + MaxQueue/4` flights (the last term waits for a half-open probe, §8.3).

### 8.2 `internal/limiter`

Per-client admission (FR-FAIR-4) is a second `Limiter`, `Engine.gate`, built only when `Limiter.MaxPerClient` is above 0: its partition is the client hash, its partition cap is `MaxPerClient`, and its global cap is unbounded, so only a client over its own cap ever queues there, and a full queue sheds nobody else. `admit` takes a place in `pass` and in `cacheable` after the lookup found nothing servable and before any flight is joined or created; the place is released when that call returns (at the headers of a stream, like a slot). A re-entering follower keeps the place it holds. `Classified.ClientHash` hashes `Request.Client` with the per-process seed on that path only, so a hit pays nothing for it, and maps an IPv6 address to its /64.

```go
type Class uint8 // Foreground, Background, Warm

type Config struct {
	Max, MaxQueue, PerPartition, Reserve int
	Headroom                             int // AcquireOver may pass PerPartition while Reserve + Headroom slots stay free; 0: never
	MaxWait                              time.Duration
}

type Limiter struct {
	mu       sync.Mutex
	cfg      Config
	inflight int
	borrowed int             // slots held past a partition's cap; in inflight, not in byPart
	byPart   map[uint64]int  // only partitions with a slot under their cap; len <= Max
	queue    fq              // per-partition FIFOs served round-robin; n <= MaxQueue, each partition <= queueCap() = max(PerPartition, MaxQueue/4)
	later    fq              // the Refresh backlog, same bounds
	throttled map[uint64]int  // cap overrides of the newest miss-rate report, read in capFor; len <= missrate TopK
	thrEnd    time.Time       // end of the window that report closed; only a later one replaces it
	thrUntil  time.Time       // the overrides hold until then
}

type waiter struct {
	part    uint64
	class   Class
	over    bool          // taken with AcquireOver
	ready   chan struct{} // closed when granted
	granted bool
	borrow  bool          // granted past the cap
}

var ErrShed = errors.New("weir: limiter shed")       // background found no slot
var ErrQueueFull = fmt.Errorf("%w: queue full", ErrShed)
var ErrQueueTimeout = fmt.Errorf("%w: queue timeout", ErrShed)

func New(cfg Config) *Limiter
func (l *Limiter) Acquire(ctx context.Context, c Class, part uint64) (*Permit, error)
func (l *Limiter) AcquireOver(ctx context.Context, part uint64) (*Permit, error) // Foreground, may pass the cap (FR-LIM-3)
func (p *Permit) Release() // idempotent
func (l *Limiter) Throttle(end, until time.Time, caps map[uint64]int) bool
```

The engine fills `Config` from `LimiterConfig` and maps all three errors to its own `ErrShed`; the sentinel says which `EvShed` detail applies (`background`, `queue-full`, `queue-timeout`). The global cap is read only through `limit()` and the partition cap only through `capFor(part)` (D13).

Admission check `canRun(class, over, part)`: `inflight < limit()`, and for `Background`, `Warm` and `Refresh` `inflight < limit() - Reserve`, and `byPart[part] < capFor(part)`. A waiter taken with `AcquireOver` (`over`, always `Foreground`; every foreground fetch since v1.2), and any `Refresh`, may also run with its partition at the cap when `Headroom > 0`, the partition is not throttled and `inflight < limit() - Reserve - Headroom` (FR-LIM-3). Such a slot is counted in `borrowed`, not in `byPart`, and its `Permit` remembers which: the invariant is `sum(byPart) + borrowed == inflight`. Keeping it out of `byPart` is what lets an unvouched waiter of the same partition run when a capped slot frees, in FIFO order, instead of starving behind vouched ones. Subtracting `Reserve` keeps background refreshes of other partitions admissible while a partition borrows. A throttle (FR-MR-3) stops new slots past the cap but does not see the ones already held, which are outside `byPart`: they finish and are not replaced. The engine calls `AcquireOver` only for a fetch whose lookup found a hit-for-miss marker, and sets `Headroom` only on the main pool, so the upload pool and the client gate stay strict. Every change that can make such a waiter runnable is a `Release` or a throttle change, both of which run the grant walk, so the FIFO argument below still holds.

`Acquire`:

1. Lock. If the throttle report is past `thrUntil`, drop it and run the grant walk. If `canRun`, take the slot, unlock, return. No queued waiter can be runnable at this point, because `Release`, `Throttle` and the expiry step grant every runnable waiter before they unlock and nothing else frees capacity, so `canRun` alone keeps FIFO order among runnable waiters. Anything that later raises `limit()` or `capFor` (D13 adaptive limits) must run the same grant walk, or this invariant breaks. `TestLimiterInvariants` checks it after every random step, `AcquireOver` and a random `Headroom` included.
Adaptive limit (v1.2, FR-LIM-8): `limit()` returns `cur` when `Config.Ceiling` is above `Max`. `fetch` calls `Report(ok, rtt)` on the main pool's limiter where it records the breaker's outcome, with the time from sending the request to its headers. `Report` counts a window of `limit()` reports and then moves `cur` as FR-LIM-8 says; when `cur` rises it runs the grant walk, as any raised cap must. `limited`, the flag that allows growth, is set in `acquire` when a fetch that could not run found the global cap reached or was a would-be borrower over its partition's cap. `settle`, called at the top of `acquire`, returns `cur` to `Max` after 10 s without a report. A drop, from a cut or from `settle`, goes through `lowered`: fetches admitted under the higher limit are still in flight, so the limit stops `Reserve + Headroom` above `inflight` and comes down the rest of the way as they end (a cut is retried at the next failing window, `settle` at the next `acquire`); without that a drop below `inflight` would refuse every other partition until the borrowers finished. State: nine scalars, no allocation.

Close and owed refreshes: `Close` cancels `waitCtx` first, which ends every wait in the `Refresh` backlog with `EvRefreshDropped` reason `closed`; the grace period then covers only fetches already at the origin. The breaker lets a non-foreground fetch keep a probe only while `Ramping()` (a probe of this half-open period has succeeded), so the first probe is always a client's and the refreshes owed after an outage take part in the ramp. The yield of FR-CB-4 lasts `min(1 s, OpenFor/2)`, and a half-open period `max(1 min, Timeouts.Origin + MaxQueueWait)`.

2. `Background`: unlock, return `ErrShed` (never queues). `Refresh` queues in `later`, a second FIFO with the same bound (`MaxQueue`) and the same share per partition (`laterBy`), with no timer of its own: its context ends the wait. Every grant walk serves `queue` first and `later` with what is left, so a refresh never takes a slot a waiting client could use. A `Refresh` may borrow past its partition's cap under the headroom rule, as a fetch taken with `AcquireOver` may; since v1.2 the engine uses `AcquireOver` for every foreground fetch (FR-LIM-3).
3. Queue full, or `queued(part) >= queueCap()`, or `queued(part) >= PerPartition` while the queue holds `MaxQueue − MaxQueue/4` or more (v1.3: the last quarter is for partitions with few waiters, CON-3), which is max(`PerPartition`, `MaxQueue`/4) (FR-LIM-3, T-11): unlock, return `ErrQueueFull`. The per-partition bound keeps a flood on one path from taking more than a quarter of the queue places every other path shares. It is not `PerPartition` alone because that sheds most of a legitimate cold start on one path. Floods spread over several paths are not stopped by any per-path bound, and the miss-rate tracker sees no heavy partition in them; the global cap bounds their origin load (T-12, `TestPathFloodOriginBounded`).
4. Append the waiter to its partition's FIFO (adding the partition to the round-robin ring when it has none), unlock. `select` on `ready`, `ctx.Done()`, and a timer of `MaxWait` (`Warm` waits on `ctx` only).
5. On timeout or cancellation: lock; drop the throttle report if it is past `thrUntil` and run the grant walk; if `granted` became true in the race, keep the slot and return the permit with a nil error; else mark the waiter gone and decrement its partition's live count, in O(1): gone entries are dropped when they reach the head, and a partition's FIFO is compacted once the gone outnumber the live (at most twice its live waiters); a partition with no live waiter leaves the ring as a hole, and the ring is compacted in order once holes are half of it; unlock; return `ErrQueueTimeout` or `ctx.Err()`. A caller granted with a done context should check `ctx.Err()` before using the slot.

`Release`: lock; decrement `inflight` and either `borrowed` or `byPart[part]` (delete at zero), whichever the permit was counted in; drop the throttle report if it is past `thrUntil`; then the grant walk: first the partition that holds the fewest slots and is not blocked (ties from where the last walk stopped; one pass over the ring, `ponytail:` in limiter.go), so a path holding none is served before a flooded path that just freed a slot gets it back (CON-3; a plain walk let that path win up to 10 releases in a row); when that partition has no waiter that can run, go round the ring of partitions from where the last walk stopped, and for each partition not blocked as a whole (at its cap with nothing to borrow) grant its first waiter for which `canRun` holds, marking `granted` and closing `ready`; one grant per partition per round, rounds until one grants nothing, stop as soon as no slot is free; unlock. A saturated partition is skipped, so it does not block others, and it does not get the next slot before a partition that has had none (FR-LIM-3, T-11; v1.3, CON-3: before it the walk was FIFO over all waiters, and a slot freed by a flooded path went back to that path). The walk passes partitions, not waiters: a partition blocked by its cap holds at least one slot, so at most `Max` partitions are skipped (`BenchmarkLimiterAcquireRelease/full_queue`, 1 023 full partitions, about 8 µs on an M4 Pro, as before). With four flooded paths parking 6 144 waiters it costs about 2.5 µs including the goroutine hand-off (`BenchmarkLimiterReleaseFlooded`; 20 µs with the v1.2 walk). Waiters held back only by the reserve or by `PerHost` are scanned one by one within their partition (`ponytail:` in limiter.go).

`Throttle(end, until, caps)` (FR-MR-3) is how the engine passes on a miss-rate report (§8.4): `caps` holds 1 for each anomalous partition, `end` is the closed window's end and `until` is `end + 2 * MissRate.Window`. The engine passes empty `caps` for a report that arrives at or after `end + MissRate.Window`. Lock; if `end` is not after `thrEnd`, return false (a report of an earlier window delivered late). Else record `end` and `until`, replace `throttled` with a copy of `caps`, or with nil when `caps` is empty or `until` has passed (a report more than two windows old; the engine already passes empty `caps` for one that is a window late), run the grant walk because a partition the new report left out has its cap back, and return whether overrides are now in force. `capFor(part)` is `min(throttled[part], PerPartition)` for a listed partition, so an override never raises a cap, and an override below 1 counts as 1: a cap of 0 would park waiters with no fetch in flight to wake them. Only the main pool is throttled; the tracker counts cacheable requests, which never use the upload pool. The cap is on the partition, so bodyless pass-through requests for the same path (a POST without a body, a Range miss) share it while it holds. It binds every class: a background refresh that finds the slot taken is dropped and the stale entry served, and a warm run of the path fetches one URL at a time (`TestThrottleBindsBackgroundAndWarm`). A half-open probe that queues behind the cap and is shed hands its probe back, so the next request probes (`TestThrottledPartitionReturnsProbe`); until then the breaker stays half-open for at most `MaxQueueWait`, as it does behind a full partition without a throttle.

Why two windows: the tracker closes window k+1 on the first request after its end, and that window started on the first request after `end`, so the next report cannot come before `end + Window` and comes a little after it under load. Caps that ended at `end + Window` lapsed at every boundary and let `PerPartition` fetches through (`TestMissRateThrottleHoldsAcrossWindows`). With traffic the next report, an empty one included, replaces the caps about one window after they were set; without traffic they end at `end + 2 * Window`.

The report is dropped at `thrUntil` without a timer: the first `Acquire`, `Release` or waiter timeout (step 5) at or past that time clears `throttled` and runs the grant walk (`ponytail:` in limiter.go). A waiter parked behind a throttle therefore waits for that call, and one always comes, because the waiter is parked only while a fetch of its partition is in flight and that fetch's `Release` runs the walk. If the fetch outlasts a `Foreground` waiter's `MaxWait`, the waiter's own timeout is the call: it drops the report and takes the slot instead of being shed. A timer would be a goroutine `Close` has to own. `TestLimiterThrottle` covers the cap, the deadline as seen by `Acquire`, `Release` and a timeout, the FIFO order at the deadline, a late report and reports out of order.

Waiting uses a channel and a timer, both durably blocking inside a synctest bubble (P8).

### 8.3 `internal/breaker`

All methods are nil-receiver safe (a nil `*Breaker` allows everything and records nothing), so `Breaker.Disable` needs no branches at call sites. The same holds for `*missrate.Tracker`.


```go
type Breaker struct {
	mu        sync.Mutex
	state     State // Closed, Open, HalfOpen
	buckets   [10]bucket // {start time.Time; ok, fail uint32}
	openUntil time.Time
	openFor   time.Duration // current; doubles on reopen, up to MaxOpenFor (no doubling at the default)
	probes    int           // in flight while HalfOpen
	gen       uint64        // counts half-open periods
	ended     chan struct{} // closed when a probe ends or the period does; nil until AllowOrWait hands it out
	cfg       Config
	rnd       func() float64
	onChange  func(from, to State)
}

type Probe struct{ gen uint64 } // 0: ordinary fetch; else the half-open period it probes
func (b *Breaker) Allow() (Probe, error)
func (b *Breaker) AllowOrWait(part uint64) (Probe, <-chan struct{}, error) // FR-CB-4
func (b *Breaker) Record(p Probe, o Outcome)
func (b *Breaker) Cancel(p Probe)
func (b *Breaker) State() State
func (b *Breaker) Remaining() time.Duration // rest of the open period; 0 unless Open
```

Half-open rejects everything but its probes, and `AllowOrWait(part)` is `AllowFor` for a caller that can wait for one (FR-CB-4). When it refuses because every probe of the half-open period is in flight, it also returns a channel, created on first use and closed when a probe is recorded or cancelled or the period is replaced. `breakerAdmit` in fetch.go uses it for a foreground fetch that has no stale response to fall back on and holds no limiter slot: it waits on the channel, the request context and one timer of `Limiter.MaxQueueWait` for the whole loop, then asks again, and once more when the timer fires. A flight waits here on a context detached from its client, so the engine caps the waiters at max(1, `MaxQueue`/4) (`cbWaiting`) and refuses the next at once (P5): the flights that exist are then at most `MaxConcurrent + MaxQueue + MaxQueue/4`. Each probe that ends wakes them all to ask again; since v1.2 they are admitted as the ramp allows (below), and the limiter bounds what is admitted once the breaker has closed.

`Remaining`, floored at 1 s (half-open has no end time, and a zero hint would send every refused client back at once), is the `After` of the `*RetryError` that wraps `ErrCircuitOpen` (§1.3). A buffered fetch is recorded after its body, so a body that fails after good headers counts as a `Failure` (FR-CB-1); streams are recorded at the headers. Only `Foreground` fetches probe (FR-CB-4): when `Allow` hands a `Background` or `Warm` fetch a probe, `fetch` cancels it and treats the breaker as open. A fetch whose caller left before the origin answered ends in `Cancel`, not `Record`, so disconnecting clients cannot trip the breaker.

`Outcome` is `Success` (4xx included), `Failure` (transport error, timeout, 502, 503, 504) or `Status500`, which counts as a failure only with `CountStatus500`, so the rule lives in the breaker and the engine's `classify` only names what it saw. A probe carries the half-open period it was granted in: a probe still in flight when that period ended (it reopened, then a new period began) counts as an ordinary fetch and its `Cancel` frees nothing, so it cannot close or reopen a later period. `onChange` runs after the lock is released, so concurrent transitions may reach it out of order; anything that needs the current state reads `State()`. `rnd` is drawn once per open period, under the lock (`Config.Rand` must be safe for concurrent use and must not call the engine). Bucket times are monotonic offsets from the breaker's creation with a width of at least 1 ns, so any `Window` works and a wall-clock step cannot misplace a bucket. The trip check runs on every outcome, so a success that brings the window to `MinRequests` at `FailureRatio` trips it. A half-open period that lasts `MaxOpenFor` with its probes still held is replaced by a new one (new `gen`, probe count zero), so a probe that never reaches `Record` or `Cancel` cannot hold the breaker half-open forever. A doubling that overflows saturates at `MaxOpenFor`.

Buckets rotate lazily: on each call, buckets whose `start` is older than `Window` are zeroed. `Allow` in `Open` returns `ErrCircuitOpen` until `openUntil`, then moves to `HalfOpen`. In `HalfOpen` it grants at most `HalfOpenProbes` probes and rejects everything else. `Record` with a probe: failure reopens with `openFor = min(openFor*2, MaxOpenFor)` and `openUntil = now + openFor*(0.8 + 0.4*rnd())`; with the default `MaxOpenFor` equal to `OpenFor` that is no doubling. Success doubles `allowed`, the probes admitted at a time, which starts each half-open period at `HalfOpenProbes`; when it reaches `RampTo` (the engine passes `Limiter.MaxConcurrent`) the breaker closes (reset buckets, reset `openFor`), and until then the probe's slot is freed and the state stays `HalfOpen` (v1.2, FR-CB-4). A half-open period lasts `max(HalfOpenFor, MaxOpenFor)` (the engine passes one minute, so it outlasts the origin timeout); when it ends with a success recorded and no failure the breaker closes, and otherwise a new period starts and the old one's probes are ignored. `Record` in `Closed` updates the bucket and trips when volume and ratio thresholds hold and, with `MinPartitions` above 1, either no outcome in the window was a success or the failures name at least `MinPartitions` partitions. In the first case with fewer partitions, the breaker opens scoped (v1.3): it copies the failing hashes into a fixed `scope` array (at most 8; more opens it for all), and `AllowFor` admits any other partition as an ordinary fetch. An ordinary outcome from outside the scope closes the breaker on success and adds its partition on failure; reaching `MinPartitions` drops the scope. In `HalfOpen`, after a probe of the period succeeded, a failed probe is counted in a fixed `pfail` set (8) and reopens the breaker only when that set reaches `MinPartitions`; below it the probe slot is freed and the partition yields. `AllowPlain` is `AllowFor` for requests with a body (FR-CB-4, T-39): it refuses while a probe is in flight or during the yield period at the start of half-open, grants the probe after that period if none was taken (an origin that only receives uploads), and admits an ordinary fetch outside the probe count once a probe of the period has succeeded. `AllowFor` and `RecordFor` carry the partition hash; each bucket keeps up to 8 distinct failing hashes in a fixed array and a flag for "more than that", so the breaker's size does not depend on request input (P5). The count walks at most 80 hashes, only on a failure that already met the ratio. After a failed probe the breaker remembers that probe's partition (at most 8, oldest dropped, cleared when it closes) and `AllowFor` refuses it a probe for the first second of a half-open period (FR-CB-4).

### 8.4 `internal/missrate`

```go
type Config struct {
	Window    time.Duration
	TopK      int
	MinMisses int
	MinRatio  float64
}
type Anomaly struct {
	Partition    uint64 // partition hash
	Sample       string // partition string, at most 256 bytes
	Reqs, Misses uint64 // counted since the counter was (re)assigned
}
type Tracker struct {
	mu       sync.Mutex
	cfg      Config
	start    time.Time
	counters []counter          // len <= TopK
	index    map[uint64]int     // partition hash -> counters index
	emit     func(end time.Time, found []Anomaly)
}
type counter struct {
	h           uint64
	sample      string // partition string, truncated to 256 bytes, set when the counter is (re)assigned
	reqs, misses uint64
	err         uint64 // Space-Saving overestimation bound inherited on replacement
}
```

Locking (v1.1): the tracker has one `RWMutex`. A request whose partition has a counter adds to it atomically under the read lock. A hit whose partition has none returns under the read lock without recording anything: only a miss takes a counter, since only misses make an anomaly, so a site with more live paths than counters no longer replaces a counter on every hit, and hits from many goroutines no longer queue behind one mutex (benchmarks.md, v1.1 hardening). A miss without a counter, and the first request past the window's end, take the write lock.

`Observe(h, sample, miss)`: rotate if the window ended (evaluate anomalies, emit, reset); if `h` is tracked, increment; else if it is a hit, record nothing; else if not full, add; else replace the counter with the minimum `reqs`, setting `reqs = min+1`, `err = min`, `misses = 1 if miss`. `misses` counts only since the counter was (re)assigned, so it is exact for that span and a lower bound overall. Anomaly check at rotation: `misses >= max(1, MinMisses)` and `misses / (reqs - err) >= MinRatio`, so replaced counters do not produce false alarms (`reqs - err` is at least 1 and at least `misses` for every live counter). Threshold ranges are validated by the engine's config, not here. Throttle updates go to the limiter through a callback that replaces the limiter's whole `throttled` map once per window (at most `TopK` entries), so throttles expire by themselves. Partition strings are safe to log: validation already rejected control bytes (FR-VAL-1).

`New(cfg, emit)` returns nil when `TopK` or `Window` is not positive, and every method accepts a nil `*Tracker`, so a disabled tracker costs one nil check. Rotation is lazy: there is no timer, the first `Observe` at or past `start + Window` closes the window and is itself counted in the new one, so an idle engine reports its last window on the next request. `emit(end, found)` runs after the mutex is released (P8), once per closed window with that window's anomalies, an empty slice included; that one call is what replaces the limiter's `throttled` map. `end` is `start + Window` of the closed window, and it grows with every window. The receiver needs it for two reasons. A report can arrive long after its window when traffic stopped (rotation waits for a request), so a throttle is applied only while `end + Window` is still ahead. Once applied it holds until the next report replaces it, and the limiter drops it at `end + 2 * Window` if none comes (§8.2 says why two windows). And two callers stalled a full window apart can deliver their windows out of order, so the receiver keeps the report with the latest `end`.

Detection limit (ADR-9): a partition is sure to hold its counter only while it has more than `N / TopK` of the window's `N` requests. Below that, one-off partitions can keep taking its counter, each time resetting `misses`, so a flood of 2 000 misses hidden in 200 000 one-off requests is not reported at `TopK = 64`. A flood that mixes in one hit for every nine misses stays under `MinRatio` (1 000 misses and 112 hits on one path: no report). The one-off requests are themselves misses that the limiter bounds (FR-LIM-1, `TestPathFloodOriginBounded`). A counter's sample is a slice of the partition string, not a copy; partitions are at most 512 bytes (§3.1), so the summary pins at most `TopK * 512` bytes.

The engine calls `Observe` once per cacheable request after the outcome is known (hit or miss), not in `lookup`; the pseudo-code in §6.2 shows the call site simplified. A miss is a request that started a fetch of its own and was not answered from the store (FR-MR-1). A request whose own fetch was shed or failed counts as a miss, so a throttled flood, most of which is shed, keeps its partition anomalous while it lasts. A follower shared another request's fetch and counts like a hit whether it got the entry, the flight's 5xx, the flight's error, or left before the flight ended (`sharedError` in flight.go carries the last two to `Serve`), so 1 000 concurrent requests for one cold key are not an anomaly even when the fetch fails. A request refused with `ErrCircuitOpen` is not counted: the breaker reports the outage, and counting it capped every busy path at one fetch as the origin recovered (`TestMissRateCountsOwnFetchesOnly`). A request refused with `ErrOnlyIfCached` is not counted at all (T-11): as a miss it would let a client get a path throttled without one origin call, and as a hit it would let a flood lower its own ratio (`TestMissRateIgnoresFreeRequests`). Requests whose responses are never stored (hit-for-miss, Authorization, request `no-store`, Range pass-through) or always revalidated (`no-cache`, `max-age=0`) are misses, so a busy path of that kind is reported every window and, with `Throttle`, capped. The report goes to `(*Engine).missWindow` in missrate.go, which emits one `EvMissRateAnomaly` and one warning log per anomaly with `Time` set to the window's end (`window_end` in the log), which can be long past, and calls `e.lim.Throttle` when `MissRate.Throttle` is set. The event's reason is `throttle` only when the limiter applied the caps, else `flag`.

### 8.5 `internal/sfv`

`ParseStringList(lines []string, maxMembers, maxLen int) ([]string, error)`: RFC 9651 §4.2.1 list parsing restricted to members that are Strings (members with parameters: parameters ignored; members of other types: error). Any error means "not a valid field": for `Cache-Groups` the response is not stored (FR-STO-10); for `Cache-Group-Invalidation` nothing is invalidated beyond the target URI, `Location` and `Content-Location`, and a warning is logged once per engine (FR-OBS-3).

## 9. Observability

### 9.1 Observer

```go
type Observer interface{ Observe(Event) }

type Event struct {
	Kind      EventKind
	Time      time.Time
	Partition string        // truncated to 256 bytes; empty for engine-wide events
	Duration  time.Duration // fetch, wait, or open duration where relevant
	Status    int
	Reason    string        // fixed vocabulary per kind, safe as a metric label
	Info      CacheInfo     // for EvRequest
	// Set only on EvExposure (docs/10 §4 step 7). Experiment and Variant are
	// operator configuration; Visitor is 16 hex characters of SHA-256 of the
	// visitor id. None is a safe metric label.
	Experiment, Variant, Visitor string
}
```

`New` wraps a non-nil `Observer` in `guardedObserver`, which recovers a panic in `Observe`, drops that event and logs the first panic at error level through `Config.Logger` (D-R9). Before, a panic on `EvFetchEnd` ran inside the flight's recover and became an origin error: a 502, a breaker failure and a negative entry caused by the caller's metrics code.

### 9.2 Event catalog

| Kind | Emitted when | Reason vocabulary |
|---|---|---|
| `EvRequest` | every `Serve` return; `Duration` is the time in `Serve`, `Status` the response status or `StatusCode(err)`, `Partition` empty when the request was refused before classification | `hit`, `stale`, `miss`, `revalidated` (the origin answered 304 to a forward made for a stale entry), `collapsed` (a follower answered from its flight's response or buffered 5xx; it sent nothing to the origin, and FR-MR-1 counts it like a hit), `pass` (includes a Range request no entry answered), `bypass`, `negative`, `error`. So `miss` plus `revalidated` plus `pass` plus `bypass` is the number of requests that fetched for themselves |
| `EvFetchStart`, `EvFetchEnd` | around every `Origin.Fetch`, so twice for a conditional fetch repeated without validators; `EvFetchEnd` is the headers arriving or the error, with `Duration` since the start and `Status` (0 for an error). Every start has an end, also when the origin panics or calls `runtime.Goexit` | `foreground`, `background`, `warm`, `pass` |
| `EvCoalesceJoin` | a request joined an existing flight | |
| `EvCoalesceTimeout` | a wait on a flight expired and the request stopped waiting: any waiter that serves stale at `FollowerMaxWait`, or a follower that fetches for itself once the flight has outlived `max(Timeouts.Origin, Timeouts.Background) + 2 × Limiter.MaxQueueWait`. A waiter that keeps waiting emits nothing | `stale`, `direct` |
| `EvShed` | limiter refused | `queue-full`, `queue-timeout`, `background` |
| `EvStaleServed` | a stale response was served | `swr`, `sie`, `shed`, `circuit-open`, `coalesce-timeout` |
| `EvRefreshDropped` | background refresh not started | `no-slot`, `circuit-open`, `closed` |
| `EvBreakerState` | breaker transition | `closed`, `open`, `half-open` (new state) |
| `EvStoreError` | guard saw `ErrUnavailable` | `get`, `set`, `epoch`, `set-epoch`, `scrub`, `pending-overflow` (a failed invalidation past `pendingMax`, kept only as this node's floor) |
| `EvStoreBreaker` | store guard opened or closed | `open`, `closed` |
| `EvKeyRejected` | validation failed | `RequestError.Reason` values |
| `EvNotStored` | storability failed | `method` (defensive: cacheable forwards are always GET), `status`, `no-store`, `private`, `authorization`, `set-cookie`, `vary-star`, `vary-sensitive`, `vary-strict`, `vary-too-many`, `no-freshness`, `too-large`, `incomplete` (a buffered body that failed mid-read), `stream` (an event-stream response, FR-STR-1), `groups`. A buffered 5xx is `status` |
| `EvVaryOverflow` | variant cap reached | |
| `EvNegativeServed` | negative entry used | |
| `EvPurge` | `Purge` wrote at least one epoch, or a response to an unsafe method invalidated (emitted whether or not the store took the writes, whose errors that path ignores) | `soft`, `hard` (`Purge`); `invalid` (unsafe-method invalidation of URIs); `group` (`Cache-Group-Invalidation` soft-purged groups, `Status` is how many); `group-invalid` (that field was refused, no group epoch written). `Status` is also set on `hard` after an `Eager` purge: the number of records deleted |
| `EvMissRateAnomaly` | window closed with an anomalous partition | `flag`, `throttle` |
| `EvEvict` | the memory store `New` built evicted (batched per shard per call); `Status` is how many records. A store passed in `Config.Store` reports through its own `memory.Config.OnEvict` | `small`, `main`, `expired` |
| `EvMode` | `SetMode` changed the incident mode or it expired (FR-MODE-1) | `normal`, `stale-on-error`, `bypass` (new mode) |
| `EvExposure` | a returned response to a request that matched an experiment recorded a first exposure: the visitor's assignment was created, or its signed cookie lacked the exposed mark (which that response adds). Any returned response counts (hits, origin error statuses, bypass mode, Range pass-through); errors without a response, winners, `Warm` and requests without consent do not. Repeats are possible and share one `Visitor` hash: concurrent first requests with one unmarked cookie, and an assignment dropped by the cookie cap (docs/10 E9); clients that refuse cookies get a new `Visitor` each request (docs/10 §4 step 7). Sets `Experiment`, `Variant` and `Visitor` and no other request data (`Partition` is empty) | none |

Reasons never contain request data. `Partition` is the only field derived from request input; exporters must not use it as a metric label.

### 9.3 Prometheus mapping (module `observe/prom`, M10)

| Metric | Type | Labels |
|---|---|---|
| `weir_requests_total` | counter | `outcome` |
| `weir_origin_fetches_total` | counter | `class`, `result` (`ok`, `gateway_failure`, `error`) |
| `weir_origin_fetch_seconds` | histogram | `class` |
| `weir_origin_inflight` | gauge | |
| `weir_limiter_queue_depth` | gauge | |
| `weir_shed_total` | counter | `reason` |
| `weir_stale_served_total` | counter | `reason` |
| `weir_coalesced_total` | counter | |
| `weir_coalesce_timeouts_total` | counter | `fallback` |
| `weir_breaker_state` | gauge (0 closed, 1 half-open, 2 open) | |
| `weir_breaker_transitions_total` | counter | `to` |
| `weir_store_errors_total` | counter | `op` |
| `weir_not_stored_total` | counter | `reason` |
| `weir_key_rejections_total` | counter | `reason` |
| `weir_negative_served_total` | counter | |
| `weir_purges_total` | counter | `mode` |
| `weir_miss_rate_anomalies_total` | counter | `action` |
| `weir_evictions_total` | counter | `queue` |
| `weir_store_bytes` | gauge | |

The fetch `result` label comes from the `EvFetchEnd` status: 0 is `error`, 502, 503 and 504 are `gateway_failure`, anything else is `ok`. A 500 counts as `ok` even when `Breaker.CountStatus500` makes the breaker count it. `error` includes a fetch the caller cancelled, and a body that fails after the headers is not visible, because `EvFetchEnd` fires on the headers. `weir_purges_total` counts events (a `group` purge is one), not groups. `weir_evictions_total` stays 0 for a store passed in `Config.Store`, which reports through its own `OnEvict`.

Gauges for in-flight and queue depth come from an optional `Stats()` method on the engine (`EngineStats{Inflight, Queued, BreakerState, StoreBytes}`), polled by the exporter's collector, rather than from events. `Stats` only reads: it emits no event and moves no state, so a collector may call it while holding the lock its `Observe` takes.

## 10. `weirhttp`

```go
// Middleware serves requests through e, using origin for misses.
func Middleware(e *weir.Engine, origin weir.Origin) func(http.Handler) http.Handler

// Handler is Middleware without a next handler: every request goes through e.
func Handler(e *weir.Engine, origin weir.Origin) http.Handler

// TransportOrigin sends forwarded requests to Target with Transport.
type TransportOrigin struct {
	Target    *url.URL          // scheme and host of the origin
	Transport http.RoundTripper // nil: clone of http.DefaultTransport with DisableCompression, no Proxy
	Rewrite   func(*http.Request) // optional hook for Via, auth to origin, etc.
}

// HandlerOrigin calls an in-process http.Handler, buffering nothing: the
// handler writes into a pipe that becomes the response body.
type HandlerOrigin struct{ Handler http.Handler }

func RequestFrom(r *http.Request) *weir.Request
func WriteResponse(w http.ResponseWriter, resp *weir.Response) error
func WriteError(w http.ResponseWriter, err error)
```

`RequestFrom` takes `Path` and `RawQuery` from `r.RequestURI` (split at the first `?`), not from `r.URL`, so the engine sees the bytes the client sent. For absolute-form request targets (`scheme://authority...`) it cuts the raw target after the authority, which ends at the first `/`, `?` or `#`, and splits the rest at the first `?`. It never uses `r.URL.EscapedPath()` there: `net/http` leaves a raw `#` in `URL.Path`, and `EscapedPath` re-encodes it as `%23`, which would hide a fragment from FR-VAL-1 (T-6). Only targets without `://` (CONNECT authority-form, or a request built in code with an empty `RequestURI`) fall back to the parsed URL. `Scheme` is `https` when `r.TLS != nil`, else `http`. `Host` is `r.Host`.

`TransportOrigin.Fetch` builds `*http.Request` with `URL.Opaque` set to the forwarded path so `net/url` does not re-encode it, sets `Host` to the forwarded host, copies headers, and calls `RoundTrip` with the given context. Three `net/http` client behaviors would break INV-1, and `Fetch` blocks each. A path starting with `//` would go out as `scheme://rest`, naming another authority, so it is sent in absolute form (`//host//path`, RFC 9112 §3.2.2). A missing `User-Agent` gets `Go-http-client/1.1`, so `Fetch` sets an empty value, which `net/http` omits. `http.Transport` adds `Accept-Encoding: gzip` and decompresses transparently unless `DisableCompression` is set, so the default transport sets it, and a caller's own `*http.Transport` must too. The default transport also drops `ProxyFromEnvironment`: through a forward proxy, `net/http` sends a `URL.Opaque` path as an origin-form target the proxy cannot route.

`WriteResponse` removes hop-by-hop fields and the fields named in `Connection` before writing (RFC 9110 §7.6.1). Stored entries already lack them (FR-STO-11), but miss and pass-through responses carry the origin's.

`HandlerOrigin` runs the handler on a goroutine writing into an `io.Pipe`-backed `ResponseWriter` and returns once headers are written (or the handler returns). This is the shape the Caddy adapter reuses for `next`. The handler gets a child of the fetch context; cancelling that context or closing the body cancels it and closes the pipe, so the handler's writes and the reader's reads fail. A handler that ignores its context and never writes keeps its goroutine until it returns, past `Engine.Close` too, so `HandlerOrigin` handlers must honor `r.Context()`. A handler that panics before writing headers makes `Fetch` return an error wrapping `ErrOrigin`; after headers, the body read fails with it. 1xx codes are ignored. As in `net/http`'s server, a declared `Content-Length` is enforced (a write past it fails with `http.ErrContentLength`; a handler returning short makes the body read fail with `io.ErrUnexpectedEOF`, so the engine never stores a truncated body), except on `HEAD`, whose body writes are discarded, and on 204 and 304, whose body writes fail with `http.ErrBodyNotAllowed`. An invalid or repeated `Content-Length` is dropped from the response. Trailers are dropped. An `https` scheme reaches the handler as a non-nil `r.TLS`. A path or query `net/url` cannot parse (such as `%zz`) fails with `ErrInvalidRequest` before the handler runs, where `TransportOrigin` would forward the bytes.

## 11. Allocation and performance notes

Hit path allocations to expect: forwarded header map (strict mode builds a small map), key buffer (pooled), response header clone, `Response` struct, body reader. Keep `Classify` free of `fmt`, `strings.Split` on untrusted input into large slices (use index loops), and regexes. `Key.Headers` and cookie names are pre-canonicalized at `New`.

The memory store's hit path takes only a shard read lock plus an atomic frequency update (05 §5.3). Nothing else runs under it.

## 12. Goroutine inventory

| Goroutine | Started by | Bounded by | Ends when |
|---|---|---|---|
| flight fetch | first requester of a key, background refresh | `MaxConcurrent + MaxQueue + MaxQueue/4` flights | fetch done and published |
| warm workers | `Warm` | `Warm.Concurrency` | `Warm` returns |

All are added to `e.wg`. `Close` sets `closed`, waits on `wg` until its context ends, then cancels `bgCtx` (which cancels in-flight origin calls via the fetch context derived from it) and waits again, for at most 5 s (`closeAbandon`). An `Origin` that ignores its context is the only way to outlast that; `Close` then returns the context's error joined with `errCloseAbandoned` and closes its own store, and the goroutines left behind get `ErrUnavailable` from it (FR-LCY-2).

## 13. Phase 1.x designs (M11 to M15)

### 13.1 Single range (M11)

`internal/httpcc.ParseRange(h string, size int64) (start, end int64, kind RangeKind)` with kinds `RangeNone` (absent, invalid, unknown unit, multi-range: serve 200), `RangeOK`, `RangeUnsatisfiable`. Grammar per RFC 9110 §14.1.2; digits parsed with overflow checks; header longer than 256 bytes is `RangeNone`. `If-Range` evaluation: strong `ETag` comparison, or an HTTP-date equal to the stored `Last-Modified` when that date is at least one second before the stored `Date` (RFC 9110 §8.8.2.2 strong-validator rule); anything else means the full 200. `fromEntry` slices `entry.Body[start:end+1]` into a `bytes.Reader`, sets `Content-Range` and `Content-Length`, status 206. An unsatisfiable range yields 416 with the 304 header subset, `Age` and `Content-Range: bytes */len`. A stored `Accept-Ranges: none` or a non-200 entry skips all of this and serves the full response. Fuzz target `FuzzRange`.

FR-RNG-4's background fill: in `rangeMiss` (`serve.go`, which wraps `pass()`) for a range miss, after headers arrive, if status is 206, `Content-Range` total is known and at most `MaxObjectBytes`, and `storability` passes with the status check skipped, call `backgroundRefresh` with the cacheable request, whose forwarded form has no `Range`. A stale entry under the key becomes the prior, so the fill revalidates it. Credentialed, `no-store`, HEAD and hit-for-miss requests start no fill, and `Content-Range` is parsed strictly (`first <= last < total`, total plus header bytes within `MaxObjectBytes`). `fetchSpec.rangeFill` makes an over-size fill write a hit-for-miss marker. ponytail: a fill that errors or gets a 5xx writes nothing (a negative entry would fail the Range client whose 206 was fine), so it repeats per Range request; the Background limit bounds it and the breaker counts it. Upgrade path: remember failed fills per key for `Negative.TTL`.

### 13.2 Targeted fields (M12)

`internal/sfv.ParseDictionary(lines []string, maxMembers int) (Dict, error)` covering RFC 9651 §4.2.2 (tokens, integers, decimals, strings, booleans, parameters ignored). `Dict` maps a key to an `Item{Kind, Bool, Int, Dec, Str}`; kinds are Boolean, Integer, Decimal, String, Token and Other (byte sequences, dates, display strings and inner lists, validated and not kept), so the caller can reject a decimal where an integer is required. A repeated key keeps its last value; lines are parsed one by one, so a String cannot span two; more than `maxMembers` members (repeats included) is `ErrInvalid` and returns no members. A targeted field with more than 64 members is ignored like an unparsable one (NFR-3, T-21). An ignored targeted field still contributes its `private`, `no-store` and `no-cache`, found by the tolerant Cache-Control scanner (T-34). Where Weir's own rules allow a response to an Authorization request (`public`, `s-maxage`, `must-revalidate`, RFC 9111 §3.5), those directives count from the targeted field too: it is the operator's statement for shared caches. `httpcc.ParseResponse` keeps its signature: the ordered target list (`Weir-Cache-Control`, `CDN-Cache-Control`; D12 fixes it, so it is a package constant, not configuration) is internal. It returns directives from the first valid targeted field (`ResponseDirectives.Targeted`, which also makes `Lifetime` and `hasFreshness` ignore `Expires`), then ORs in `private`, `no-store`, `no-cache` from `Cache-Control` (FR-TCC-3). Integer values that are decimals or negative make the field invalid (RFC 9213 §2.1 says not to coerce). `finish` (respond.go) clones the header map and deletes `Weir-Cache-Control` on every response path, stored entry untouched. `must-understand` from the targeted field lifts only a `no-store` that is also in the targeted field or accompanied by `must-understand` in `Cache-Control`.

### 13.3 Snapshot (M13)

Writer runs inside `memory.Store.Close(ctx)`: `os.CreateTemp(dir, ".weir-snap-*")`, `Chmod(0600)`, buffered writer, per-shard read lock while copying node pointers (entries are immutable so encoding happens outside the lock), trailer, `Sync`, `Rename`. Loader in `memory.New`: open, verify magic and trailer first (seek to end), then stream records. `memory.Store.Close()` bounds the write by `Config.SnapshotTimeout` (default 5s); the optional `CloseContext(ctx)` takes the caller's context instead, and the engine's `Close` is to use it when the store has it, so the adapter's shutdown grace period bounds snapshot time (engine wiring lands with the loader card; until then `Close()` and `SnapshotTimeout` bound it). `store.Store` keeps `Close() error`.

Loader failure mode (T-33): the writer puts hard epochs last, so a record that may have been one (bad CRC, unknown kind, bad length, rejected epoch, or fewer records than the trailer counts), or a snapshot file that cannot be removed, makes the loader write a global hard epoch at load time. A clean load writes a global invalid epoch, not soft: soft and invalid epochs are not persisted, so an entry invalidated before the restart must not come back servable stale (FR-STL-5). Request times after load time are clamped to it. `Engine.Close` falls back to `Store.Close()` (its own `SnapshotTimeout`) when the drain used the whole grace context, and a failed `New` closes an engine-owned store with a cancelled context so no snapshot is written. An entry record longer than the loading store's `MaxObjectBytes` (the limit was lowered since the write) is streamed past with its CRC checked: a sound one counts as dropped and the load goes on, a damaged one is lost as above (before v1.3 it ended the load as lost, a cold start). A record of another kind that long ends the load as before. A hard epoch timed after the load's now is loaded at now: it applies to everything loaded either way, and a later time would purge what is stored until the clock catches up. `Store.SnapshotLoad()` reports the counts (loaded, skipped, expired, dropped) and whether the load was lost.

### 13.4 Per-host fairness (M14)

Limiter: `byHost map[uint64]int` alongside `byPart`, kept only when `PerHost` is set and holding only hosts with a slot in flight, so it has at most `Max` entries; `canRun` adds `byHost[host] < PerHost` when enabled. `Acquire` takes the host hash as its last argument. The host hash is computed once in `Classify` (`Classified.HostH`) from the normalized host. The engine passes `MaxPerHost` to both the main and the upload pool. Known ceiling: waiters blocked by the host cap still share `MaxQueue`, so a flood across many paths of one host can fill the queue and shed other hosts' foreground requests; a per-host queued count (like `queuedBy`) is the upgrade. Memory store: see [05 §5.3](05-storage-interface-spec.md) quota paragraph.

### 13.5 Eager purge (M15)

`Purge` writes epochs exactly as before, then, when `Eager`, type-asserts `store.Scrubber` and calls `Scrub` with the same tags. The returned count goes into `EvPurge` as `Status` (number scrubbed). That is on `EvPurge{hard}` only; on `EvPurge{group}` `Status` is the number of groups (§9.2).

## 14. Designs for decisions D25 to D42

- Upload pool (FR-LIM-7): the limiter holds two independent pools with the same algorithm (§8.2): `main` and `upload`. `Classify` sets `HasBody` for `ClassPass` requests when `Request.Body` is neither nil nor `http.NoBody` and the request did not declare `Content-Length: 0`. A cacheable request never has one: its body is not forwarded (T-5), so a fat GET cannot take an upload slot. Partition and host caps apply within each pool. The upload pool has `MaxUpload` slots, a partition cap of min(`MaxPerPartition`, `MaxUpload`), its own queue of `MaxQueue` waiters with the same `MaxQueueWait`, and no reserve (only foreground pass requests carry a body).
- Timeouts (FR-TMO-*): the fetch context carries `Timeouts.Origin` until the buffered body is read. The deadline is an `AfterFunc` timer that cancels the fetch context with `ErrOriginTimeout`, so for streams `fetch` stops it once headers arrive and keeps the context. It then wraps the body in an idle-timeout reader: each `Read` arms a timer of `StreamIdle`, stopped when the `Read` returns, whose expiry cancels the context. Time the consumer spends between reads does not count; a slow client is the adapter's write timeout (T-18). Timers are durably blocking in synctest, so the idle behavior is testable.
- Upgrades (FR-UPG-1, except a lone `h2c`): checked first in `Classify`, before validation of the path (so `CONNECT host:port` authority-form targets never hit the path validator).
- Event streams (FR-STR-1): checked in `fetch` right after headers, before `readUpTo`; such a response takes the streaming path with `shareable = false` and no marker.
- Trace headers (FR-FWD-6): `internal/keys` validates `traceparent` with a fixed-length byte check (55 bytes, lowercase hex, version `00`, non-zero ids) and copies the three headers into the forwarded request after the allowlist step.
- Stripped-cookie report (FR-OBS-5): a `missrate`-style Space-Saving summary of 32 string counters with a deadline, in `cookiereport.go`. `Serve` calls `observe` with the header of each cacheable request in strict mode; it reads the `Cookie` lines under the canonical key, as `Classify` does. It counts names that are RFC 9110 tokens and not in `Key.Cookies`, cutting a name over 64 bytes to 64 plus `...`, reads at most 256 pairs per request, and skips the request when another holds the lock (`TryLock`), so the hit path never queues behind the report and the summary holds at most 32 names of 67 bytes (P5). A per-request bit mask over the 32 counters lets one request move each counter at most once, so a name counts requests, not pairs: repeating `a=1; a=2` adds one, and so do many per-user names that share a 64-byte prefix. Worst case under the lock is 256 pairs times 32 comparisons, during the window only. The log call runs under the lock once; `done` is set first, so every other request returns at the atomic load. There is no timer: the first `observe` with a `Cookie` line past the deadline logs the names at Info, most frequent first, and nothing when none were counted. `observe` is a no-op after that, so the steady-state hot path pays one atomic load. The report is not built under `ForwardAll` or a negative window.
- Modes (FR-MODE-*): `atomic.Pointer[modeState]{mode, until}` read once per `Serve`; expiry checked against `time.Now()`. `ModeBypass` routes to `pass()` with `Classified.AsBypass()`, which forwards the client request as received (FR-FWD-3); a request with `only-if-cached` gets `ErrOnlyIfCached` instead, because FR-SRV-6 always honors it and bypass never answers from the cache. `ModeStaleOnError` widens `sieOK` in `staleOK`, used by `onFetchError` and `staleOnTimeout` (a follower timeout is an FR-STL-2 error condition): staleness in [0, 24 h], no hard or invalidating epoch, and none of the flags that forbid stale serving under FR-STL-3 (`must-revalidate`, `proxy-revalidate`, `no-cache`, `s-maxage`). A fresh entry the client forced to validate is never served on error.
- Memory sizing (FR-MEM-1): computed in `New` when it builds the default store.
- Vary reclaim (D37): when updating a vary spec, refs with past `Expires` are dropped. When the kept refs would still refuse the new variant at `MaxVariants`, each is read once and those whose `Get` returns `ErrNotFound` are dropped too. Any other store error keeps the ref, so a failing store cannot lift the cap (T-15). Below the cap no ref is read: a remote store pays nothing on ordinary variant writes, and the reads do not count as accesses that keep cold variants in the memory store.

