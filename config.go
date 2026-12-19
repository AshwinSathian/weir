package weir

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/store"
)

// Config configures an Engine (01 §6, 04 §1.1). The zero value is valid and
// yields the defaults. New copies it, so later changes to the caller's slices
// have no effect. Construct it and the structs inside it with field names, as
// minor releases may add fields.
//
// Every boolean is false by default. A field named Disable turns off a whole
// subsystem (Breaker.Disable, Negative.Disable, MissRate.Disable), and a No*
// field turns off one feature inside a subsystem (NoJitter, NoEarlyRefresh, NoHeuristic,
// NoTraceHeaders, NoCacheStatus). Strip* and Ignore change how input is
// handled (Storable.StripSetCookie, CacheGroups.Ignore). The remaining
// booleans switch a behavior on: Key.QuerySort, Key.NormalizePath,
// Breaker.CountStatus500, MissRate.Throttle, Client.HonorRevalidation and
// Experiments.DownstreamKeysOnVariant. The one switch that is not a boolean
// is Bypass.ReportStrippedCookies, which a negative value turns off.
//
// Numeric fields documented as "0: default" cannot be set to zero; zero
// selects the default, and a negative value is rejected with ErrInvalidConfig.
type Config struct {
	// Store holds cached entries. Nil makes New create an in-process memory
	// store capped at 40% of GOMEMLIMIT (clamped to 16 MiB to 8 GiB), or
	// 256 MiB, with a logged warning, when GOMEMLIMIT is unset (FR-MEM-1).
	// Close closes only a store the engine created. A store you pass in is
	// yours to close, after Engine.Close returns.
	Store         store.Store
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
	Experiments   ExperimentsConfig // zero value: no A/B bucketing (docs/10)
	CacheStatus   string            // Cache-Status member name (FR-SRV-9); "": "Weir"
	NoCacheStatus bool              // omit the Cache-Status header (T-27)
	Observer      Observer
	Logger        *slog.Logger   // nil: discard
	Rand          func() float64 // [0, 1), values outside are clamped; safe for concurrent use; nil: rand.Float64
}

// KeyConfig controls which request parts form the cache key (FR-KEY).
type KeyConfig struct {
	QueryDrop      []string // exact names or "prefix*"
	QueryKeep      []string // allowlist; empty means keep all
	QuerySort      bool
	NormalizePath  bool
	Headers        []string // canonicalized with http.CanonicalHeaderKey
	Cookies        []string // order is the forwarded order
	Vary           VaryMode
	VaryAllow      []string // canonicalized; required for sensitive Vary names
	MaxVaryHeaders int      // 0: 8
	MaxVariants    int      // 0: 8
	AcceptEncoding []string // empty: ["gzip"]; lowercased
}

// VaryMode selects how response Vary headers are handled.
type VaryMode uint8

// VaryMode values.
const (
	VaryAuto VaryMode = iota
	VaryStrict
)

// ForwardConfig controls which request headers reach the origin (FR-FWD).
type ForwardConfig struct {
	Mode           ForwardMode
	Allow          []string // canonicalized; added to the trace headers
	NoTraceHeaders bool     // do not forward traceparent, tracestate, X-Request-Id (they are forwarded by default)
}

// ForwardMode selects the forwarding policy.
type ForwardMode uint8

// ForwardMode values.
const (
	// ForwardStrict forwards only keyed, allowed and protocol headers on a
	// cacheable request (FR-FWD-1, INV-1). The default.
	ForwardStrict ForwardMode = iota
	// ForwardAll forwards every request header, cookies included, without
	// keying them, and logs a warning at New. Any storable response built
	// from them (max-age, Expires, s-maxage, public, or a heuristic
	// lifetime) is then shared with every user, a session cookie's page
	// included, unless the origin marks it Cache-Control: private.
	ForwardAll
)

// BypassConfig lists request cookies and headers that skip the cache.
type BypassConfig struct {
	Cookies               []string
	Headers               []string      // canonicalized
	ReportStrippedCookies time.Duration // FR-OBS-5; 0: 5m; negative disables
}

