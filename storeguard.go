package weir

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AshwinSathian/weir/store"
)

// Store breaker settings (FR-STF-2).
const (
	storeBreakerFails = 5
	storeBackoffFirst = time.Second
	storeBackoffCap   = 30 * time.Second
	// storeBreakerScore opens the breaker. A failure adds 2 and a success
	// takes 1 away, so 5 failures in a row open it, and so does a store
	// that fails more than a third of its calls for long enough (STO-9).
	storeBreakerScore = 2 * storeBreakerFails
)

// entryOwnTags is how many leading Entry.Tags belong to one entry: global
// and URI. buildEntry appends the path tag (D-R10) and the group tags after
// them; those are shared by many entries.
const entryOwnTags = 2

// errStoreTimeout is the cause set on a remote call's Timeouts.Store
// deadline, so a deadline from the caller's context is not counted.
var errStoreTimeout = errors.New("weir: store timeout")

// storeGuard bounds the engine's store calls (04 §5.2): a Timeouts.Store
// deadline for remote stores only (FR-STF-1) and a breaker that skips the
// store once failures outweigh successes (storeBreakerScore), then admits
// one probe per open period (FR-STF-2).
type storeGuard struct {
	s       store.Store
	shared  store.SharedTagEpochs // nil when the store lacks the capability
	vary    store.VarySetter      // nil when the store lacks the capability
	fetches store.FetchTracker    // nil when the store lacks the capability (FR-INV-1)
	locker  store.Locker          // nil when the store lacks the capability (FR-COA-11)
	remote  bool
	timeout time.Duration
	obs     Observer
	fails   atomic.Int32 // failure score; read without mu so a healthy store's calls never lock

	mu      sync.Mutex
	openTil time.Time
	backoff time.Duration // 1s doubling to 30s
	probing bool          // a half-open probe was admitted and has not answered

	// Invalidation epochs whose write failed (D-R3), applied to this
	// engine's lookups and retried until the store takes them. Bounded by
	// pendingMax; past it a local floor per mode applies to this node's
	// older entries instead, never cleared and never written to the store.
	pmu      sync.Mutex
	pend     map[store.Tag]store.Epoch
	floor    [store.EpochHard + 1]time.Time // per mode: local floors past pendingMax; never written to the store
	hasFloor bool
	active   atomic.Bool  // pend or a floor is non-empty; read without pmu on every epoch check
	retryAt  atomic.Int64 // unix nanoseconds before which no retry starts
	spawn    func(func(context.Context)) bool
}

// pendingMax bounds the failed invalidations kept for retry (P5, NFR-3).
const pendingMax = 1024

// pendingRetry is the least time between two retries of pending epochs.
const pendingRetry = time.Second

func newStoreGuard(s store.Store, timeout time.Duration, obs Observer) *storeGuard {
	sh, _ := s.(store.SharedTagEpochs)
	vs, _ := s.(store.VarySetter)
	ft, _ := s.(store.FetchTracker)
	lk, _ := s.(store.Locker)
	return &storeGuard{s: s, shared: sh, vary: vs, fetches: ft, locker: lk, remote: s.Info().Remote, timeout: timeout, obs: obs, backoff: storeBackoffFirst}
}

func (g *storeGuard) get(ctx context.Context, k store.Key) (*store.Entry, error) {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	ent, err := g.s.Get(ctx, k)
	if err == nil && !servableStatus(ent) {
		// NFR-2: a record whose status net/http cannot write (it panics
		// below 100) is a miss, not a crash. Only a remote writer or a
		// hand-made snapshot can produce one.
		ent, err = nil, store.ErrNotFound
	}
	return ent, g.exit(ctx, "get", err)
}

// servableStatus reports whether a response or negative entry carries a
// status the engine could have stored: safeFetch rejects anything below 200,
// and net/http cannot write a final status below 100 at all. Other kinds
// have none.
func servableStatus(ent *store.Entry) bool {
	if ent == nil || (ent.Kind != store.KindResponse && ent.Kind != store.KindNegative) {
		return true
	}
	return ent.Status >= 200 && ent.Status <= 999
}

func (g *storeGuard) set(ctx context.Context, k store.Key, ent *store.Entry) error {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return g.exit(ctx, "set", g.s.Set(ctx, k, ent))
}

func (g *storeGuard) del(ctx context.Context, k store.Key) error {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return g.exit(ctx, "delete", g.s.Delete(ctx, k))
}

