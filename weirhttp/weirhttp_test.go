// httptest.NewTestServer (an in-memory network that works inside a synctest
// bubble) arrived in Go 1.27. On Go 1.26 these tests do not build; CI runs
// them on 1.27 (D42).

//go:build go1.27

package weirhttp_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/weirhttp"
)

// seen records what the origin received on the wire.
type seen struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (s *seen) handler(h http.Header, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.mu.Unlock()
		for k, v := range h {
			w.Header()[k] = v
		}
		_, _ = io.WriteString(w, body)
	})
}

func (s *seen) all() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs
}

// proxy starts an origin server and a weirhttp server in front of it. The
// returned client talks to the proxy.
func proxy(t *testing.T, s *seen, h http.Header, body string) (*weir.Engine, *http.Client) {
	t.Helper()
	originSrv := httptest.NewTestServer(t, s.handler(h, body))
	tr := originSrv.Client().Transport.(*http.Transport).Clone()
	tr.DisableCompression = true
	target, _ := url.Parse(originSrv.URL)

	e, err := weir.New(weir.Config{Freshness: weir.FreshnessConfig{NoJitter: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := e.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	proxySrv := httptest.NewTestServer(t, weirhttp.Handler(e, &weirhttp.TransportOrigin{Target: target, Transport: tr}))
	client := proxySrv.Client()
	ctr := client.Transport.(*http.Transport).Clone()
	ctr.DisableCompression = true // the client sends no Accept-Encoding, so none may reach the origin
	client.Transport = ctr
	return e, client
}

// get sends a GET for u and returns the status, header and body.
func get(t *testing.T, c *http.Client, u *url.URL) (int, http.Header, string) {
	return do(t, c, http.MethodGet, u)
}

// do sends a body-less request and returns the status, header and body.
func do(t *testing.T, c *http.Client, method string, u *url.URL) (int, http.Header, string) {
	t.Helper()
	req := (&http.Request{Method: method, URL: u, Header: http.Header{"User-Agent": {""}}, Host: u.Host}).WithContext(t.Context())
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u.RequestURI(), err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

// FR-FWD-1, INV-1, T-4: the origin receives the request target the client
// sent, byte for byte (no decoding or re-encoding by net/url), and no
// header the engine did not forward (Go's default User-Agent, transparent
// gzip).
func TestPathForwardedByteExact(t *testing.T) {
	tests := []struct {
		name   string
		method string
		opaque string // client request target, sent via URL.Opaque
		want   string // RequestURI seen by the origin
		wantAE string // Accept-Encoding seen by the origin: keyed "identity" on GET
	}{
		{"encoded slash stays encoded", "GET", "/a%2Fb", "/a%2Fb", "identity"},
		{"lowercase escape keeps its case", "GET", "/%7e/b", "/%7e/b", "identity"},
		{"raw query bytes pass through", "GET", "/q?b=%20&a=1+2", "/q?b=%20&a=1+2", "identity"},
		{"semicolon in path", "GET", "/a;v=1/b", "/a;v=1/b", "identity"},
		{"bytes net/url would escape stay raw", "GET", "/a|b{c}", "/a|b{c}", "identity"},
		{"double slash is not read as an authority", "GET", "//example.com//evil.example/x", "http://example.com//evil.example/x", "identity"},
		{"pass-through gets no transport gzip", "POST", "/submit", "/submit", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &seen{}
				_, c := proxy(t, s, http.Header{"Cache-Control": {"no-store"}}, "ok")
				u := &url.URL{Scheme: "http", Host: "example.com", Opaque: tc.opaque}
				if code, _, _ := do(t, c, tc.method, u); code != http.StatusOK {
					t.Fatalf("status %d", code)
				}
				reqs := s.all()
				if len(reqs) != 1 {
					t.Fatalf("origin calls = %d, want 1", len(reqs))
				}
				r := reqs[0]
				if r.RequestURI != tc.want {
					t.Errorf("origin RequestURI = %q, want %q", r.RequestURI, tc.want)
				}
				if ae := strings.Join(r.Header["Accept-Encoding"], ","); ae != tc.wantAE {
					t.Errorf("origin Accept-Encoding = %q, want %q", ae, tc.wantAE)
				}
				if v, ok := r.Header["User-Agent"]; ok {
					t.Errorf("origin got User-Agent %q the engine did not forward", v)
				}
				if r.Host != "example.com" {
					t.Errorf("origin Host = %q, want example.com", r.Host)
				}
			})
		})
	}
}

// FR-UPG-1, T-44: weirhttp hands CONNECT and protocol upgrades to the next
// handler before the engine; Handler, which has no next, answers 501.
func TestAdaptersRouteUpgradesAround(t *testing.T) {
	upgrade := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/ws", nil)
	upgrade.Header.Set("Connection", "keep-alive, Upgrade")
	upgrade.Header.Set("Upgrade", "websocket")
	connect := httptest.NewRequestWithContext(t.Context(), http.MethodConnect, "http://example.com:443", nil)
	connect.RequestURI = "example.com:443"

	for _, r := range []*http.Request{upgrade, connect} {
		t.Run(r.Method+" "+r.RequestURI, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, err := weir.New(weir.Config{})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer func() { _ = e.Close(context.Background()) }()
				origin := weir.OriginFunc(func(context.Context, *weir.Request) (*weir.Response, error) {
					t.Error("origin called for an upgrade")
					return nil, errors.New("unreachable")
				})

				nextCalled := false
				next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					nextCalled = true
					w.WriteHeader(http.StatusSwitchingProtocols)
				})
				w := httptest.NewRecorder()
				weirhttp.Middleware(e, origin)(next).ServeHTTP(w, r)
				if !nextCalled || w.Code != http.StatusSwitchingProtocols {
					t.Errorf("Middleware: next called = %v, status %d", nextCalled, w.Code)
				}

				w = httptest.NewRecorder()
				weirhttp.Handler(e, origin).ServeHTTP(w, r)
				if w.Code != http.StatusNotImplemented {
					t.Errorf("Handler: status %d, want 501", w.Code)
				}
			})
		})
	}
}