// StorableConfig limits what may be stored (FR-STO).
type StorableConfig struct {
	// Statuses lists the storable statuses. Nil selects the default set.
	// An empty list stores nothing: every response then leaves a
	// hit-for-miss marker, so requests are not coalesced either and only the
	// limiter and the breaker act. Never 206, 304, 500, 502, 503 or 504.
	Statuses       []int
	MaxObjectBytes int64 // 0: 1 MiB, body plus headers
	StripSetCookie bool
	StreamTypes    []string // Content-Type media types streamed like text/event-stream (FR-STR-1)
}

// FreshnessConfig tunes lifetimes, jitter and early refresh (FR-FRS).
type FreshnessConfig struct {
	Jitter            float64 // 0: 0.10 unless NoJitter; [0, 0.5]
	NoJitter          bool
	JitterMinLifetime time.Duration // 0: 10s
	EarlyRefreshBeta  float64       // 0: 1.0
	NoEarlyRefresh    bool
	// HeuristicFraction is the share of the time since Last-Modified used as
	// heuristic freshness (FR-FRS-3). Zero means the default 0.1; set
	// NoHeuristic to turn the heuristic off.
	HeuristicFraction float64
	// NoHeuristic gives a response whose only freshness information is
	// Last-Modified a lifetime of zero, so it is stored (it has a validator)
	// but revalidated before every use. DefaultTTL does not apply to such a
	// response: it applies only to a response with no Last-Modified either.
	NoHeuristic                 bool
	HeuristicMax                time.Duration // 0: 1h
	DefaultTTL                  time.Duration // 0: none
	DefaultStaleWhileRevalidate time.Duration // 0: none
	DefaultStaleIfError         time.Duration // 0: none
	Keep                        time.Duration // 0: 5m; only entries with a validator
}

// CoalesceConfig bounds request coalescing (FR-COA).
type CoalesceConfig struct {
	LeaderMaxAge time.Duration // 0: min(10s, Timeouts.Origin); at most Timeouts.Origin
	// FollowerMaxWait is how long a request waits on another request's fetch
	// before it serves a stale entry that stale-if-error permits. Without
	// one it keeps waiting until the fetch's own bound has passed
	// (Timeouts.Origin plus Limiter.MaxQueueWait) and only then fetches for
	// itself. 0: min(10s, Timeouts.Origin); at most Timeouts.Origin.
	FollowerMaxWait time.Duration
	// HitForMissTTL is how long an unstorable URI is remembered so requests
	// skip coalescing. Zero means the default 30s; there is no way to set a
	// zero TTL today.
	HitForMissTTL time.Duration
}

// LimiterConfig bounds origin concurrency (FR-LIM).
type LimiterConfig struct {
	MaxConcurrent int // 0: 64
	// AdaptiveMax, above MaxConcurrent, lets the limit on concurrent origin
	// fetches grow past MaxConcurrent, up to this, while requests wait for a
	// slot and the origin answers well, and brings it back when the origin
	// fails or slows down (FR-LIM-8). MaxConcurrent stays the floor: it is
	// what the origin is known to take, and the limit returns to it after 10
	// idle seconds. Zero, the default, keeps the limit at MaxConcurrent, and
	// then the origin never sees more than MaxConcurrent requests at once.
	// Finding the origin's limit means crossing it now and then: with this
	// set, a few clients in a busy spell get the origin's own error.
	AdaptiveMax int
	// MaxQueue is the number of fetches that may wait for a slot. Zero means
	// the default 8192; there is no way to set a zero-length queue today.
	// MaxQueueWait, not this count, is what protects clients from a long
	// wait: the count only bounds memory, and a queue too short for what the
	// origin can drain in MaxQueueWait sheds requests it could have served.
	MaxQueue        int
	MaxQueueWait    time.Duration // 0: 5s
	MaxPerPartition int           // 0: 16; clamped to MaxConcurrent
	// PartitionHeadroom is the number of slots that stay free for other
	// partitions, below ReserveForeground, before one partition may run more
	// than MaxPerPartition fetches (FR-LIM-3). A hot path that cannot be coalesced (an
	// uncacheable or over-size response) may use the slots nobody else
	// wants, and falls back to its cap as soon as fewer than this many are
	// free. Zero means MaxPerPartition. A value of MaxConcurrent or more
	// makes MaxPerPartition a strict cap. A partition the miss-rate detector
	// throttles never runs past its cap.
	PartitionHeadroom int
	// ReserveForeground is the number of slots background refresh and Warm
	// may not use. Zero means MaxConcurrent/4, at least 1 when MaxConcurrent
	// is 2 or more; there is no way to reserve none then. It must stay below
	// MaxConcurrent.
	ReserveForeground int
	MaxPerHost        int // 0: off (FR-FAIR-1); caps in-flight fetches per normalized host, in each pool
	// MaxPerClient caps how many requests of one client (Request.Client) may
	// be at the origin, or waiting for it, at once (FR-FAIR-4). Every other
	// cap is keyed on the URL, which the client chooses: a flood of distinct
	// paths has no partition to be capped in. A request over the cap waits
	// up to MaxQueueWait for one of its client's requests to finish and is
	// then shed. Hits are never counted. 0: off, because behind a load
	// balancer every client has one address; set Request.Client from a
	// trusted source before turning it on. An IPv6 client is its /64.
	MaxPerClient int
	MaxUpload    int // 0: MaxConcurrent/4, at least 1; requests with a body use this separate pool (D25)
}

