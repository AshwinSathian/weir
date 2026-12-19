package weirhttp_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/internal/testorigin"
	"github.com/AshwinSathian/weir/weirhttp"
)

// discardWriter is a ResponseWriter that keeps one header map across
// requests, so the benchmark counts the adapter's allocations, not the
// recorder's.
type discardWriter struct{ h http.Header }

func (w *discardWriter) Header() http.Header         { return w.h }
func (w *discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardWriter) WriteHeader(int)             {}

// BenchmarkHandlerHit measures a fresh hit through weirhttp.Handler with a
// typical origin header set (07 §10, review PERF-5, PERF-12).
func BenchmarkHandlerHit(b *testing.B) {
	o := testorigin.NewChecked(b, 64, 16)
	o.Default(testorigin.Behavior{Header: http.Header{
		"Cache-Control": {"max-age=3600"}, "Content-Type": {"text/html; charset=utf-8"},
		"Etag": {`"v1"`}, "Last-Modified": {"Mon, 02 Jan 2006 15:04:05 GMT"}, "Vary": {"Accept-Encoding"},
		"X-Frame-Options": {"DENY"}, "Strict-Transport-Security": {"max-age=63072000"},
	}, Body: []byte(strings.Repeat("x", 64<<10))})
	e, err := weir.New(weir.Config{Freshness: weir.FreshnessConfig{NoJitter: true}})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = e.Close(b.Context()) })
	h := weirhttp.Handler(e, o)
	r := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "https://example.com/a", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := &discardWriter{h: http.Header{}}
	h.ServeHTTP(w, r)
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		h.ServeHTTP(w, r)
	}
	if o.TotalCalls() != 1 {
		b.Fatalf("origin calls %d, want 1", o.TotalCalls())
	}
}
