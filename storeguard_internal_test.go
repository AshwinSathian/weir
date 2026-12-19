package weir

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir/store"
)

// guardStore answers Get with err, or blocks until the context ends and
// returns ErrUnavailable as 05 S-2 requires.
type guardStore struct {
	store.Store
	err   error
	ent   *store.Entry
	block bool
	calls atomic.Int64
	wait  chan struct{} // when set, Get waits for it (or its context) and then answers
}

func (s *guardStore) Info() store.Info { return store.Info{Remote: true} }

func (s *guardStore) Get(ctx context.Context, _ store.Key) (*store.Entry, error) {
	s.calls.Add(1)
	if s.wait != nil {
		select {
		case <-s.wait:
		case <-ctx.Done():
			return nil, fmt.Errorf("guard: %w: %w", store.ErrUnavailable, ctx.Err())
		}
	}
	if s.block {
		<-ctx.Done()
		return nil, fmt.Errorf("guard: %w: %w", store.ErrUnavailable, ctx.Err())
	}
	return s.ent, s.err
}

// openDurations records the Duration of every EvStoreBreaker open event.
type openDurations struct {
	mu sync.Mutex
	d  []time.Duration
}

func (o *openDurations) Observe(ev Event) {
	if ev.Kind == EvStoreBreaker && ev.Reason == "open" {
		o.mu.Lock()
		o.d = append(o.d, ev.Duration)
		o.mu.Unlock()
	}
}

// FR-STF-2, 05 S-2: callers whose context ends while the store blocks do not
// count against it, so clients that disconnect cannot open the breaker.
func TestStoreGuardCallerCancelNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs := &openDurations{}
		g := newStoreGuard(&guardStore{block: true}, 50*time.Millisecond, obs)
		for range 10 {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			if _, err := g.get(ctx, store.Key{}); !errors.Is(err, store.ErrUnavailable) {
				t.Fatalf("get = %v, want ErrUnavailable from the store", err)
			}
			cancel()
		}
		if n := g.fails.Load(); n != 0 || len(obs.d) != 0 {
			t.Fatalf("fails = %d, opens = %v; want none", n, obs.d)
		}
	})
}

// FR-STF-2, FR-STF-4, 05 S-3: 5 failures not paid back by successes open
// the breaker (a failure adds 2, a success takes 1); any error other than
// ErrNotFound is a failure; the open period doubles from 1 s and stops at
// 30 s.
func TestStoreGuardBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs := &openDurations{}
		s := &guardStore{}
		g := newStoreGuard(s, 50*time.Millisecond, obs)
		call := func(err error) {
			s.err = err
			_, _ = g.get(t.Context(), store.Key{})
		}
		other := errors.New("connection reset") // not wrapped: still a failure (S-3)
		for range 4 {
			call(other)
		}
		for range 8 {
			call(store.ErrNotFound) // a miss is a success; each takes back half a failure
		}
		for range 4 {
			call(other)
		}
		if len(obs.d) != 0 {
			t.Fatalf("opened after 4+4 failures split by 8 successes: %v", obs.d)
		}
		call(other)
		for range 7 {
			time.Sleep(30*time.Second + time.Millisecond)
			call(other)
		}
		// A call that started before the breaker opened succeeds late: the
		// breaker closes, so the next 5 failures open it again, from 1 s.
		_ = g.exit(t.Context(), "get", nil)
		for range 5 {
			call(other)
		}
		for range 100 {
			call(other)
		}
		if n := g.fails.Load(); n != storeBreakerScore {
			t.Fatalf("score after 100 failures while open = %d, want it held at %d", n, storeBreakerScore)
		}
		want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30, 1}
		for i := range want {
			want[i] *= time.Second
		}
		if fmt.Sprint(obs.d) != fmt.Sprint(want) {
			t.Fatalf("open durations = %v, want %v", obs.d, want)
		}
	})
}

// scrubFail is a Scrubber that always fails with ErrUnavailable.
type scrubFail struct{ store.Store }

func (scrubFail) Info() store.Info { return store.Info{} }
func (scrubFail) Scrub(context.Context, []store.Tag) (int, error) {
	return 0, store.ErrUnavailable
}

// FR-PRG-8, 04 §5.2: failed scrubs are reported with EvStoreError{scrub} but
// never counted toward the breaker, as with purgeEpoch, so retried eager
// purges cannot open it.
func TestStoreGuardScrubFailureNotCounted(t *testing.T) {
	obs := &openDurations{}
	s := scrubFail{}
	g := newStoreGuard(s, time.Second, obs)
	for range 3 * storeBreakerFails {
		if _, err := g.scrub(t.Context(), s, []store.Tag{{1}}); !errors.Is(err, store.ErrUnavailable) {
			t.Fatalf("scrub = %v, want ErrUnavailable from the store", err)
		}
	}
	if n := g.fails.Load(); n != 0 {
		t.Fatalf("fails = %d after failed scrubs, want 0", n)
	}
	if len(obs.d) != 0 {
		t.Fatalf("breaker opened %d times on scrub failures", len(obs.d))
	}
}