// FR-SRV-9, 03 §5: a cacheable response goes through the adapter to the
// origin once, and the repeated request is a hit with Cache-Status.
func TestWeirhttpEndToEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &seen{}
		_, c := proxy(t, s, http.Header{"Cache-Control": {"max-age=60"}, "Content-Type": {"text/plain"}}, "hello")
		u := &url.URL{Scheme: "http", Host: "example.com", Path: "/page"}

		code, h, body := get(t, c, u)
		if code != http.StatusOK || body != "hello" {
			t.Fatalf("miss: status %d body %q", code, body)
		}
		if cs := h.Get("Cache-Status"); !strings.Contains(cs, "fwd=uri-miss") {
			t.Errorf("miss Cache-Status = %q", cs)
		}

		time.Sleep(time.Second)
		code, h, body = get(t, c, u)
		if code != http.StatusOK || body != "hello" {
			t.Fatalf("hit: status %d body %q", code, body)
		}
		if cs := h.Get("Cache-Status"); !strings.Contains(cs, "hit") {
			t.Errorf("hit Cache-Status = %q", cs)
		}
		if n := len(s.all()); n != 1 {
			t.Errorf("origin calls = %d, want 1", n)
		}
	})
}

// 01 §4, 03 §5 item 5: errors map through StatusCode and RetryAfter; a
// client that went away gets nothing written.
func TestWriteError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		code       int
		retryAfter string
	}{
		{"shed is 503 with Retry-After", &weir.RetryError{Err: weir.ErrShed, After: 1500 * time.Millisecond}, 503, "2"},
		{"origin timeout is 504", weir.ErrOriginTimeout, 504, ""},
		{"unknown error is 502", errors.New("boom"), 502, ""},
		{"client gone is a bare 499", context.Canceled, 499, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			weirhttp.WriteError(w, tc.err)
			if w.Code != tc.code || w.Header().Get("Retry-After") != tc.retryAfter {
				t.Errorf("got %d Retry-After %q, want %d %q", w.Code, w.Header().Get("Retry-After"), tc.code, tc.retryAfter)
			}
			if tc.code == 499 && w.Body.Len() != 0 {
				t.Errorf("wrote body %q for a gone client", w.Body)
			}
		})
	}
}

