package weir

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AshwinSathian/weir/internal/breaker"
	"github.com/AshwinSathian/weir/internal/coalesce"
	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/internal/limiter"
	"github.com/AshwinSathian/weir/internal/missrate"
	"github.com/AshwinSathian/weir/store"
	"github.com/AshwinSathian/weir/store/memory"
)

// Origin produces responses for forwarded requests. Fetch must honor ctx:
// return promptly once ctx is done, and make body reads fail after that.
// Close depends on it (FR-LCY-2). Fetch may be called after the request that
// triggered it has finished (background refresh), and concurrently.
type Origin interface {
	Fetch(ctx context.Context, req *Request) (*Response, error)
}

// OriginFunc adapts a function to the Origin interface.
type OriginFunc func(ctx context.Context, req *Request) (*Response, error)

// Fetch calls f.
func (f OriginFunc) Fetch(ctx context.Context, req *Request) (*Response, error) { return f(ctx, req) }

// Engine makes shared-cache decisions per request (04 §6.1). It is safe for
// concurrent use (FR-LCY-3).
//
// Use one Engine per upstream. The circuit breaker, the negative cache and
// the origin limit judge one origin's health (FR-CB-1): an Engine that fronts
// two independent backends opens its breaker for both when one fails. Serve
// takes the Origin per call because an adapter's origin can be per request
// (Caddy's next handler), not so that one Engine can front several backends.
type Engine struct {
	cfg       Config      // defaults applied, immutable after New
	kcfg      keys.Config // compiled from cfg
	kcfgWarm  keys.Config // kcfg, but Warm always stores the control variant (E6)
	kcfgPurge keys.Config // kcfg without assignment: purges use URI tags, which no variant changes
	sg        *storeGuard
	ownStore  bool
	flights   coalesce.Table
	lim       *limiter.Limiter
	upl       *limiter.Limiter          // requests with a body (FR-LIM-7)
	gate      *limiter.Limiter          // per-client admission, keyed by client; nil when MaxPerClient is 0 (FR-FAIR-4)
	cb        *breaker.Breaker          // nil when Breaker.Disable
	mode      atomic.Pointer[modeState] // nil: ModeNormal (FR-MODE-1)
	cr        *cookieReport             // nil when disabled (FR-OBS-5)
	mr        *missrate.Tracker         // nil when MissRate.Disable
	badGroup  sync.Once                 // one warning for invalid Cache-Group-Invalidation (FR-OBS-3)
	// exactInvalidation: one primary key leads to every stored response of a
	// URI (no keyed header, keyed cookie or experiment), and the store is in
	// this process and counts the fetches in progress for every engine that
	// shares it (store.FetchTracker). Set once by New (needsEpoch, FR-INV-1).
	// Engines that share a store are assumed to share these key settings, as
	// the Caddy adapter's pool arranges outside the seconds of a reload.
	exactInvalidation bool

	mu        sync.RWMutex // orders setting closed (write) against wg.Add in goBackground (read)
	closed    atomic.Bool  // written under mu; read without it on the Serve path
	closeDone chan struct{}
	cbWaiting atomic.Int64    // requests waiting for a half-open probe (breakerAdmit); at most MaxQueue/4
	bgCtx     context.Context // canceled after Close's grace period
	// waitCtx ends when Close begins. A refresh waiting for a slot gives up
	// then: Close's grace period is for fetches that have started, not for
	// working off a backlog against the origin.
	waitCtx    context.Context
	waitCancel context.CancelFunc
	bgCancel   context.CancelFunc
	wg         sync.WaitGroup // every engine-owned goroutine (04 §12)
	// owed is the keys whose stale-while-revalidate refresh is waiting for
	// a slot or running, so repeated stale hits queue one (FR-LIM-4). Each
	// has a goroutine in wg; at most Limiter.MaxQueue wait, plus those
	// between this map and the limiter.
	owedMu sync.Mutex
	owed   map[store.Key]struct{}
}