// NFR-2, 05 S-6: the store does not read HTTP semantics, so the guard is where
// a record that no HTTP server can write (status 0 from a hostile or corrupt
// remote writer; net/http panics on WriteHeader below 100) becomes a miss.
func TestStoreGuardTreatsUnservableStatusAsMiss(t *testing.T) {
	tests := []struct {
		name string
		ent  *store.Entry
		want bool // served as stored
	}{
		{"response 200", &store.Entry{Kind: store.KindResponse, Status: 200}, true},
		{"response 999", &store.Entry{Kind: store.KindResponse, Status: 999}, true},
		{"response without a status", &store.Entry{Kind: store.KindResponse}, false},
		{"response 99", &store.Entry{Kind: store.KindResponse, Status: 99}, false},
		{"response 1000", &store.Entry{Kind: store.KindResponse, Status: 1000}, false},
		{"response 100", &store.Entry{Kind: store.KindResponse, Status: 100}, false},
		{"response 199", &store.Entry{Kind: store.KindResponse, Status: 199}, false},
		{"negative 150", &store.Entry{Kind: store.KindNegative, Status: 150}, false},
		{"negative without a status", &store.Entry{Kind: store.KindNegative}, false},
		{"negative 503", &store.Entry{Kind: store.KindNegative, Status: 503}, true},
		{"vary spec has no status", &store.Entry{Kind: store.KindVarySpec}, true},
		{"hit for miss has no status", &store.Entry{Kind: store.KindHitForMiss}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newStoreGuard(&guardStore{ent: tt.ent}, time.Second, nil)
			ent, err := g.get(t.Context(), store.Key{})
			if tt.want && (err != nil || ent != tt.ent) {
				t.Fatalf("get = %v, %v; want the entry", ent, err)
			}
			if !tt.want && (!errors.Is(err, store.ErrNotFound) || ent != nil) {
				t.Fatalf("get = %v, %v; want ErrNotFound", ent, err)
			}
		})
	}
}

// P5, NFR-3, D-R3: failed invalidations kept for retry are bounded by
// pendingMax. Past it they become a floor for this node's lookups only:
// nothing global is ever written to the shared store, so a client flooding
// distinct URIs during a store blip cannot invalidate every node's cache,
// and this node still treats the overflowed URIs as invalid.
func TestPendingInvalidationsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &recordEpochs{}
		s.fail.Store(true)
		g := newStoreGuard(s, time.Second, nil)
		at := time.Now()
		tagOf := func(i int) (tag store.Tag) {
			tag[0], tag[1] = byte(i), byte(i>>8)
			return tag
		}
		for i := range pendingMax + 10 {
			g.invalidateEpoch(context.Background(), tagOf(i), store.Epoch{At: at.Add(time.Duration(i)), Mode: store.EpochInvalid})
		}
		if n := len(g.pend); n > pendingMax {
			t.Fatalf("pending = %d, want at most %d", n, pendingMax)
		}
		s.fail.Store(false)
		time.Sleep(time.Minute) // past the store breaker's open period
		g.retryPending(context.Background())
		if s.global.Load() {
			t.Fatal("an epoch on the global tag reached the store")
		}
		if n := s.n.Load(); n != pendingMax {
			t.Fatalf("%d epochs written on recovery, want the %d kept per tag", n, pendingMax)
		}
		over := tagOf(pendingMax + 5)
		if _, ok := g.withPending([]store.Tag{store.TagGlobal(), over}, at, store.Epoch{}, false); !ok {
			t.Fatal("an overflowed URI is no longer invalid on this node")
		}
	})
}

// D-R3: a floor carries the mode of what it dropped. Soft (group)
// epochs past the bound leave a soft floor, so stale-if-error still covers
// the entries; only a dropped invalid epoch makes the floor invalid.
func TestPendingFloorKeepsMode(t *testing.T) {
	s := &recordEpochs{}
	s.fail.Store(true)
	g := newStoreGuard(s, time.Second, nil)
	at := time.Unix(1000, 0)
	tagOf := func(i int) (tag store.Tag) {
		tag[0], tag[1], tag[2] = byte(i), byte(i>>8), 1
		return tag
	}
	for i := range pendingMax + 5 {
		g.invalidateEpoch(context.Background(), tagOf(i), store.Epoch{At: at, Mode: store.EpochSoft})
	}
	other := store.Tag{9, 9, 9}
	ep, ok := g.withPending([]store.Tag{store.TagGlobal(), other}, at, store.Epoch{}, false)
	if !ok || ep.Mode != store.EpochSoft {
		t.Fatalf("floor after soft overflow = %v %v, want soft", ep, ok)
	}
	g.invalidateEpoch(context.Background(), tagOf(pendingMax+9), store.Epoch{At: at, Mode: store.EpochInvalid})
	if ep, _ = g.withPending([]store.Tag{other}, at, store.Epoch{}, false); ep.Mode != store.EpochInvalid {
		t.Fatalf("floor after an invalid overflow = %v, want invalid", ep.Mode)
	}
}

// recordEpochs counts written epochs and whether one was on the global tag.
type recordEpochs struct {
	store.Store
	fail   atomic.Bool
	n      atomic.Int64
	global atomic.Bool
}

