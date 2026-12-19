package weir_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
)

// FR-STL-1, NFR-5, CON-9: while the breaker is open, a stale-while-
// revalidate hit must not start the whole refresh attempt (a goroutine, a
// limiter slot, a lookup, a flight) only for the breaker to refuse it. 2000
// stale hits started 2000 attempts before v1.3.
func TestStaleHitsSkipRefreshWhileBreakerOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			if down.Load() {
				return &weir.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"max-age=1, stale-while-revalidate=600"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		cfg := cacheCfg
		cfg.Breaker.OpenFor, cfg.Breaker.MaxOpenFor = time.Hour, time.Hour
		e := newEngine(t, cfg)
		defer closeEngine(t, e)
		serve(t, e, getReq("/swr"), o)
		down.Store(true)
		for i := range 25 { // three failing paths: open for all
			r := getReq("/bad" + strconv.Itoa(i%3))
			r.RawQuery = "b=" + strconv.Itoa(i)
			if resp, err := e.Serve(t.Context(), r, o); err == nil {
				resp.Body.Close()
			}
		}
		if s := e.Stats().BreakerState; s != weir.BreakerOpen {
			t.Fatalf("breaker %v, want open", s)
		}
		time.Sleep(2 * time.Second) // /swr is stale, inside its window
		g0 := runtime.NumGoroutine()
		allocs := testing.AllocsPerRun(200, func() {
			resp, err := e.Serve(t.Context(), getReq("/swr"), o)
			if err != nil {
				t.Fatal(err)
			}
			if g := runtime.NumGoroutine(); g > g0 {
				t.Fatalf("a stale hit left %d goroutines running, %d before", g, g0)
			}
			resp.Body.Close()
		})
		t.Logf("%.0f allocations per stale hit", allocs)
		if allocs > 30 {
			t.Fatalf("%.0f allocations per stale hit while the breaker is open, want the refresh skipped", allocs)
		}
	})
}

type panicOnRefreshDrop struct{ armed atomic.Bool }

func (p *panicOnRefreshDrop) Observe(ev weir.Event) {
	if ev.Kind == weir.EvRefreshDropped && p.armed.Load() {
		panic("observer bug")
	}
}

// NFR-2, CON-15: a panic in an Observer inside an engine goroutine (an owed
// refresh dropped because Close began) must not end the process.
func TestBackgroundPanicDoesNotCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var calls atomic.Int32
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			if calls.Add(1) > 2 {
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"max-age=1, stale-while-revalidate=600"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		obs := &panicOnRefreshDrop{}
		cfg := cacheCfg
		cfg.Observer = obs
		cfg.Limiter.MaxConcurrent, cfg.Limiter.ReserveForeground = 2, 1
		e := newEngine(t, cfg)
		serve(t, e, getReq("/a"), o)
		serve(t, e, getReq("/b"), o)
		time.Sleep(2 * time.Second)
		serve(t, e, getReq("/a"), o) // owed refresh of /a takes the one slot outside the reserve and blocks
		synctest.Wait()
		serve(t, e, getReq("/b"), o) // owed refresh of /b waits for a slot
		synctest.Wait()
		obs.armed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := e.Close(ctx) // /b's wait ends with EvRefreshDropped "closed": the Observer panics
		close(gate)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close: %v", err)
		}
		synctest.Wait()
	})
}

// FR-COA-4, T-19, CON-11: a follower's patience must match the flight it
// joined. A refresh flight runs under Timeouts.Background; with that above
// Timeouts.Origin + 2 × MaxQueueWait, followers of a slow refresh gave up at
// the foreground bound and fetched for themselves, the stampede T-19 stops.
func TestFollowerOfRefreshWaitsForItsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			if calls.Add(1) > 1 {
				select {
				case <-time.After(20 * time.Second):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"max-age=1, stale-while-revalidate=2"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		cfg := cacheCfg
		cfg.Timeouts.Origin, cfg.Timeouts.Background = 5*time.Second, time.Minute
		cfg.Limiter.MaxQueueWait = time.Second
		cfg.Coalesce.FollowerMaxWait = time.Second
		e := newEngine(t, cfg)
		defer closeEngine(t, e)
		serve(t, e, getReq("/r"), o)
		time.Sleep(1500 * time.Millisecond)
		serve(t, e, getReq("/r"), o) // stale-while-revalidate: starts the refresh
		time.Sleep(2 * time.Second)  // past the window: the next request joins the refresh
		start := time.Now()
		serve(t, e, getReq("/r"), o)
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d origin calls after %v, want 2: the follower fetched for itself", n, time.Since(start))
		}
	})
}
