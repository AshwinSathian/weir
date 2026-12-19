package weirhttp

import (
	"io"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/internal/keys"
)

// RequestFrom builds the engine request from r. Path and RawQuery come from
// the raw request target, so the engine keys and forwards the bytes the
// client sent (FR-FWD-1, INV-1). Absolute-form targets are cut after the
// authority; other targets fall back to the parsed URL.
//
// Client is the host of r.RemoteAddr, for Limiter.MaxPerClient. Behind a load
// balancer that is the balancer's address for every request: set Client from
// the header your balancer writes before turning the cap on.
func RequestFrom(r *http.Request) *weir.Request {
	req := &weir.Request{
		Method: r.Method,
		Scheme: "http",
		Host:   r.Host,
		Header: r.Header,
		Client: r.RemoteAddr,
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		req.Client = host
	}
	if r.TLS != nil {
		req.Scheme = "https"
	}
	if t := r.RequestURI; t == "*" || strings.HasPrefix(t, "/") {
		req.Path, req.RawQuery, _ = strings.Cut(t, "?")
	} else if _, rest, ok := strings.Cut(t, "://"); ok {
		// T-6: net/http leaves '#' in URL.Path and EscapedPath re-encodes it
		// as "%23", hiding a fragment Validate must reject (FR-VAL-1). The
		// authority ends at the first '/', '?' or '#' (RFC 3986 §3.2).
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			req.Path, req.RawQuery, _ = strings.Cut(rest[i:], "?")
		}
		// RFC 9110 §4.2.3: an empty http(s) path is "/". The key and the
		// forwarded request must agree on it (INV-1).
		if req.Path == "" {
			req.Path = "/"
		}
	} else {
		req.Path, req.RawQuery = r.URL.EscapedPath(), r.URL.RawQuery
	}
	// A GET or HEAD hands its body over only when the request declares one
	// (a Content-Length above 0, or chunked): it is then passed through with
	// it and never cached (FR-FWD-10). The body's type cannot decide that:
	// a server in front may wrap the http.NoBody of a bodyless request, as
	// Caddy does to count bytes, and every GET would then skip the cache.
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.ContentLength != 0 {
		req.Body = r.Body
	}
	return req
}

// WriteResponse writes resp to w, without hop-by-hop fields, and closes
// its body. While it writes a body that still streams from the origin it
// sets a write deadline of Timeouts.StreamIdle before each write and clears
// the deadline when it returns, which replaces the server's own write timeout
// for that response (FR-TMO-2).
func WriteResponse(w http.ResponseWriter, resp *weir.Response) error {
	defer resp.Body.Close()
	// The value slices are copied by reference into w.Header(), and for a
	// hit they are the stored entry's. That is safe because stored slices
	// are clipped (04 §6.10), so a later Add on w.Header() allocates instead
	// of writing into them, and Set and Del touch only the map. Hop-by-hop
	// fields the response still carries are dropped from w.Header(), which
	// is this response's; resp.Header is left alone. Before, a second clone
	// of the map cost 2 to 4 allocations on every hit (review PERF-5).
	h := w.Header()
	maps.Copy(h, resp.Header)
	keys.DropHopByHop(h, resp.Header["Connection"])
	w.WriteHeader(resp.StatusCode)
	// FR-TMO-2, T-18: a body still streaming from the origin holds the origin
	// connection, so a client that stops reading must not hold the write
	// forever. Each write of it gets the stream's own idle bound. A stored
	// body holds nothing, and a slow client may take as long as the server's
	// own timeouts allow.
	var idle time.Duration
	if s, ok := resp.Body.(interface{ StreamIdle() time.Duration }); ok {
		idle = s.StreamIdle()
	}
	flush := streamsToClient(h)
	if !flush && idle <= 0 {
		_, err := io.Copy(w, resp.Body)
		if err == nil {
			sendTrailers(w, resp.Body)
		}
		return err
	}
	// An event stream, or a body of unknown length, must reach the client as
	// it arrives: net/http holds back writes until its buffer fills, so one
	// event sent and then silence would not be seen. Same rule as
	// httputil.ReverseProxy.
	rc := http.NewResponseController(w)
	if idle > 0 {
		// The connection may serve another request after this one.
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	}
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if idle > 0 {
				_ = rc.SetWriteDeadline(time.Now().Add(idle)) // ErrNotSupported: the writer has no deadline
			}
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			if flush {
				_ = rc.Flush() // ErrNotSupported: nothing to flush
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				sendTrailers(w, resp.Body)
				return nil
			}
			return rerr
		}
	}
}

// sendTrailers copies the trailers of a streamed origin response to w, once
// its body has ended. A body reports them through a Trailer method, as the
// engine's stream bodies and both origins in this package do; a stored
// response has none. net/http sends a field set with http.TrailerPrefix as a
// trailer whether or not the Trailer header announced it, and drops them all
// when the response has a Content-Length.
func sendTrailers(w http.ResponseWriter, body io.ReadCloser) {
	t, ok := body.(interface{ Trailer() http.Header })
	if !ok {
		return
	}
	for name, vals := range t.Trailer() {
		w.Header()[http.TrailerPrefix+name] = vals
	}
}

// streamsToClient reports whether a response body should be flushed after each
// read: an event stream, or no Content-Length.
func streamsToClient(h http.Header) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Get("Content-Type"))), "text/event-stream") {
		return true
	}
	return h.Get("Content-Length") == ""
}

// WriteError writes the status that weir.StatusCode maps err to, with
// Retry-After when weir.RetryAfter has a hint. When the client has gone away
// it writes the bare status 499 and no body, so access logs record the
// disconnect instead of a 200 net/http would otherwise send (Caddy's
// reverse_proxy does the same).
func WriteError(w http.ResponseWriter, err error) {
	code := weir.StatusCode(err)
	if code == 499 {
		w.WriteHeader(code)
		return
	}
	if d, ok := weir.RetryAfter(err); ok {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(d.Seconds()), 10))
	}
	http.Error(w, http.StatusText(code), code)
}