// lock is store.Locker.Lock under the same gate. The caller has checked
// g.locker.
func (g *storeGuard) lock(ctx context.Context, k store.Key, ttl time.Duration) (func(), bool, error) {
	ctx, cancel, err := g.enterNoProbe(ctx)
	if err != nil {
		return nil, false, err
	}
	defer cancel()
	release, ok, err := g.locker.Lock(ctx, k, ttl)
	return release, ok, g.exitFailOnly(ctx, err)
}

// held is store.Locker.Held under the same gate.
func (g *storeGuard) held(ctx context.Context, k store.Key) (bool, error) {
	ctx, cancel, err := g.enterNoProbe(ctx)
	if err != nil {
		return false, err
	}
	defer cancel()
	ok, err := g.locker.Held(ctx, k)
	return ok, g.exitFailOnly(ctx, err)
}

// exitFailOnly is exit for the lock calls: a failure counts toward the store
// breaker, a success does not reset it. A store whose lock is off answers
// without asking the server, and that answer says nothing about the server's
// health (FR-STF-2).
func (g *storeGuard) exitFailOnly(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, store.ErrNotFound) {
		return err
	}
	return g.exit(ctx, "lock", err)
}

// setVarySpec is store.VarySetter.SetVarySpec under the same gate. The
// caller has checked g.vary.
func (g *storeGuard) setVarySpec(ctx context.Context, k store.Key, prev, next *store.Entry) (bool, error) {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		return false, err
	}
	defer cancel()
	ok, err := g.vary.SetVarySpec(ctx, k, prev, next)
	return ok, g.exit(ctx, "set", err)
}

func (g *storeGuard) newestEpoch(ctx context.Context, tags []store.Tag, since time.Time) (store.Epoch, bool, error) {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		// The breaker refused the call: a pending invalidation still applies.
		if ep, ok := g.withPending(tags, since, store.Epoch{}, false); ok {
			return ep, true, nil
		}
		return store.Epoch{}, false, err
	}
	defer cancel()
	var ep store.Epoch
	var ok bool
	if g.shared != nil && len(tags) > entryOwnTags {
		// Entry.Tags is [global, URI, groups...] (04 §3): group tags are
		// shared by many entries and never carry an invalid epoch (T-29).
		ep, ok, err = g.shared.NewestEpochShared(ctx, tags[:entryOwnTags], tags[entryOwnTags:], since)
	} else {
		ep, ok, err = g.s.NewestEpoch(ctx, tags, since)
	}
	if err = g.exit(ctx, "epoch", err); err != nil {
		ep, ok = store.Epoch{}, false
	}
	// A pending invalidation applies even when the store did not answer:
	// T-9 fails open on an epoch error, and this one is known.
	if ep, ok = g.withPending(tags, since, ep, ok); ok {
		err = nil
	}
	return ep, ok, err
}