// BreakerConfig tunes the origin circuit breaker (FR-BRK).
type BreakerConfig struct {
	Window         time.Duration // 0: 10s (10 buckets)
	MinRequests    int           // 0: 20
	FailureRatio   float64       // 0: 0.5; (0, 1]
	OpenFor        time.Duration // 0: 1s
	MaxOpenFor     time.Duration // 0: OpenFor (no backoff); at least OpenFor
	HalfOpenProbes int           // 0: 1
	CountStatus500 bool
	Disable        bool
	// MinPartitions is how many distinct partitions (origin plus path) must
	// have failed in the window before the breaker may open for every
	// path. When no fetch in the window succeeded it opens anyway, but with
	// fewer failing partitions than this only for those: other paths are
	// still sent, and the first that succeeds closes it. One failing path
	// with many query strings then cannot open it for every other path
	// (FR-CB-2). During a half-open ramp a failing probe reopens the breaker
	// only once this many partitions' probes failed in that period
	// (FR-CB-4). Requests with a body are never probes. 0: 2; 1 turns the rule
	// off, which is the behavior before v1.1. Set 1 for an origin whose
	// traffic is one path (a single API endpoint): there a total failure is
	// one failing path, and any success elsewhere, a 404 included, would
	// keep the breaker shut.
	MinPartitions int
}

// NegativeConfig tunes negative caching of origin errors (FR-NEG).
type NegativeConfig struct {
	TTL     time.Duration // 0: 2s
	Disable bool
}

// MissRateConfig tunes the miss-rate detector (FR-MR-*).
type MissRateConfig struct {
	Window    time.Duration // 0: 10s
	TopK      int           // 0: 64
	MinMisses int           // 0: 500
	MinRatio  float64       // 0: 0.9; at most 1
	// Throttle caps an anomalous partition at one origin fetch for the
	// following window (FR-MR-3). The tracker cannot tell a flood from a
	// busy path whose responses are never stored or always revalidated
	// (no-store, no-cache, max-age=0, Authorization or Range traffic): past MinMisses such a path is throttled too, and
	// most of its requests are then shed. Run with Throttle off first:
	// every partition the warning names would be capped. Give paths known
	// to be uncacheable a bypass rule; bypassed requests are not counted.
	// No effect with Disable.
	Throttle bool
	Disable  bool
}

// CacheGroupsConfig controls RFC 9875 cache groups. The zero value honors
// them. Ignore switches off Cache-Group-Invalidation, the field with which
// an origin response invalidates groups (FR-INV-2); set it when parties that
// do not trust each other share one host (T-25). Cache-Groups is read either
// way, so Purge by group keeps working (FR-STO-10).
type CacheGroupsConfig struct{ Ignore bool }

// ClientConfig controls client request directives. HonorRevalidation lets
// no-cache and max-age=0 reach the origin (D5).
type ClientConfig struct{ HonorRevalidation bool }

// WarmConfig tunes Engine.Warm.
type WarmConfig struct{ Concurrency int } // 0: min(4, MaxConcurrent-ReserveForeground); at most that

// TimeoutsConfig bounds origin and store calls (FR-TMO).
type TimeoutsConfig struct {
	Origin     time.Duration // 0: 30s
	Background time.Duration // 0: 30s; background refresh and Warm (FR-TMO-1)
	Store      time.Duration // 0: 50ms (remote stores only)
	// StreamIdle bounds a streamed body by idle time, not total time (D26):
	// the stream is cancelled when the origin sends nothing for this long, and
	// when the consumer reads nothing for this long. 0: 60s.
	StreamIdle time.Duration
}