// New validates cfg, applies defaults and returns a ready engine. It returns
// an error wrapping ErrInvalidConfig for any invalid field (FR-LCY-1).
func New(cfg Config) (*Engine, error) {
	c, err := prepareConfig(cfg)
	if err != nil {
		return nil, err
	}
	if c.Observer != nil {
		c.Observer = &guardedObserver{obs: c.Observer, log: c.Logger}
	}
	own := c.Store == nil
	if own {
		n, fromLimit := defaultStoreBytes(debug.SetMemoryLimit(-1))
		if !fromLimit {
			c.Logger.Warn("weir: no GOMEMLIMIT set; the memory store uses 256 MiB. Set GOMEMLIMIT to size it at 40% of the limit")
		}
		mc := memory.Config{MaxBytes: n, Shards: memory.Shards(n, c.Storable.MaxObjectBytes)}
		if obs := c.Observer; obs != nil {
			// 04 §9.2: Status is how many records left the queue Reason names.
			mc.OnEvict = func(queue string, n int) {
				emit(obs, Event{Kind: EvEvict, Time: time.Now(), Status: n, Reason: queue})
			}
		}
		m, err := memory.New(mc)
		if err != nil {
			return nil, err
		}
		c.Store = m
	}
	if sz, ok := c.Store.(store.Sizer); ok && c.Storable.MaxObjectBytes > sz.MaxObjectBytes() {
		if own {
			// A cancelled context makes CloseContext skip the snapshot, so a
			// failed construction cannot replace a good snapshot with an
			// empty store's.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = closeStore(ctx, c.Store)
		}
		return nil, invalid("Storable.MaxObjectBytes", fmt.Sprintf("above the store's limit of %d", sz.MaxObjectBytes()))
	}
	warnForwarding(c)
	e := &Engine{cfg: c, kcfg: keysConfig(&c), sg: newStoreGuard(c.Store, c.Timeouts.Store, c.Observer), ownStore: own, cr: newCookieReport(&c), closeDone: make(chan struct{})}
	e.sg.spawn = e.goBackground
	e.kcfgWarm, e.kcfgPurge = e.kcfg, e.kcfg
	e.experimentsKeys()
	e.exactInvalidation = e.sg.fetches != nil && !e.sg.remote && len(c.Key.Headers) == 0 && len(c.Key.Cookies) == 0 && e.kcfg.Assign == nil
	l := &c.Limiter
	e.lim = limiter.New(limiter.Config{
		Max: l.MaxConcurrent, MaxQueue: l.MaxQueue, PerPartition: l.MaxPerPartition, PerHost: l.MaxPerHost,
		Reserve: l.ReserveForeground, MaxWait: l.MaxQueueWait, Headroom: l.PartitionHeadroom,
		Ceiling: l.AdaptiveMax,
	})
	// Only foreground pass requests carry a body, so the upload pool has no
	// reserve (04 §14). T-39: one path gets at most half of it, so slow
	// uploads to one URL leave slots for uploads to the others.
	e.upl = limiter.New(limiter.Config{
		Max: l.MaxUpload, MaxQueue: l.MaxQueue, PerPartition: min(l.MaxPerPartition, max(1, l.MaxUpload/2)),
		PerHost: l.MaxPerHost, MaxWait: l.MaxQueueWait,
	})
	if l.MaxPerClient > 0 {
		// The limiter with the client as its partition and no global cap of
		// its own: at most MaxPerClient of one client's requests pass, the
		// rest queue behind them. Only clients over their cap ever queue, so
		// they are the only ones a full queue sheds. It has no global cap:
		// a place is held by a request in Serve (at the origin, or waiting on
		// another request's flight), so the places held are bounded by the
		// caller's concurrent Serve calls and the queue by MaxQueue (P5).
		e.gate = limiter.New(limiter.Config{
			Max: math.MaxInt32, MaxQueue: l.MaxQueue, PerPartition: l.MaxPerClient, MaxWait: l.MaxQueueWait,
		})
	}
	if b := &c.Breaker; !b.Disable {
		e.cb = breaker.New(breaker.Config{
			Window: b.Window, MinRequests: b.MinRequests, FailureRatio: b.FailureRatio,
			OpenFor: b.OpenFor, MaxOpenFor: b.MaxOpenFor, HalfOpenProbes: b.HalfOpenProbes,
			RampTo: c.Limiter.MaxConcurrent, // closed means the whole budget is admitted (FR-CB-4)
			// A minute, as in v1.1, or longer for a long origin timeout: a probe must
			// be able to time out and be recorded before its period is given up.
			HalfOpenFor:    max(time.Minute, c.Timeouts.Origin+c.Limiter.MaxQueueWait),
			CountStatus500: b.CountStatus500, MinPartitions: b.MinPartitions,
		}, c.Rand, e.breakerChanged)
	}
	if m := &c.MissRate; !m.Disable {
		e.mr = missrate.New(missrate.Config{
			Window: m.Window, TopK: m.TopK, MinMisses: m.MinMisses, MinRatio: m.MinRatio,
		}, e.missWindow)
	}
	e.bgCtx, e.bgCancel = context.WithCancel(context.Background())
	e.waitCtx, e.waitCancel = context.WithCancel(e.bgCtx)
	return e, nil
}