// INV-1, FR-FWD-1: the default transport never adds Accept-Encoding: gzip
// (http.Transport does unless DisableCompression is set).
func TestDefaultTransportDisablesCompression(t *testing.T) {
	if tr, ok := weirhttp.DefaultTransport().(*http.Transport); !ok || !tr.DisableCompression {
		t.Fatalf("default transport %T does not disable compression", weirhttp.DefaultTransport())
	}
}

// RFC 9110 §7.6.1, FR-STO-11: hop-by-hop fields from the origin never reach
// the client, on misses and pass-through as well as hits.
func TestWriteResponseDropsHopByHop(t *testing.T) {
	w := httptest.NewRecorder()
	resp := &weir.Response{StatusCode: 200, Header: http.Header{
		"Connection":  {"close, X-Conn-Only"},
		"Keep-Alive":  {"timeout=5"},
		"X-Conn-Only": {"1"},
		"Upgrade":     {"h2c"},
		"X-Keep":      {"1"},
	}, Body: io.NopCloser(strings.NewReader("ok"))}
	if err := weirhttp.WriteResponse(w, resp); err != nil {
		t.Fatalf("WriteResponse: %v", err)
	}
	for _, name := range []string{"Connection", "Keep-Alive", "X-Conn-Only", "Upgrade"} {
		if v, ok := w.Header()[name]; ok {
			t.Errorf("client got hop-by-hop %s %q", name, v)
		}
	}
	if w.Header().Get("X-Keep") != "1" || w.Body.String() != "ok" {
		t.Errorf("end-to-end field or body lost: %v %q", w.Header(), w.Body)
	}
}

// INV-1, FR-FWD-1: the default transport ignores HTTP_PROXY. Through a
// forward proxy, net/http sends a URL.Opaque path as an origin-form target
// the proxy cannot route.
func TestDefaultTransportIgnoresProxyEnv(t *testing.T) {
	if tr, ok := weirhttp.DefaultTransport().(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("default transport %T uses a proxy function", weirhttp.DefaultTransport())
	}
}

// FR-UPG-1, INV-1: an Upgrade without a websocket token (h2c from curl
// --http2 on an http URL, or an invented one) is served through the engine
// and keyed like a plain request; the origin never sees Upgrade or
// HTTP2-Settings. h2c next to websocket still routes around the engine
// (T-44).
func TestH2CUpgradeServedNormally(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &seen{}
		_, c := proxy(t, s, http.Header{"Cache-Control": {"max-age=60"}}, "hello")
		u := &url.URL{Scheme: "http", Host: "example.com", Path: "/page"}
		if code, _, body := get(t, c, u); code != http.StatusOK || body != "hello" {
			t.Fatalf("plain: status %d body %q", code, body)
		}
		send := func(upgrade string) (int, http.Header) {
			req := (&http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{
				"User-Agent":     {""},
				"Connection":     {"Upgrade, HTTP2-Settings"},
				"Upgrade":        {upgrade},
				"Http2-Settings": {"AAMAAABkAAQAAP__"},
			}}).WithContext(t.Context())
			resp, err := c.Do(req)
			if err != nil {
				t.Fatalf("Upgrade %q: %v", upgrade, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, resp.Header
		}
		code, h := send("h2c")
		if code != http.StatusOK || !strings.Contains(h.Get("Cache-Status"), "hit") {
			t.Errorf("h2c: status %d Cache-Status %q, want a hit on the plain entry", code, h.Get("Cache-Status"))
		}
		// SEC-2 (v1.2.0 review), T-44: an invented Upgrade value is ignored,
		// so it cannot take a request around the cache and its limiter.
		for range 5 {
			if code, h := send("nonsense"); code != http.StatusOK || !strings.Contains(h.Get("Cache-Status"), "hit") {
				t.Errorf("Upgrade nonsense: status %d Cache-Status %q, want a hit", code, h.Get("Cache-Status"))
			}
		}
		if code, _ := send("h2c, websocket"); code != http.StatusNotImplemented {
			t.Errorf("h2c, websocket: status %d, want 501 from Handler", code)
		}
		reqs := s.all()
		if len(reqs) != 1 {
			t.Fatalf("origin got %d requests, want 1", len(reqs))
		}
	})
}

