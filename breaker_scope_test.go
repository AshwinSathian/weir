package weir_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
)

// FR-CB-2, CON-4: one path failing, with nothing else in the window, must
// not take the rest of the site down. Before v1.3 twenty 503s on /bad
// (distinct queries, so no negative entry) refused an unrelated /good.
func TestBreakerOnePathOpensOnlyItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			st := http.StatusOK
			if r.Path == "/bad" {
				st = http.StatusServiceUnavailable
			}
			return &weir.Response{StatusCode: st, Header: http.Header{"Cache-Control": {"max-age=60"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		e := newEngine(t, cacheCfg)
		defer closeEngine(t, e)
		for i := range 20 {
			r := getReq("/bad")
			r.RawQuery = "b=" + strconv.Itoa(i)
			if resp, err := e.Serve(t.Context(), r, o); err == nil {
				resp.Body.Close()
			}
		}
		r := getReq("/bad")
		r.RawQuery = "b=last"
		if _, err := e.Serve(t.Context(), r, o); !errors.Is(err, weir.ErrCircuitOpen) {
			t.Fatalf("failing path after 20 failures: %v, want ErrCircuitOpen", err)
		}
		resp, err := e.Serve(t.Context(), getReq("/good"), o)
		if err != nil {
			t.Fatalf("unrelated path refused: %v", err)
		}
		resp.Body.Close()
		if s := e.Stats().BreakerState; s != weir.BreakerClosed {
			t.Fatalf("breaker %v after another path succeeded, want closed", s)
		}
	})
}

type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (stalledBody) Close() error               { return nil }

// FR-CB-4, T-39, CON-5: clients stalling their uploads must not hold the
// half-open probe. Before v1.3 four of them kept a recovered origin behind
// an open breaker: every legitimate miss for two minutes was refused.
func TestBreakerUploadNeverHoldsProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			if r.Method == http.MethodPost && r.Body != nil {
				done := make(chan error, 1)
				go func() { _, err := io.Copy(io.Discard, r.Body); done <- err }()
				select {
				case <-done:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if down.Load() {
				return &weir.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"max-age=60"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		e := newEngine(t, cacheCfg)
		defer closeEngine(t, e)
		for i := range 30 { // three partitions fail: open for all
			r := getReq("/p" + strconv.Itoa(i%3))
			r.RawQuery = "x=" + strconv.Itoa(i)
			if resp, err := e.Serve(t.Context(), r, o); err == nil {
				resp.Body.Close()
			}
		}
		down.Store(false)
		time.Sleep(1500 * time.Millisecond) // past OpenFor with jitter
		actx, acancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for actx.Err() == nil {
					r := &weir.Request{Method: http.MethodPost, Scheme: "https", Host: "example.com", Path: "/upload",
						Header: http.Header{"Content-Length": {"10"}}, Body: stalledBody{actx}}
					if resp, err := e.Serve(actx, r, o); err == nil {
						resp.Body.Close()
					} else {
						time.Sleep(10 * time.Millisecond)
					}
				}
			})
		}
		synctest.Wait()
		refused := 0
		for i := range 20 {
			resp, err := e.Serve(t.Context(), getReq("/legit"+strconv.Itoa(i)), o)
			if errors.Is(err, weir.ErrCircuitOpen) {
				refused++
			} else if err == nil {
				resp.Body.Close()
			}
			time.Sleep(time.Second)
		}
		acancel()
		wg.Wait()
		if refused > 0 {
			t.Fatalf("%d of 20 misses refused while uploads stalled against a healthy origin", refused)
		}
	})
}