// breakerChanged reports a breaker transition (FR-CB-6).
func (e *Engine) breakerChanged(from, to breaker.State) {
	emit(e.cfg.Observer, Event{Kind: EvBreakerState, Time: time.Now(), Reason: to.String()})
	e.cfg.Logger.Info("weir: origin breaker", "from", from.String(), "to", to.String())
}

// defaultStoreBytes sizes the default memory store from the Go memory limit
// (FR-MEM-1): 40% of it, clamped to [16 MiB, 8 GiB], or 256 MiB when no
// limit is set. It reports whether the limit was used.
func defaultStoreBytes(limit int64) (int64, bool) {
	if limit == math.MaxInt64 {
		return 256 << 20, false
	}
	return min(max(limit/5*2, 16<<20), 8<<30), true
}

// warnForwarding logs forwarding settings that send unkeyed credentials to
// the origin (R-3).
func warnForwarding(c Config) {
	if c.Forward.Mode == ForwardAll {
		c.Logger.Warn("weir: Forward.Mode is ForwardAll; unkeyed request headers reach the origin")
	}
	for _, h := range c.Forward.Allow {
		switch h {
		case "Cookie", "Authorization", "Proxy-Authorization":
			c.Logger.Warn("weir: Forward.Allow forwards a credential header without keying it", "header", h)
		}
	}
}

// goBackground runs f on an engine-owned goroutine with the background
// context, which Close cancels after its grace period. It reports false,
// without running f, once the engine is closed.
func (e *Engine) goBackground(f func(context.Context)) bool {
	// A read lock: flights starting at once do not queue behind each other,
	// and Close's write lock still excludes every one of them.
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed.Load() {
		return false
	}
	e.wg.Go(func() { f(e.bgCtx) })
	return true
}

// closeAbandon is how long Close waits for engine goroutines after it has
// cancelled them (FR-LCY-2).
const closeAbandon = 5 * time.Second

var errCloseAbandoned = errors.New("weir: close: engine goroutines still running after cancellation (an Origin ignores its context)")

// Close rejects new Serve calls with ErrClosed, waits for engine goroutines
// until ctx is done, then cancels the rest and waits up to 5 s more for them
// (FR-LCY-2). It returns ctx's error when the grace period ran out. An Origin
// that honors its context has returned by then; one that does not would hold
// Close forever, so Close gives up on its goroutines, says so in the error it
// returns, and leaves them to end when that Origin does. It closes the store
// only if the engine created it. Later calls wait for the first until their
// own ctx is done and return nil or ctx's error.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	first := !e.closed.Swap(true)
	e.mu.Unlock()
	if !first {
		select {
		case <-e.closeDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer close(e.closeDone)
	e.waitCancel() // refreshes still waiting for a slot are dropped (FR-LIM-4)
	// No wg.Add can follow: goBackground checks closed under mu.
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	var graceErr error
	select {
	case <-done:
	case <-ctx.Done():
		graceErr = ctx.Err()
	}
	e.bgCancel()
	var abandoned error
	t := time.NewTimer(closeAbandon)
	select {
	case <-done:
		t.Stop()
	case <-t.C:
		abandoned = errCloseAbandoned
	}
	var storeErr error
	if e.ownStore {
		if ctx.Err() != nil {
			// The drain used the whole grace period. Skipping the snapshot
			// would lose the cache, so the store gets its own bounded budget
			// (SnapshotTimeout) instead of a spent context.
			storeErr = e.sg.s.Close()
		} else {
			storeErr = closeStore(ctx, e.sg.s)
		}
	}
	return errors.Join(graceErr, abandoned, storeErr)
}

// closeStore closes s, bounding a snapshot write by the caller's grace period
// when the store supports it (FR-SNP-1, LLD 13.3).
func closeStore(ctx context.Context, s store.Store) error {
	if c, ok := s.(interface{ CloseContext(context.Context) error }); ok {
		return c.CloseContext(ctx)
	}
	return s.Close()
}

// normalizeResponse fills a nil Header or Body, which adapters rely on,
// and canonicalizes header keys, merging duplicates.
func normalizeResponse(r *Response) {
	if r.Header == nil {
		r.Header = http.Header{}
	}
	r.Header = keys.CanonicalHeader(r.Header)
	if r.Body == nil {
		r.Body = http.NoBody
	}
}