// FR-UPG-1, INV-1: a miss with a lone h2c Upgrade reaches the origin
// without Upgrade or HTTP2-Settings.
func TestH2CUpgradeNotForwarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &seen{}
		_, c := proxy(t, s, http.Header{"Cache-Control": {"max-age=60"}}, "hello")
		u := &url.URL{Scheme: "http", Host: "example.com", Path: "/page"}
		req := (&http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{
			"User-Agent":     {""},
			"Connection":     {"Upgrade, HTTP2-Settings"},
			"Upgrade":        {"h2c"},
			"Http2-Settings": {"AAMAAABkAAQAAP__"},
		}}).WithContext(t.Context())
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		reqs := s.all()
		if resp.StatusCode != http.StatusOK || len(reqs) != 1 {
			t.Fatalf("status %d, origin requests %d", resp.StatusCode, len(reqs))
		}
		for _, name := range []string{"Upgrade", "Http2-Settings", "Connection"} {
			if v, ok := reqs[0].Header[name]; ok {
				t.Errorf("origin got %s %q", name, v)
			}
		}
	})
}

// FR-VAL-1, INV-1, RFC 9110 §4.2.3: an empty absolute-form path is "/";
// the key and the forwarded request both read RequestFrom's Path.
func TestAbsoluteFormEmptyPath(t *testing.T) {
	for _, target := range []string{"http://example.com", "http://example.com?x=1", "https://example.com"} {
		t.Run(target, func(t *testing.T) {
			r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n")))
			if err != nil {
				t.Fatalf("ReadRequest: %v", err)
			}
			if req := weirhttp.RequestFrom(r); req.Path != "/" {
				t.Fatalf("RequestFrom(%q).Path = %q, want /", target, req.Path)
			}
		})
	}
}

// FR-VAL-1, INV-1, T-6: an absolute-form target keeps the raw path and
// query bytes too. net/http leaves '#' in URL.Path and EscapedPath turns it
// into "%23", which would serve "/a#x" as the literal "/a%23x" instead of
// rejecting it like the origin-form target.
func TestRequestFromAbsoluteFormRaw(t *testing.T) {
	tests := []struct{ target, path, query string }{
		{"http://example.com/a#x", "/a#x", ""},
		{"http://example.com/a?q=1#f", "/a", "q=1#f"},
		{"http://example.com/a%7e/%2F?b=%41", "/a%7e/%2F", "b=%41"},
		{"http://example.com?q=1", "/", "q=1"},
		{"http://example.com", "/", ""},
		{"https://example.com:8443/p", "/p", ""},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + tt.target + " HTTP/1.1\r\nHost: example.com\r\n\r\n")))
			if err != nil {
				t.Fatalf("ReadRequest: %v", err)
			}
			req := weirhttp.RequestFrom(r)
			if req.Path != tt.path || req.RawQuery != tt.query {
				t.Fatalf("RequestFrom(%q) = path %q query %q, want %q %q", tt.target, req.Path, req.RawQuery, tt.path, tt.query)
			}
		})
	}
}

// FR-VAL-1, T-6: a fragment in an absolute-form target is rejected like
// one in origin-form, over the wire, and never reaches the origin.
func TestAbsoluteFormFragmentRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, err := weir.New(weir.Config{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = e.Close(context.Background()) }()
		origin := weir.OriginFunc(func(context.Context, *weir.Request) (*weir.Response, error) {
			t.Error("origin called for a fragment target")
			return nil, errors.New("unreachable")
		})
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET http://example.com/a#x HTTP/1.1\r\nHost: example.com\r\n\r\n")))
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		w := httptest.NewRecorder()
		weirhttp.Handler(e, origin).ServeHTTP(w, r.WithContext(t.Context()))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", w.Code)
		}
	})
}