// LimitsConfig bounds request input (FR-VAL-1, FR-VAL-3, FR-STO-10).
type LimitsConfig struct {
	MaxPathBytes        int // 0: 8192
	MaxQueryBytes       int // 0: 8192
	MaxQueryParams      int // 0: 256
	MaxKeyedHeaderBytes int // 0: 1024
	MaxGroups           int // 0: 32
	MaxGroupBytes       int // 0: 128
}

// defaultStatuses is the storable set from 01 §6; 302 and 307 still need
// explicit freshness (D39).
var defaultStatuses = []int{200, 203, 204, 300, 301, 302, 307, 308, 404, 405, 410, 414, 501}

// prepareConfig is the Config half of New: copy, default, canonicalize,
// validate (04 §1.1). It leaves Store nil; New builds the default store.
func prepareConfig(c Config) (Config, error) {
	c.copySlices()
	c.applyDefaults()
	c.canonicalize()
	return c, c.validate()
}

// copySlices detaches every slice from the caller's backing arrays.
func (c *Config) copySlices() {
	for _, p := range []*[]string{
		&c.Key.QueryDrop, &c.Key.QueryKeep, &c.Key.Headers, &c.Key.Cookies,
		&c.Key.VaryAllow, &c.Key.AcceptEncoding, &c.Forward.Allow,
		&c.Bypass.Cookies, &c.Bypass.Headers, &c.Storable.StreamTypes,
	} {
		*p = slices.Clone(*p)
	}
	c.Storable.Statuses = slices.Clone(c.Storable.Statuses)
	c.Experiments.SigningKeys = slices.Clone(c.Experiments.SigningKeys)
	for i, k := range c.Experiments.SigningKeys {
		c.Experiments.SigningKeys[i] = bytes.Clone(k) // the caller may zero or rotate its keys
	}
	c.Experiments.Experiments = slices.Clone(c.Experiments.Experiments)
	for i := range c.Experiments.Experiments {
		c.Experiments.Experiments[i].Variants = slices.Clone(c.Experiments.Experiments[i].Variants)
	}
}