func (*recordEpochs) Info() store.Info { return store.Info{Remote: true} }
func (s *recordEpochs) SetEpoch(_ context.Context, t store.Tag, _ store.Epoch) error {
	if s.fail.Load() {
		return store.ErrUnavailable
	}
	s.n.Add(1)
	if t == store.TagGlobal() {
		s.global.Store(true)
	}
	return nil
}

// scrubStore records the deadline its Scrub was called with.
type scrubStore struct {
	store.Store
	left time.Duration
}

func (*scrubStore) Info() store.Info { return store.Info{Remote: true} }
func (s *scrubStore) Scrub(ctx context.Context, _ []store.Tag) (int, error) {
	if d, ok := ctx.Deadline(); ok {
		s.left = time.Until(d)
	} else {
		s.left = -1
	}
	return 0, nil
}

// FR-PRG-8, D-R4: an eager scrub runs under the operator's deadline. The
// 50 ms Timeouts.Store of single-key calls cannot scan a remote keyspace,
// and every Purge{Eager} against a large Valkey failed with a partial count.
func TestScrubUsesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &scrubStore{}
		g := newStoreGuard(s, 50*time.Millisecond, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if _, err := g.scrub(ctx, s, nil); err != nil {
			t.Fatal(err)
		}
		if s.left != 10*time.Minute {
			t.Fatalf("scrub deadline = %v from now, want the caller's 10m", s.left)
		}
	})
}

// FR-STF-2, D-R3 (STO-9): a store that fails most calls but not all of them
// opens the breaker. Before v1.3 any success reset the count, so a store
// failing 60 % of calls never opened it and every request paid the timeout.
func TestStoreGuardOpensOnFailureRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs := &openDurations{}
		s := &guardStore{}
		g := newStoreGuard(s, 50*time.Millisecond, obs)
		other := errors.New("connection reset")
		for i := range 30 {
			s.err = other
			if i%5 == 0 || i%5 == 2 { // 3 of 5 fail
				s.err = store.ErrNotFound
			}
			_, _ = g.get(t.Context(), store.Key{})
		}
		if len(obs.d) == 0 {
			t.Fatal("a store failing 60 % of calls never opened the breaker")
		}
	})
}

// FR-STF-2 (STO-9): when an open period ends one call probes the store and
// the others are refused until it answers or its deadline passes. Before
// v1.3 every concurrent call went through and each waited the full timeout.
func TestStoreGuardHalfOpenProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &guardStore{err: errors.New("down")}
		g := newStoreGuard(s, 50*time.Millisecond, nil)
		for range storeBreakerFails {
			_, _ = g.get(t.Context(), store.Key{})
		}
		time.Sleep(2 * time.Second)
		s.block = true
		s.calls.Store(0)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { _, _ = g.get(t.Context(), store.Key{}) })
		}
		wg.Wait()
		if n := s.calls.Load(); n != 1 {
			t.Fatalf("%d calls reached the store after the open period, want 1 probe", n)
		}
	})
}

// FR-STF-2: the half-open probe gets the store's verdict even when its
// caller leaves. Before, a cancelled probe used it up without one, so
// clients that cancel could keep the breaker open.
func TestStoreGuardProbeSurvivesCallerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &guardStore{err: errors.New("down")}
		g := newStoreGuard(s, 50*time.Millisecond, nil)
		for range storeBreakerFails {
			_, _ = g.get(t.Context(), store.Key{})
		}
		time.Sleep(2 * time.Second)
		s.err, s.wait = store.ErrNotFound, make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_, _ = g.get(ctx, store.Key{})
			close(done)
		}()
		synctest.Wait()
		cancel()
		close(s.wait) // the store answers after the caller left
		<-done
		synctest.Wait()
		if _, err := g.get(t.Context(), store.Key{}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("next call = %v, want it to reach the store (breaker closed by the probe)", err)
		}
		if n := g.fails.Load(); n != 0 {
			t.Fatalf("score = %d after a successful probe, want 0", n)
		}
	})
}

// D-R3, FR-INV-1: a pending invalidation applies to lookups while the store
// breaker refuses calls, not only when the call was attempted.
func TestPendingAppliesWhileBreakerOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &recordEpochs{}
		s.fail.Store(true)
		g := newStoreGuard(s, time.Second, nil)
		var uri store.Tag
		uri[0] = 7
		at := time.Now()
		g.invalidateEpoch(context.Background(), uri, store.Epoch{At: at, Mode: store.EpochInvalid})
		for range 1000 { // open the store breaker
			g.fail()
		}
		if _, _, err := g.enter(context.Background()); err == nil {
			t.Fatal("store breaker did not open")
		}
		ep, ok, err := g.newestEpoch(context.Background(), []store.Tag{store.TagGlobal(), uri}, at.Add(-time.Second))
		if err != nil || !ok || ep.Mode != store.EpochInvalid {
			t.Fatalf("newestEpoch with the breaker open = %v, %v, %v; want the pending invalid epoch", ep, ok, err)
		}
	})
}