// FR-VAL-1, INV-1, NFR-2: for every target net/http accepts, RequestFrom
// does not panic, and an absolute-form target keeps its raw bytes after the
// authority, so no '#' or escape is added or hidden before Validate.
func FuzzRequestFrom(f *testing.F) {
	f.Add("http://example.com/a#x")
	f.Add("http://example.com/a?q=1#f")
	f.Add("/a/b?c=%41")
	f.Fuzz(func(t *testing.T, target string) {
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n")))
		if err != nil {
			return
		}
		req := weirhttp.RequestFrom(r)
		_, rest, ok := strings.Cut(r.RequestURI, "://")
		i := strings.IndexAny(rest, "/?#")
		if !ok || strings.HasPrefix(r.RequestURI, "/") || i < 0 {
			return
		}
		want := strings.Replace(rest[i:], "?", "", 1)
		if rest[i] == '?' { // an empty http path is "/" (RFC 9110 §4.2.3)
			want = "/" + want
		}
		if req.Path+req.RawQuery != want {
			t.Fatalf("target %q: path %q query %q, want the raw bytes %q", r.RequestURI, req.Path, req.RawQuery, rest[i:])
		}
	})
}

type wrapRT struct{ http.RoundTripper }

// NFR-2: a program that wrapped http.DefaultTransport (tracing, a test
// double) must not turn every miss into a panic and a 502.
func TestNewTransportFromWrappedDefault(t *testing.T) {
	for name, base := range map[string]http.RoundTripper{
		"wrapped":      wrapRT{http.DefaultTransport},
		"nil":          nil,
		"typed nil":    (*http.Transport)(nil),
		"plain":        http.DefaultTransport,
		"custom proxy": &http.Transport{Proxy: http.ProxyFromEnvironment},
	} {
		t.Run(name, func(t *testing.T) {
			tr := weirhttp.NewTransportForTest(base)
			if !tr.DisableCompression || tr.Proxy != nil {
				t.Fatalf("DisableCompression=%v Proxy set=%v; want true and unset", tr.DisableCompression, tr.Proxy != nil)
			}
		})
	}
}

// NFR-2: a zero TransportOrigin is an error, not a nil dereference.
func TestTransportOriginWithoutTargetFails(t *testing.T) {
	_, err := (&weirhttp.TransportOrigin{}).Fetch(t.Context(), &weir.Request{Method: "GET", Path: "/"})
	if err == nil {
		t.Fatal("Fetch with no Target succeeded")
	}
}

type chunkBody struct {
	chunks []string
}

func (b *chunkBody) Read(p []byte) (int, error) {
	if len(b.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.chunks[0])
	b.chunks = b.chunks[1:]
	return n, nil
}
func (b *chunkBody) Close() error { return nil }

// A body of unknown length, or an event stream, is flushed as it arrives; a
// body with a Content-Length is copied without per-chunk flushes.
func TestWriteResponseFlushesStreams(t *testing.T) {
	for _, tt := range []struct {
		name   string
		header http.Header
		want   bool
	}{
		{"event stream", http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}, "Content-Length": {"6"}}, true},
		{"no content length", http.Header{"Content-Type": {"text/plain"}}, true},
		{"known length", http.Header{"Content-Type": {"text/plain"}, "Content-Length": {"6"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := weirhttp.WriteResponse(rec, &weir.Response{StatusCode: 200, Header: tt.header, Body: &chunkBody{[]string{"ab", "cd", "ef"}}})
			if err != nil || rec.Body.String() != "abcdef" {
				t.Fatalf("body %q err %v", rec.Body.String(), err)
			}
			if rec.Flushed != tt.want {
				t.Fatalf("flushed = %v, want %v", rec.Flushed, tt.want)
			}
		})
	}
}