func (g *storeGuard) setEpoch(ctx context.Context, t store.Tag, ep store.Epoch) error {
	ctx, cancel, err := g.enter(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return g.exit(ctx, "set-epoch", g.s.SetEpoch(ctx, t, ep))
}

// invalidateEpoch writes an invalidation epoch (FR-INV-1, FR-INV-2). A
// write that fails is kept and retried (D-R3): this engine's lookups see it
// at once, other nodes once the store takes it. Before v1.3 it was dropped,
// and a store blip lost the RFC 9111 §4.4 invalidation for good.
func (g *storeGuard) invalidateEpoch(ctx context.Context, t store.Tag, ep store.Epoch) {
	if g.setEpoch(ctx, t, ep) == nil {
		return
	}
	g.pmu.Lock()
	if g.pend == nil {
		g.pend = make(map[store.Tag]store.Epoch)
	}
	if _, ok := g.pend[t]; !ok && len(g.pend) >= pendingMax {
		// Past the bound the invalidation becomes a floor for this node's
		// lookups only: every entry requested before it revalidates here.
		// It is never written to the store, so a client flooding distinct
		// URIs during a store blip cannot invalidate every node's cache.
		// Other nodes miss these invalidations (06 T-29).
		// One floor per mode, so a dropped soft (group) epoch keeps its
		// stale windows and only a dropped invalid epoch forces validation.
		if int(ep.Mode) < len(g.floor) && ep.At.After(g.floor[ep.Mode]) {
			g.floor[ep.Mode] = ep.At
		}
		g.hasFloor = true
		g.active.Store(true)
		g.pmu.Unlock()
		emit(g.obs, Event{Kind: EvStoreError, Time: time.Now(), Reason: "pending-overflow"})
		return
	}
	if p, ok := g.pend[t]; !ok || severer(ep, p) {
		g.pend[t] = ep
	}
	g.active.Store(len(g.pend) > 0 || g.hasFloor)
	g.pmu.Unlock()
}

// severer reports whether a outranks b as NewestEpoch ranks them: the more
// severe mode, then the newer time.
func severer(a, b store.Epoch) bool {
	if a.Mode != b.Mode {
		return a.Mode > b.Mode
	}
	return a.At.After(b.At)
}

// withPending folds the pending epochs of tags into the store's answer, and
// starts a retry of all of them at most once per pendingRetry.
func (g *storeGuard) withPending(tags []store.Tag, since time.Time, ep store.Epoch, ok bool) (store.Epoch, bool) {
	if !g.active.Load() {
		return ep, ok
	}
	g.pmu.Lock()
	for _, t := range tags {
		if p, has := g.pend[t]; has && !p.At.Before(since) && (!ok || severer(p, ep)) {
			ep, ok = p, true
		}
	}
	for m, at := range g.floor {
		if fl := (store.Epoch{At: at, Mode: store.EpochMode(m)}); !at.IsZero() && !at.Before(since) && (!ok || severer(fl, ep)) {
			ep, ok = fl, true
		}
	}
	retry := len(g.pend) > 0
	g.pmu.Unlock()
	now := time.Now().UnixNano()
	if at := g.retryAt.Load(); retry && now >= at && g.spawn != nil && g.retryAt.CompareAndSwap(at, now+int64(pendingRetry)) {
		g.spawn(g.retryPending)
	}
	return ep, ok
}

// retryPending writes the pending epochs; each written one is dropped unless
// a newer failure replaced it meanwhile.
func (g *storeGuard) retryPending(ctx context.Context) {
	g.pmu.Lock()
	todo := make(map[store.Tag]store.Epoch, len(g.pend))
	for t, ep := range g.pend {
		todo[t] = ep
	}
	g.pmu.Unlock()
	for t, ep := range todo {
		if g.setEpoch(ctx, t, ep) != nil {
			return // the store is still failing; the next lookup retries
		}
		g.pmu.Lock()
		if g.pend[t] == ep {
			delete(g.pend, t)
		}
		g.active.Store(len(g.pend) > 0 || g.hasFloor)
		g.pmu.Unlock()
	}
}

// purgeEpoch is setEpoch for Engine.Purge. A refused write is reported but
// not counted toward the breaker: the memory store refuses a new hard tag
// past MaxHardEpochs with ErrUnavailable (05 E-6), and an operator retrying
// that must not turn every lookup into a miss or lock out Purge{All}. A
// store that is really down is counted by the requests that find it so.
func (g *storeGuard) purgeEpoch(ctx context.Context, t store.Tag, ep store.Epoch) error {
	ctx, cancel, err := g.enterNoProbe(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	if err := g.s.SetEpoch(ctx, t, ep); err != nil {
		emit(g.obs, Event{Kind: EvStoreError, Time: time.Now(), Reason: "set-epoch"})
		return err
	}
	return g.exit(ctx, "set-epoch", nil)
}

// scrub runs the store's Scrubber under the same breaker gate as every other
// store call, but under the caller's deadline, not Timeouts.Store (D-R4): a
// keyspace-wide scan of a remote store takes far longer than one key, and
// the operator who asked for it chose how long to wait. Like purgeEpoch, a
// failure is reported and counted by nothing, so an operator retrying eager
// purges cannot turn every lookup into a miss. The epochs are already
// written, so a failed scrub costs memory, not correctness. The caller has
// checked that s implements it.
func (g *storeGuard) scrub(ctx context.Context, sc store.Scrubber, tags []store.Tag) (int, error) {
	if open, _ := g.gate(false); open {
		return 0, store.ErrUnavailable
	}
	n, err := sc.Scrub(ctx, tags)
	if err != nil {
		emit(g.obs, Event{Kind: EvStoreError, Time: time.Now(), Reason: "scrub"})
		return n, err
	}
	return n, g.exit(ctx, "scrub", nil)
}

func noCancel() {}

// enter refuses the call while the breaker is open and adds the remote
// deadline. In-process stores get ctx as is, so the hit path allocates no
// timer (FR-STF-1). The half-open probe runs on a context detached from
// its caller, with the store deadline: a caller that leaves must not use up
// the probe without a verdict, or clients that cancel could keep the
// breaker open.
func (g *storeGuard) enter(ctx context.Context) (context.Context, context.CancelFunc, error) {
	open, probe := g.gate(true)
	if open {
		return nil, nil, store.ErrUnavailable
	}
	if probe {
		ctx = context.WithoutCancel(ctx)
	} else if !g.remote {
		return ctx, noCancel, nil
	}
	ctx, cancel := context.WithTimeoutCause(ctx, g.timeout, errStoreTimeout)
	return ctx, cancel, nil
}

// enterNoProbe is enter for calls whose outcome is not counted both ways
// (purgeEpoch, lock, held): they are refused while the breaker is open but
// never become the probe, which needs a verdict.
func (g *storeGuard) enterNoProbe(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if open, _ := g.gate(false); open {
		return nil, nil, store.ErrUnavailable
	}
	if !g.remote {
		return ctx, noCancel, nil
	}
	ctx, cancel := context.WithTimeoutCause(ctx, g.timeout, errStoreTimeout)
	return ctx, cancel, nil
}

// gate reports whether the breaker refuses a call now. When an open period
// has ended and canProbe is set, this call is the probe: the others are
// refused until it answers or the store deadline passes (FR-STF-2), so a
// store that is still down costs one timed-out call, not one per request.
// Calls that cannot probe pass once the period has ended.
func (g *storeGuard) gate(canProbe bool) (open, probe bool) {
	if g.fails.Load() < storeBreakerScore {
		return false, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if now.Before(g.openTil) {
		return true, false
	}
	if !canProbe {
		return false, false
	}
	g.probing, g.openTil = true, now.Add(g.timeout)
	return false, true
}

// exit counts err toward the breaker. ErrNotFound is a success (FR-STF-4).
// Any other error counts as ErrUnavailable (05 S-3), except when the caller's
// context ended first: a store must then return ErrUnavailable (05 S-2), but
// a client leaving says nothing about the store, and counting it would let
// clients that disconnect open the breaker.
func (g *storeGuard) exit(ctx context.Context, op string, err error) error {
	if err == nil || errors.Is(err, store.ErrNotFound) {
		if g.fails.Load() != 0 {
			g.succeed()
		}
		return err
	}
	if ctx.Err() != nil && !errors.Is(context.Cause(ctx), errStoreTimeout) {
		return err
	}
	emit(g.obs, Event{Kind: EvStoreError, Time: time.Now(), Reason: op})
	g.fail()
	return err
}

// succeed takes one off the score, or closes the breaker when it had
// opened: the probe answered, or a call from before it opened finished late.
func (g *storeGuard) succeed() {
	g.mu.Lock()
	wasOpen := g.fails.Load() >= storeBreakerScore
	if wasOpen {
		g.fails.Store(0)
		g.openTil = time.Time{} // a late success ends an open period early
		g.backoff = storeBackoffFirst
		g.probing = false
	} else if n := g.fails.Load(); n > 0 {
		g.fails.Store(n - 1)
	}
	g.mu.Unlock()
	if wasOpen {
		emit(g.obs, Event{Kind: EvStoreBreaker, Time: time.Now(), Reason: "closed"})
	}
}

// fail opens the breaker when the score reaches storeBreakerScore, and
// again when the probe after an open period fails. Failures of calls that
// were already in flight while it is open do not reopen it or double the
// backoff.
func (g *storeGuard) fail() {
	g.mu.Lock()
	now := time.Now()
	// The score stops at the threshold: a long outage would otherwise wrap
	// it negative and leave the breaker closed for good.
	n := min(g.fails.Load()+2, storeBreakerScore)
	g.fails.Store(n)
	if n < storeBreakerScore || now.Before(g.openTil) && !g.probing {
		g.mu.Unlock()
		return
	}
	d := g.backoff
	g.openTil = now.Add(d)
	g.backoff = min(2*d, storeBackoffCap)
	g.probing = false
	g.mu.Unlock()
	emit(g.obs, Event{Kind: EvStoreBreaker, Time: now, Duration: d, Reason: "open"})
}
