package weirhttp

import (
	"context"
	"net/http"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/internal/keys"
)

// Middleware serves requests through e, using origin for misses. CONNECT
// and protocol upgrades go to next directly, outside the engine and its
// limiter (FR-UPG-1).
func Middleware(e *weir.Engine, origin weir.Origin) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if keys.IsUpgrade(r.Method, r.Header) {
				next.ServeHTTP(w, r)
				return
			}
			resp, err := e.Serve(r.Context(), RequestFrom(r), origin)
			if err != nil {
				WriteError(w, err)
				return
			}
			// A client that leaves must not hold the origin stream open until
			// the idle timeout: closing the body ends the blocked read. Only
			// a live origin stream holds anything (the engine wraps every one
			// in a body with StreamIdle); a body in memory needs no hook,
			// which saved three allocations per hit (review PERF-12).
			if _, live := resp.Body.(interface{ StreamIdle() time.Duration }); live {
				stop := context.AfterFunc(r.Context(), func() { _ = resp.Body.Close() })
				defer stop()
			}
			_ = WriteResponse(w, resp) // the client is gone; nothing left to tell it
		})
	}
}

// Handler is Middleware without a next handler: every request goes through
// e, and CONNECT and upgrades get 501.
func Handler(e *weir.Engine, origin weir.Origin) http.Handler {
	return Middleware(e, origin)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, weir.ErrUpgradeNotSupported)
	}))
}