func (c *Config) applyDefaults() {
	orInt(&c.Key.MaxVaryHeaders, 8)
	orInt(&c.Key.MaxVariants, 8)
	if len(c.Key.AcceptEncoding) == 0 {
		c.Key.AcceptEncoding = []string{"gzip"}
	}
	orDur(&c.Bypass.ReportStrippedCookies, 5*time.Minute)
	if c.Storable.Statuses == nil {
		c.Storable.Statuses = slices.Clone(defaultStatuses)
	}
	if c.Storable.MaxObjectBytes == 0 {
		c.Storable.MaxObjectBytes = 1 << 20
	}

	f := &c.Freshness
	switch {
	case f.NoJitter:
		f.Jitter = 0 // consumers read Jitter alone
	case f.Jitter == 0:
		f.Jitter = 0.10
	}
	orDur(&f.JitterMinLifetime, 10*time.Second)
	orFloat(&f.EarlyRefreshBeta, 1.0)
	if f.NoHeuristic {
		f.HeuristicFraction = 0 // httpcc reads the fraction alone
	} else {
		orFloat(&f.HeuristicFraction, 0.1)
	}
	orDur(&f.HeuristicMax, time.Hour)
	orDur(&f.Keep, 5*time.Minute)

	t := &c.Timeouts
	orDur(&t.Origin, 30*time.Second)
	orDur(&t.Background, 30*time.Second)
	orDur(&t.Store, 50*time.Millisecond)
	orDur(&t.StreamIdle, 60*time.Second)

	// Coalesce defaults follow a short origin timeout instead of failing
	// validation against it; explicit values above it are still rejected.
	coalesceDefault := 10 * time.Second
	if t.Origin > 0 {
		coalesceDefault = min(coalesceDefault, t.Origin)
	}
	orDur(&c.Coalesce.LeaderMaxAge, coalesceDefault)
	orDur(&c.Coalesce.FollowerMaxWait, coalesceDefault)
	orDur(&c.Coalesce.HitForMissTTL, 30*time.Second)

	l := &c.Limiter
	orInt(&l.MaxConcurrent, 64)
	orInt(&l.MaxQueue, 8192)
	orDur(&l.MaxQueueWait, 5*time.Second)
	orInt(&l.MaxPerPartition, 16)
	if l.MaxConcurrent > 0 {
		l.MaxPerPartition = min(l.MaxPerPartition, l.MaxConcurrent)
		orInt(&l.PartitionHeadroom, l.MaxPerPartition)
	}
	if l.ReserveForeground == 0 && l.MaxConcurrent >= 2 {
		l.ReserveForeground = max(1, l.MaxConcurrent/4)
	}
	orInt(&l.MaxUpload, max(1, l.MaxConcurrent/4))

	b := &c.Breaker
	orDur(&b.Window, 10*time.Second)
	orInt(&b.MinRequests, 20)
	orFloat(&b.FailureRatio, 0.5)
	orDur(&b.OpenFor, time.Second)
	orDur(&b.MaxOpenFor, b.OpenFor) // FR-CB-3: no backoff unless asked for
	orInt(&b.HalfOpenProbes, 1)
	orInt(&b.MinPartitions, 2)

	orDur(&c.Negative.TTL, 2*time.Second)

	m := &c.MissRate
	orDur(&m.Window, 10*time.Second)
	orInt(&m.TopK, 64)
	orInt(&m.MinMisses, 500)
	orFloat(&m.MinRatio, 0.9)

	// More warm workers than slots outside the reserve can never fetch at
	// once; they would only hold queue places (FR-WRM-1).
	orInt(&c.Warm.Concurrency, min(4, max(1, l.MaxConcurrent-l.ReserveForeground)))

	lim := &c.Limits
	orInt(&lim.MaxPathBytes, 8192)
	orInt(&lim.MaxQueryBytes, 8192)
	orInt(&lim.MaxQueryParams, 256)
	orInt(&lim.MaxKeyedHeaderBytes, 1024)
	orInt(&lim.MaxGroups, 32)
	orInt(&lim.MaxGroupBytes, 128)

	c.Experiments.applyDefaults()
	if c.CacheStatus == "" {
		c.CacheStatus = "Weir"
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Rand == nil {
		c.Rand = rand.Float64
	} else {
		c.Rand = clampRand(c.Rand)
	}
}

// canonicalize rewrites names to the form requests are matched in and drops
// repeats, first occurrence first, so each input is keyed and forwarded once.
func (c *Config) canonicalize() {
	for _, p := range []*[]string{&c.Key.Headers, &c.Key.VaryAllow, &c.Forward.Allow, &c.Bypass.Headers} {
		*p = dedupe(*p, http.CanonicalHeaderKey)
	}
	c.Key.AcceptEncoding = dedupe(c.Key.AcceptEncoding, strings.ToLower)
	c.Key.Cookies = dedupe(c.Key.Cookies, nil)       // cookie names are case-sensitive
	c.Bypass.Cookies = dedupe(c.Bypass.Cookies, nil) // cookie names are case-sensitive
	// RFC 9110 §8.3.1: a media type's type and subtype compare case-insensitively.
	c.Storable.StreamTypes = dedupe(c.Storable.StreamTypes, strings.ToLower)
}

// dedupe applies norm (when non-nil) to each element in place and removes
// later repeats. The config is bounded by what the operator wrote.
func dedupe(s []string, norm func(string) string) []string {
	out := s[:0]
	for _, v := range s {
		if norm != nil {
			v = norm(v)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// validate applies the FR-LCY-1 rules that need no store. The store-size rule
// (MaxObjectBytes against store.MaxObjectBytes) runs in New once the store
// exists.
func (c *Config) validate() error {
	// D-R8: a field that sizes a preallocated structure, a per-request scan
	// or a queue walk has a ceiling, so a typo is an error at New and not an
	// out-of-memory kill or a lock held for seconds. max 0: no ceiling.
	for _, f := range []struct {
		name string
		v    int64
		max  int64
	}{
		{"Key.MaxVaryHeaders", int64(c.Key.MaxVaryHeaders), 64},
		{"Key.MaxVariants", int64(c.Key.MaxVariants), 256},
		{"Storable.MaxObjectBytes", c.Storable.MaxObjectBytes, 0},
		{"Freshness.JitterMinLifetime", int64(c.Freshness.JitterMinLifetime), 0},
		{"Freshness.HeuristicMax", int64(c.Freshness.HeuristicMax), 0},
		{"Freshness.DefaultTTL", int64(c.Freshness.DefaultTTL), 0},
		{"Freshness.DefaultStaleWhileRevalidate", int64(c.Freshness.DefaultStaleWhileRevalidate), 0},
		{"Freshness.DefaultStaleIfError", int64(c.Freshness.DefaultStaleIfError), 0},
		{"Freshness.Keep", int64(c.Freshness.Keep), 0},
		{"Coalesce.LeaderMaxAge", int64(c.Coalesce.LeaderMaxAge), 0},
		{"Coalesce.FollowerMaxWait", int64(c.Coalesce.FollowerMaxWait), 0},
		{"Coalesce.HitForMissTTL", int64(c.Coalesce.HitForMissTTL), 0},
		{"Limiter.MaxConcurrent", int64(c.Limiter.MaxConcurrent), 1 << 16},
		{"Limiter.AdaptiveMax", int64(c.Limiter.AdaptiveMax), 1 << 16},
		{"Limiter.MaxQueue", int64(c.Limiter.MaxQueue), 1 << 16},
		{"Limiter.MaxQueueWait", int64(c.Limiter.MaxQueueWait), 0},
		{"Limiter.MaxPerPartition", int64(c.Limiter.MaxPerPartition), 0},
		{"Limiter.PartitionHeadroom", int64(c.Limiter.PartitionHeadroom), 0},
		{"Limiter.ReserveForeground", int64(c.Limiter.ReserveForeground), 0},
		{"Limiter.MaxPerHost", int64(c.Limiter.MaxPerHost), 0},
		{"Limiter.MaxPerClient", int64(c.Limiter.MaxPerClient), 0},
		{"Limiter.MaxUpload", int64(c.Limiter.MaxUpload), 0},
		{"Breaker.Window", int64(c.Breaker.Window), 0},
		{"Breaker.MinRequests", int64(c.Breaker.MinRequests), 0},
		{"Breaker.OpenFor", int64(c.Breaker.OpenFor), 0},
		{"Breaker.MaxOpenFor", int64(c.Breaker.MaxOpenFor), 0},
		{"Breaker.HalfOpenProbes", int64(c.Breaker.HalfOpenProbes), 0},
		{"Breaker.MinPartitions", int64(c.Breaker.MinPartitions), 0},
		{"Negative.TTL", int64(c.Negative.TTL), int64(time.Hour)},
		{"MissRate.Window", int64(c.MissRate.Window), 0},
		{"MissRate.TopK", int64(c.MissRate.TopK), 4096},
		{"MissRate.MinMisses", int64(c.MissRate.MinMisses), 0},
		{"Warm.Concurrency", int64(c.Warm.Concurrency), 0},
		{"Timeouts.Origin", int64(c.Timeouts.Origin), 0},
		{"Timeouts.Background", int64(c.Timeouts.Background), 0},
		{"Timeouts.Store", int64(c.Timeouts.Store), 0},
		{"Timeouts.StreamIdle", int64(c.Timeouts.StreamIdle), 0},
		{"Limits.MaxPathBytes", int64(c.Limits.MaxPathBytes), 1 << 20},
		{"Limits.MaxQueryBytes", int64(c.Limits.MaxQueryBytes), 1 << 20},
		{"Limits.MaxQueryParams", int64(c.Limits.MaxQueryParams), 1 << 16},
		{"Limits.MaxKeyedHeaderBytes", int64(c.Limits.MaxKeyedHeaderBytes), 1 << 16},
		{"Limits.MaxGroups", int64(c.Limits.MaxGroups), 1024},
		{"Limits.MaxGroupBytes", int64(c.Limits.MaxGroupBytes), 4096},
	} {
		if f.v < 0 {
			return invalid(f.name, "negative")
		}
		if f.max > 0 && f.v > f.max {
			return invalid(f.name, fmt.Sprintf("above %d", f.max))
		}
	}
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"Freshness.EarlyRefreshBeta", c.Freshness.EarlyRefreshBeta},
		{"Freshness.HeuristicFraction", c.Freshness.HeuristicFraction},
		{"MissRate.MinRatio", c.MissRate.MinRatio},
	} {
		if !(f.v >= 0) || math.IsInf(f.v, 1) { // NaN fails every comparison
			return invalid(f.name, "negative or not finite")
		}
	}
	if j := c.Freshness.Jitter; !(j >= 0 && j <= 0.5) {
		return invalid("Freshness.Jitter", "outside [0, 0.5]")
	}
	if r := c.Breaker.FailureRatio; !(r > 0 && r <= 1) {
		return invalid("Breaker.FailureRatio", "outside (0, 1]")
	}
	// FR-MR-2: misses never exceed requests, so a ratio above 1 would turn
	// detection, and Throttle with it, off without a word.
	if c.MissRate.MinRatio > 1 {
		return invalid("MissRate.MinRatio", "above 1")
	}
	if c.Key.Vary > VaryStrict {
		return invalid("Key.Vary", "unknown mode")
	}
	if c.Forward.Mode > ForwardAll {
		return invalid("Forward.Mode", "unknown mode")
	}
	if err := c.validateExperiments(); err != nil {
		return err
	}
	if l := &c.Limiter; l.AdaptiveMax != 0 && l.AdaptiveMax < l.MaxConcurrent {
		// A ceiling below the floor (FR-LIM-8).
		return invalid("Limiter.AdaptiveMax", "below Limiter.MaxConcurrent")
	}
	if l := &c.Limiter; l.ReserveForeground > 0 && l.ReserveForeground >= l.MaxConcurrent {
		// No slot would be left for background refresh or Warm (FR-LIM-4).
		return invalid("Limiter.ReserveForeground", "not below Limiter.MaxConcurrent")
	}
	if l := &c.Limiter; c.Warm.Concurrency > max(1, l.MaxConcurrent-l.ReserveForeground) {
		return invalid("Warm.Concurrency", "above Limiter.MaxConcurrent - Limiter.ReserveForeground")
	}
	if c.Coalesce.LeaderMaxAge > c.Timeouts.Origin {
		return invalid("Coalesce.LeaderMaxAge", "above Timeouts.Origin")
	}
	if c.Coalesce.FollowerMaxWait > c.Timeouts.Origin {
		return invalid("Coalesce.FollowerMaxWait", "above Timeouts.Origin")
	}
	if c.Breaker.MaxOpenFor < c.Breaker.OpenFor {
		// A reopen would be shorter than the first open (FR-CB-3).
		return invalid("Breaker.MaxOpenFor", "below Breaker.OpenFor")
	}
	for _, s := range c.Storable.Statuses {
		switch {
		case s < 200 || s > 599:
			return invalid("Storable.Statuses", fmt.Sprintf("%d is not a final status code", s))
		case s == 206 || s == 304 || s == 500 || s == 502 || s == 503 || s == 504:
			// These have dedicated handling and are never stored as entries.
			return invalid("Storable.Statuses", fmt.Sprintf("%d cannot be stored", s))
		}
	}
	// CacheStatus becomes an RFC 9211 member name, so it must be an sf-token
	// (RFC 9651 §3.3.4) or every response carries a malformed field.
	if !isSFToken(c.CacheStatus) {
		return invalid("CacheStatus", "not a structured-field token")
	}
	for _, f := range []struct {
		name  string
		names []string
	}{
		// A header name that is not a token never matches a request header,
		// so the entry would silently do nothing (for example "Authorization ").
		{"Key.Headers", c.Key.Headers},
		{"Key.VaryAllow", c.Key.VaryAllow},
		{"Forward.Allow", c.Forward.Allow},
		{"Bypass.Headers", c.Bypass.Headers},
		// T-3: a separator in a cookie name would split into extra cookies in
		// the rewritten Cookie header, forwarding a pair that is not keyed.
		{"Key.Cookies", c.Key.Cookies},
		{"Bypass.Cookies", c.Bypass.Cookies},
		// T-13: the chosen coding becomes the forwarded Accept-Encoding value.
		{"Key.AcceptEncoding", c.Key.AcceptEncoding},
	} {
		for _, n := range f.names {
			if !isToken(n) {
				return invalid(f.name, fmt.Sprintf("%q is not a token", n))
			}
		}
	}
	// T-1, FR-FWD-1: an entry that can never take effect is refused, so the
	// operator learns the list is wrong instead of trusting it.
	for _, n := range c.Key.Headers {
		if keys.Unforwardable(n) {
			return invalid("Key.Headers", fmt.Sprintf("%q is never forwarded, so it cannot be keyed%s", n, cookieHint(n, "Key.Cookies")))
		}
	}
	if slices.Contains(c.Key.AcceptEncoding, "*") {
		return invalid("Key.AcceptEncoding", `"*" names no coding`)
	}
	for _, n := range c.Key.Cookies {
		if slices.Contains(c.Bypass.Cookies, n) {
			return invalid("Key.Cookies", fmt.Sprintf("%q is also in Bypass.Cookies, which wins", n))
		}
	}
	for _, f := range []struct {
		name string
		list []string
	}{{"Key.QueryDrop", c.Key.QueryDrop}, {"Key.QueryKeep", c.Key.QueryKeep}} {
		if slices.Contains(f.list, "") {
			return invalid(f.name, "empty name")
		}
	}
	for _, n := range c.Key.QueryKeep {
		if slices.Contains(c.Key.QueryDrop, n) {
			return invalid("Key.QueryKeep", fmt.Sprintf("%q is also in Key.QueryDrop, which wins", n))
		}
	}
	// An empty entry matched every response without a Content-Type and
	// silently stopped storing them.
	for _, t := range c.Storable.StreamTypes {
		typ, sub, ok := strings.Cut(t, "/")
		if !ok || !isToken(typ) || !isToken(sub) {
			return invalid("Storable.StreamTypes", fmt.Sprintf("%q is not a media type", t))
		}
	}
	if c.Breaker.HalfOpenProbes > c.Limiter.MaxConcurrent {
		return invalid("Breaker.HalfOpenProbes", "above Limiter.MaxConcurrent")
	}
	for _, n := range c.Forward.Allow {
		switch {
		case slices.Contains(c.Key.Headers, n):
			return invalid("Forward.Allow", fmt.Sprintf("%q is keyed and already forwarded", n))
		case keys.Unforwardable(n):
			return invalid("Forward.Allow", fmt.Sprintf("%q is never forwarded%s", n, cookieHint(n, "Key.Cookies")))
		}
	}
	// A typed nil passes a nil interface check and panics on first use.
	if isTypedNil(c.Observer) {
		return invalid("Observer", "typed nil")
	}
	if isTypedNil(c.Store) {
		return invalid("Store", "typed nil")
	}
	return nil
}

// isTypedNil reports whether v is a non-nil interface holding a nil value.
func isTypedNil(v any) bool {
	if v == nil {
		return false
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

// cookieHint points a rejected Cookie entry at the setting that forwards
// cookies: only keyed ones go (FR-KEY-6).
func cookieHint(name, field string) string {
	if name == "Cookie" {
		return "; list cookie names in " + field
	}
	return ""
}

func invalid(field, reason string) error {
	return fmt.Errorf("%w: field %s: %s", ErrInvalidConfig, field, reason)
}

// isToken reports whether s is an RFC 9110 §5.6.2 token.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isTchar(s[i]) {
			return false
		}
	}
	return true
}

func isTchar(b byte) bool {
	switch {
	case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
}

// isSFToken reports whether s is an RFC 9651 §3.3.4 sf-token:
// ( ALPHA / "*" ) *( tchar / ":" / "/" ).
func isSFToken(s string) bool {
	if s == "" {
		return false
	}
	if c := s[0]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '*' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isTchar(s[i]) && s[i] != ':' && s[i] != '/' {
			return false
		}
	}
	return true
}

func orInt(p *int, d int) {
	if *p == 0 {
		*p = d
	}
}

func orDur(p *time.Duration, d time.Duration) {
	if *p == 0 {
		*p = d
	}
}

// clampRand keeps a caller's Rand inside [0, 1). Outside it, early refresh
// takes the log of zero or a negative number (+Inf or NaN): every hit would
// refresh, or none would.
func clampRand(r func() float64) func() float64 {
	return func() float64 {
		u := r()
		switch {
		case u >= 0 && u < 1:
			return u
		case u >= 1:
			return math.Nextafter(1, 0)
		}
		return 0 // negative or NaN
	}
}

func orFloat(p *float64, d float64) {
	if *p == 0 {
		*p = d
	}
}