// NFR-3: a client that goes away while the origin stream is idle ends the
// handler at once; without it the body read waits for the 60 s idle timeout.
func TestMiddlewareClientLeavesIdleStream(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	origin := weir.OriginFunc(func(context.Context, *weir.Request) (*weir.Response, error) {
		return &weir.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
	})
	e, err := weir.New(weir.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/events", nil)
	done := make(chan struct{})
	rw := &signalWriter{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{})}
	go func() {
		weirhttp.Handler(e, origin).ServeHTTP(rw, req)
		close(done)
	}()
	<-rw.wrote // the response is being streamed and the origin is idle
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // guard only; the handler returns at once
		t.Fatal("handler still waiting on an idle stream after the client left")
	}
}

// signalWriter closes wrote when the header is written.
type signalWriter struct {
	*httptest.ResponseRecorder
	once  sync.Once
	wrote chan struct{}
}

func (w *signalWriter) WriteHeader(code int) {
	w.ResponseRecorder.WriteHeader(code)
	w.once.Do(func() { close(w.wrote) })
}

// deadlineWriter records the write deadlines WriteResponse sets.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *deadlineWriter) SetWriteDeadline(t time.Time) error {
	w.deadlines = append(w.deadlines, t)
	return nil
}

// liveBody is a response body that says it still streams from the origin.
type liveBody struct {
	io.Reader
	idle time.Duration
}

func (liveBody) Close() error                { return nil }
func (b liveBody) StreamIdle() time.Duration { return b.idle }

// FR-TMO-2, T-18: every write of a live origin stream gets the stream's idle
// bound as its deadline, and the deadline is cleared afterwards because the
// connection serves the next request.
func TestWriteResponseDeadlineOnLiveStream(t *testing.T) {
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	body := strings.Repeat("x", 100<<10)
	resp := &weir.Response{StatusCode: 200, Header: http.Header{"Content-Length": {strconv.Itoa(len(body))}},
		Body: liveBody{strings.NewReader(body), time.Minute}}
	start := time.Now()
	if err := weirhttp.WriteResponse(w, resp); err != nil {
		t.Fatal(err)
	}
	if w.Body.Len() != len(body) {
		t.Fatalf("wrote %d bytes, want %d", w.Body.Len(), len(body))
	}
	if len(w.deadlines) < 3 { // 100 KiB in 32 KiB reads, then the reset
		t.Fatalf("%d deadlines set, want one per write and a reset", len(w.deadlines))
	}
	for i, d := range w.deadlines[:len(w.deadlines)-1] {
		if d.Before(start.Add(time.Minute)) || d.After(time.Now().Add(time.Minute)) {
			t.Fatalf("deadline %d = %v, want now + the idle bound", i, d)
		}
	}
	if last := w.deadlines[len(w.deadlines)-1]; !last.IsZero() {
		t.Fatalf("last deadline = %v, want it cleared", last)
	}
}

// FR-TMO-2: a stored body pins nothing at the origin, so its write has no
// deadline of Weir's.
func TestWriteResponseNoDeadlineOnStoredBody(t *testing.T) {
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	resp := &weir.Response{StatusCode: 200, Header: http.Header{"Content-Length": {"2"}}, Body: io.NopCloser(strings.NewReader("ok"))}
	if err := weirhttp.WriteResponse(w, resp); err != nil {
		t.Fatal(err)
	}
	if len(w.deadlines) != 0 {
		t.Fatalf("deadlines set on a stored body: %v", w.deadlines)
	}
}

// FR-FAIR-4: RequestFrom names the client by the peer address without its
// port, and by the raw value when it is not host:port.
func TestRequestFromSetsClient(t *testing.T) {
	for addr, want := range map[string]string{
		"203.0.113.9:4711":   "203.0.113.9",
		"[2001:db8::1]:4711": "2001:db8::1",
		"@":                  "@", // a unix socket peer
		"":                   "",
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/a", nil)
		r.RemoteAddr = addr
		if got := weirhttp.RequestFrom(r).Client; got != want {
			t.Errorf("RemoteAddr %q: Client = %q, want %q", addr, got, want)
		}
	}
}

