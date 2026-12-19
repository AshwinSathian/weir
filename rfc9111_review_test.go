package weir_test

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/internal/testorigin"
)

// RFC 9111 §5.2.1.4, FR-SRV-8: a client no-cache honored under
// HonorRevalidation forbids a stored response without a successful
// validation, so a failed validation is never answered from the entry, fresh
// or stale, whatever stale-if-error permits.
func TestHonoredNoCacheNeverServedStaleOnError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration
		hdr   []string
	}{
		{"stale entry, Cache-Control no-cache", 70 * time.Second, []string{"Cache-Control", "no-cache"}},
		{"stale entry, Pragma no-cache", 70 * time.Second, []string{"Pragma", "no-cache"}},
		{"fresh entry, Cache-Control no-cache", 10 * time.Second, []string{"Cache-Control", "no-cache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := testorigin.NewChecked(t, 64, 16)
				o.Default(ccBehavior(200, "max-age=60, stale-if-error=600", "a"))
				cfg := cacheCfg
				cfg.Client.HonorRevalidation = true
				e := newEngine(t, cfg)
				defer closeEngine(t, e)

				serve(t, e, getReq("/k"), o)
				time.Sleep(tc.after)
				o.Default(testorigin.Behavior{Status: http.StatusServiceUnavailable, Body: []byte("down")})
				req := getReq("/k")
				req.Header.Set(tc.hdr[0], tc.hdr[1])
				resp, body, err := serveResult(t, e, req, o)
				if err == nil && (resp.StatusCode == http.StatusOK || body == "a") {
					t.Fatalf("got %d %q stale=%v; a no-cache request was answered from the entry", resp.StatusCode, body, resp.Cache.Stale)
				}
				// A request without the directive still gets stale-if-error.
				if tc.after > 60*time.Second {
					if resp, body := serve(t, e, getReq("/k"), o); body != "a" || resp.Cache.Stale != weir.StaleIfError {
						t.Fatalf("plain request: %q stale=%v, want stale-if-error", body, resp.Cache.Stale)
					}
				}
			})
		})
	}
}

// RFC 9111 §3.2, §4.3.4: a 304 that names the stored strong entity-tag in
// its weak form confirms the entry but does not weaken its validator, so a
// later If-Range with the strong tag still gets a 206.
func TestNotModifiedWeakTagKeepsStrongValidator(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := testorigin.NewChecked(t, 64, 16)
		o.Default(testorigin.Behavior{Func: func(r *weir.Request) (*weir.Response, error) {
			if r.Header.Get("If-None-Match") != "" {
				return &weir.Response{StatusCode: http.StatusNotModified, Header: http.Header{
					"Cache-Control": {"max-age=60"}, "Etag": {`W/"v1"`}}, Body: http.NoBody}, nil
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{
				"Cache-Control": {"max-age=60"}, "Etag": {`"v1"`}}, Body: bodyOf("abcdef")}, nil
		}})
		e := newEngine(t, cacheCfg)
		defer closeEngine(t, e)

		serve(t, e, getReq("/k"), o)
		time.Sleep(70 * time.Second)
		if _, body := serve(t, e, getReq("/k"), o); body != "abcdef" {
			t.Fatalf("revalidated body %q", body)
		}
		resp, _ := serve(t, e, getReq("/k"), o)
		if got := resp.Header.Get("Etag"); got != `"v1"` {
			t.Fatalf("stored ETag after a weak 304 = %q, want the strong \"v1\"", got)
		}
		req := getReq("/k")
		req.Header.Set("Range", "bytes=0-1")
		req.Header.Set("If-Range", `"v1"`)
		if resp, body := serve(t, e, req, o); resp.StatusCode != http.StatusPartialContent || body != "ab" {
			t.Fatalf("If-Range with the strong tag: %d %q, want 206 \"ab\"", resp.StatusCode, body)
		}
	})
}

// RFC 9110 §15.3.5, NFR-2: a 204 has no content. A body a custom Origin
// sends with one is not stored, never replayed on a hit, and not passed to
// the adapter on the miss either: net/http refuses to write it, and the
// adapter would reset the connection (branch review of v1.3).
func TestNoContentBodyNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := testorigin.NewChecked(t, 64, 16)
		o.Default(testorigin.Behavior{Func: func(*weir.Request) (*weir.Response, error) {
			return &weir.Response{StatusCode: http.StatusNoContent, Header: http.Header{"Cache-Control": {"max-age=60"}}, Body: bodyOf("oops")}, nil
		}})
		e := newEngine(t, cacheCfg)
		defer closeEngine(t, e)

		if resp, body := serve(t, e, getReq("/k"), o); resp.Cache.Hit || body != "" || resp.Header.Get("Content-Length") != "" {
			t.Fatalf("miss: %q hit=%v Content-Length %q, want no body and no length", body, resp.Cache.Hit, resp.Header.Get("Content-Length"))
		}
		resp, body := serve(t, e, getReq("/k"), o)
		if !resp.Cache.Hit || resp.StatusCode != http.StatusNoContent || body != "" {
			t.Fatalf("hit: %d %q hit=%v, want an empty 204 hit", resp.StatusCode, body, resp.Cache.Hit)
		}
	})
}
