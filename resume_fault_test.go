package weir_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
)

type resumeKey struct{}

// resumeSetup serves two requests for one over-size, resumable body. The
// second reads a little and stalls, so the first moves it off after the lag
// grace. onRange answers the slow reader's range request.
func resumeSetup(t *testing.T, onRange func(ctx context.Context, off int) (*weir.Response, error)) (e *weir.Engine, fast, slow *weir.Response, slowCancel context.CancelFunc, ranged *atomic.Int32) {
	t.Helper()
	const size = 4 << 20
	body := bytes.Repeat([]byte("b"), size)
	gate := make(chan struct{})
	ranged = new(atomic.Int32)
	o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
		h := http.Header{"Cache-Control": {"max-age=60"}, "Etag": {`"v1"`}, "Accept-Ranges": {"bytes"}}
		if rg := r.Header.Get("Range"); rg != "" {
			ranged.Add(1)
			var off int
			if _, err := fmt.Sscanf(rg, "bytes=%d-", &off); err != nil {
				t.Errorf("Range %q: %v", rg, err)
			}
			return onRange(ctx, off)
		}
		<-gate
		return &weir.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	e = newEngine(t, cacheCfg)
	fastCh, slowCh := make(chan *weir.Response, 1), make(chan *weir.Response, 1)
	serve := func(ctx context.Context, ch chan *weir.Response) {
		resp, err := e.Serve(ctx, getReq("/big"), o)
		if err != nil {
			t.Error(err)
		}
		ch <- resp
	}
	go serve(context.WithValue(t.Context(), resumeKey{}, "creator"), fastCh)
	synctest.Wait()
	slowCtx, slowCancel := context.WithCancel(context.WithValue(t.Context(), resumeKey{}, "slow"))
	go serve(slowCtx, slowCh)
	synctest.Wait()
	close(gate)
	fast, slow = <-fastCh, <-slowCh
	if _, err := slow.Body.Read(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, fast.Body); err != nil {
		t.Fatal(err)
	}
	return e, fast, slow, slowCancel, ranged
}

// FR-COA-9, FR-COA-10: the resume fetch carries the moved-off reader's own
// request values, not the creator's, and ends when that client leaves.
func TestResumeUsesReaderContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var seen atomic.Value
		e, fast, slow, cancel, ranged := resumeSetup(t, func(ctx context.Context, _ int) (*weir.Response, error) {
			seen.Store(ctx.Value(resumeKey{}))
			<-ctx.Done() // a slow origin: only the client leaving ends this
			return nil, ctx.Err()
		})
		defer closeEngine(t, e)
		done := make(chan error, 1)
		go func() {
			_, err := slow.Body.Read(make([]byte, 10))
			done <- err
		}()
		synctest.Wait()
		start := time.Now()
		cancel()
		if err := <-done; err == nil {
			t.Fatal("read succeeded after the client left")
		}
		if d := time.Since(start); d != 0 {
			t.Fatalf("resume outlived its client by %v", d)
		}
		if v := seen.Load(); v != "slow" || ranged.Load() != 1 {
			t.Fatalf("resume fetch saw %v, %d range calls; want the slow reader's values, 1 call", v, ranged.Load())
		}
		fast.Body.Close()
		slow.Body.Close()
	})
}

// FR-LCY-2: a reader moved off after Close does not reach the origin.
func TestResumeAfterCloseDoesNotFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, fast, slow, cancel, ranged := resumeSetup(t, func(context.Context, int) (*weir.Response, error) {
			return nil, errors.New("weir: unexpected resume")
		})
		defer cancel()
		fast.Body.Close()
		closeEngine(t, e)
		if _, err := slow.Body.Read(make([]byte, 10)); err == nil {
			t.Fatal("read succeeded after Close")
		}
		if n := ranged.Load(); n != 0 {
			t.Fatalf("%d range fetches after Close, want 0", n)
		}
		slow.Body.Close()
	})
}