// wrappedNoBody is what a server in front of weir can leave in a bodyless
// request: http.NoBody inside a wrapper, as Caddy's byte counter does.
type wrappedNoBody struct{ io.ReadCloser }

// FR-FWD-10: whether a GET has a body is read from its declared length, not
// from the body's type, so a wrapped empty body does not turn every GET into
// an uncached pass-through.
func TestRequestFromBodyOfGet(t *testing.T) {
	mk := func(method string, length int64, body io.ReadCloser) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), method, "http://example.com/a", nil)
		r.Body, r.ContentLength = body, length
		return r
	}
	payload := func() io.ReadCloser { return io.NopCloser(strings.NewReader("q")) }
	for _, tc := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"GET, no body", mk(http.MethodGet, 0, http.NoBody), false},
		{"GET, wrapped empty body", mk(http.MethodGet, 0, wrappedNoBody{http.NoBody}), false},
		{"HEAD, wrapped empty body", mk(http.MethodHead, 0, wrappedNoBody{http.NoBody}), false},
		{"GET with a body", mk(http.MethodGet, 1, payload()), true},
		{"GET with a chunked body", mk(http.MethodGet, -1, payload()), true},
		{"POST", mk(http.MethodPost, 1, payload()), true},
		{"POST, wrapped empty body", mk(http.MethodPost, 0, wrappedNoBody{http.NoBody}), true},
	} {
		if got := weirhttp.RequestFrom(tc.r).Body != nil; got != tc.want {
			t.Errorf("%s: body handed to the engine = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// P4, 04 §6.10: WriteResponse shares the response's value slices with the
// ResponseWriter instead of copying them. A handler that then adds to or
// replaces a field must not change the response, which for a hit is the
// stored entry's header. The response's own map is left as it was.
func TestWriteResponseSharesValuesSafely(t *testing.T) {
	clip := func(v ...string) []string { return slices.Clip(v) } // as a stored entry holds them
	h := http.Header{"Content-Type": clip("text/plain"), "Vary": clip("Accept"), "Connection": clip("X-Hop"), "X-Hop": clip("1"),
		"Content-Length": clip("2")}
	want := h.Clone()
	w := httptest.NewRecorder()
	if err := weirhttp.WriteResponse(w, &weir.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("ok"))}); err != nil {
		t.Fatal(err)
	}
	got := w.Header()
	if got.Get("Content-Type") != "text/plain" || len(got["Connection"]) != 0 || len(got["X-Hop"]) != 0 {
		t.Fatalf("written header %v, want the end-to-end fields only", got)
	}
	got.Add("Vary", "Cookie")
	got.Set("Content-Type", "text/html")
	got.Del("Content-Length")
	if !reflect.DeepEqual(h, want) {
		t.Fatalf("the response's header changed:\n got %v\nwant %v", h, want)
	}
}

// brokenBody returns its bytes and then an error that is not io.EOF: the
// origin connection broke mid-body.
type brokenBody struct{ n int }

func (b *brokenBody) Read(p []byte) (int, error) {
	if b.n == 0 {
		return 0, errors.New("origin connection reset")
	}
	n := min(len(p), b.n)
	clear(p[:n])
	b.n -= n
	return n, nil
}
func (b *brokenBody) Close() error { return nil }

// NFR-2, D-R7 (ADP-2 of the v1.2.0 review): a streamed body that breaks after
// the status line was sent must reach the client as a broken response, never
// as a clean end a browser or downstream cache would keep.
func TestMiddlewareAbortsTruncatedStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := weir.OriginFunc(func(context.Context, *weir.Request) (*weir.Response, error) {
			return &weir.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: &brokenBody{n: 1000}}, nil
		})
		e, err := weir.New(weir.Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Close(context.Background()) }()
		srv := httptest.NewTestServer(t, weirhttp.Handler(e, origin))
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/report", strings.NewReader("x"))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || err == nil {
			t.Fatalf("status %d, %d bytes, read error %v; want a read error", resp.StatusCode, len(b), err)
		}
	})
}
