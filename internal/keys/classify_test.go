package keys

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func classifyCfg() *Config {
	return &Config{
		MaxPathBytes: 2048, MaxQueryBytes: 1024, MaxQueryParams: 32, MaxKeyedHeaderBytes: 1024,
		QueryDrop: []string{"utm_*"}, Cookies: []string{"lang"}, AcceptEncoding: []string{"gzip"},
	}
}

func classifyReq(method string, h http.Header) *Request {
	if h == nil {
		h = http.Header{}
	}
	return &Request{Method: method, Scheme: "https", Host: "Example.COM:443", Path: "/p", RawQuery: "a=1&utm_source=x", Header: h}
}

func TestClassifyMethods(t *testing.T) {
	// FR-KEY-2, FR-FWD-3, FR-FWD-4; 04 §3.1 step 2
	tests := []struct {
		method       string
		class        Class
		unsafe, head bool
		fwdMethod    string
	}{
		{"GET", ClassCacheable, false, false, "GET"},
		{"HEAD", ClassCacheable, false, true, "GET"},
		{"OPTIONS", ClassPass, false, false, "OPTIONS"},
		{"TRACE", ClassPass, false, false, "TRACE"},
		{"POST", ClassPass, true, false, "POST"},
		{"get", ClassPass, true, false, "get"},
		{"PURGE", ClassPass, true, false, "PURGE"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" classifies", func(t *testing.T) {
			c, err := Classify(classifyReq(tt.method, nil), classifyCfg())
			if err != nil {
				t.Fatal(err)
			}
			if c.Class != tt.class || c.Unsafe != tt.unsafe || c.Head != tt.head || c.Forwarded.Method != tt.fwdMethod {
				t.Fatalf("got class=%v unsafe=%v head=%v fwd=%q", c.Class, c.Unsafe, c.Head, c.Forwarded.Method)
			}
			if tt.class == ClassPass && c.FwdReason != FwdMethod {
				t.Fatalf("FwdReason = %v, want FwdMethod", c.FwdReason)
			}
		})
	}
}

func TestClassifyRejects(t *testing.T) {
	// FR-VAL-1, FR-UPG-1; T-44
	r := classifyReq("GET", http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}})
	if _, err := Classify(r, classifyCfg()); !errors.Is(err, ErrUpgrade) {
		t.Fatalf("upgrade: err = %v", err)
	}
	r = classifyReq("GET", nil)
	r.Path = "a"
	if _, err := Classify(r, classifyCfg()); reasonOf(err) != ReasonPath {
		t.Fatalf("bad path: err = %v", err)
	}
}

func TestClassifyCacheableForward(t *testing.T) {
	// FR-FWD-1, FR-FWD-5, FR-KEY-6, INV-1; T-1, T-5
	h := http.Header{
		"X-Forwarded-Host": {"evil.example"},
		"User-Agent":       {"x"},
		"Authorization":    {"Bearer t"},
		"Cache-Control":    {"max-age=0"},
		"Pragma":           {"no-cache"},
		"Cookie":           {"sid=1; lang=en"},
		"Accept-Encoding":  {"gzip, br"},
		"If-None-Match":    {`"a"`},
		"If-Match":         {`"a"`},
		"Range":            {"bytes=0-1"},
		"Connection":       {"close, Authorization, X-Tenant, Cookie, Accept-Encoding"},
		"X-Tenant":         {"t"},
		"Te":               {"trailers"},
	}
	r := classifyReq("GET", h)
	r.Body = http.NoBody // a bodyless request, as net/http hands it over
	cfg := classifyCfg()
	cfg.Allow = []string{"X-Tenant"}
	c, err := Classify(r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// RFC 9110 §7.6.1: Connection options go, except the keyed fields,
	// which the key already covers.
	want := http.Header{
		"Cache-Control":   {"max-age=0"},
		"Pragma":          {"no-cache"},
		"Cookie":          {"lang=en"},
		"Accept-Encoding": {"gzip"},
	}
	f := c.Forwarded
	if !equalHeader(f.Header, want) {
		t.Fatalf("forwarded header = %v, want %v", f.Header, want)
	}
	if f.Body != nil || c.HasBody {
		t.Fatal("fat GET body forwarded")
	}
	if f.Host != "example.com" || f.Path != "/p" || f.RawQuery != "a=1" {
		t.Fatalf("forwarded target = %q %q %q", f.Host, f.Path, f.RawQuery)
	}
	// FR-RNG-6: If-Match is not evaluated, so the Range beside it is ignored.
	if !c.Authorized || c.Range {
		t.Fatalf("Authorized=%v Range=%v", c.Authorized, c.Range)
	}
	delete(h, "If-Match")
	if c, err = Classify(classifyReq("GET", h), cfg); err != nil || !c.Range {
		t.Fatalf("without If-Match: Range=%v err=%v", c.Range, err)
	}
	if c.Origin != "https://example.com" || c.Partition != "https://example.com/p" {
		t.Fatalf("origin %q partition %q", c.Origin, c.Partition)
	}
	if c.URITag() != TagURI(c.Origin, "/p", "a=1") || c.OriginTag() != TagOrigin(c.Origin) {
		t.Fatal("tags do not match the forwarded target")
	}
	if len(r.Header) != len(h) || r.Header.Get("X-Forwarded-Host") == "" {
		t.Fatal("client header mutated")
	}
}

func TestAllowCannotForwardRawCookie(t *testing.T) {
	// INV-1, FR-KEY-6; T-1
	cfg := classifyCfg()
	cfg.Allow = []string{"Cookie"}
	c, err := Classify(classifyReq("GET", http.Header{"Cookie": {"sid=1"}}), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := c.Forwarded.Header["Cookie"]; ok {
		t.Fatalf("unkeyed Cookie forwarded: %q", v)
	}
}

func TestBodylessForwardHasNoBodyFields(t *testing.T) {
	// FR-FWD-1, INV-1, P2; T-5: a cacheable fetch has no body, so no field
	// may describe one, and the host is Forwarded.Host alone.
	h := http.Header{
		"Content-Length": {"5"}, "Expect": {"100-continue"}, "Trailer": {"X"},
		"Host": {"evil.example"}, "Content-Type": {"text/plain"},
	}
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprintf("ForwardAll=%v", all), func(t *testing.T) {
			cfg := classifyCfg()
			cfg.ForwardAll = all
			cfg.Allow = []string{"Content-Length", "Expect", "Trailer", "Host"}
			// The fields claim a body the request does not have.
			r := classifyReq("GET", h.Clone())
			c, err := Classify(r, cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Content-Length", "Expect", "Trailer", "Host"} {
				if v, ok := c.Forwarded.Header[name]; ok {
					t.Fatalf("%s forwarded: %q", name, v)
				}
			}
		})
	}
	c, _ := Classify(classifyReq("POST", h.Clone()), classifyCfg())
	if _, ok := c.Forwarded.Header["Host"]; ok || c.Forwarded.Header.Get("Content-Length") != "5" {
		t.Fatalf("pass forward: %v", c.Forwarded.Header)
	}
}

func TestClassifyNormalizePath(t *testing.T) {
	// FR-KEY-4, FR-FWD-5
	cfg := classifyCfg()
	cfg.NormalizePath = true
	r := classifyReq("GET", nil)
	r.Path = "/%7euser/%2f"
	c, err := Classify(r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Forwarded.Path != "/~user/%2F" {
		t.Fatalf("forwarded path %q", c.Forwarded.Path)
	}
}

func TestClassifyConditionalsParsed(t *testing.T) {
	// FR-SRV-2, FR-FWD-1
	ims := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		inm  []string
		want []string
	}{
		{"strong and weak tags kept", []string{`"a", W/"b"`, `"c,d"`}, []string{`"a"`, `W/"b"`, `"c,d"`}},
		{"star alone kept", []string{"*"}, []string{"*"}},
		{"malformed field ignored", []string{`"a", b`}, nil},
		{"unclosed quote ignored", []string{`"a`}, nil},
		{"star in list ignored", []string{`"a", *`}, nil},
		{"absent is nil", nil, nil},
		{"empty value is no tags", []string{""}, nil},
		{"separators only is no tags", []string{" , ,"}, nil},
		{"W/ without quote ignored", []string{`W/a`}, nil},
		{"DEL inside a tag ignored", []string{"\"a\x7fb\""}, nil}, // RFC 9110 §8.8.3: etagc excludes 0x7f
		{"over MaxKeyedHeaderBytes ignored", []string{strings.Repeat(`"",`, 400)}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{"If-Modified-Since": {ims.Format(http.TimeFormat)}}
			if tt.inm != nil {
				h["If-None-Match"] = tt.inm
			}
			c, err := Classify(classifyReq("GET", h), classifyCfg())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(c.ClientCond.IfNoneMatch, tt.want) {
				t.Fatalf("IfNoneMatch = %q, want %q", c.ClientCond.IfNoneMatch, tt.want)
			}
			// RFC 9110 §13.1.3: any If-None-Match, parsed or not, hides If-Modified-Since.
			if got := c.ClientCond.IfModifiedSince; got.Equal(ims) != (tt.inm == nil) {
				t.Fatalf("IfModifiedSince = %v with If-None-Match %q", got, tt.inm)
			}
			if c.Forwarded.Header["If-None-Match"] != nil || c.Forwarded.Header["If-Modified-Since"] != nil {
				t.Fatal("client conditionals forwarded")
			}
		})
	}
}

// NFR-3, P5: the partition string is bounded whatever the path length, and
// the bound keeps its prefix so two long paths that share one still share a
// partition.
func TestClassifyPartitionBounded(t *testing.T) {
	for _, n := range []int{maxPartitionBytes, 2000} {
		r := classifyReq("GET", nil)
		r.Path = "/" + strings.Repeat("a", n)
		c, err := Classify(r, classifyCfg())
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Partition) != maxPartitionBytes {
			t.Fatalf("path %d bytes: partition %d bytes, want %d", n+1, len(c.Partition), maxPartitionBytes)
		}
		if !strings.HasPrefix(c.Partition, c.Origin+"/aaa") {
			t.Fatalf("partition %q lost its prefix", c.Partition[:40])
		}
	}
}

// FR-SRV-2, T-30: If-Modified-Since is read with httpcc.ParseDate, so a date
// in the obsolete forms that http.ParseTime reads loosely (an RFC 850 zone
// resolved against the host's time zone) is ignored, never misread.
func TestClassifyIfModifiedSinceStrict(t *testing.T) {
	want := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, v string
		ok      bool
	}{
		{"IMF-fixdate", "Thu, 01 Oct 2026 12:00:00 GMT", true},
		{"RFC 850 in GMT", "Thursday, 01-Oct-26 12:00:00 GMT", true},
		{"asctime", "Thu Oct  1 12:00:00 2026", true},
		{"RFC 850 with a local zone ignored", "Thursday, 01-Oct-26 12:00:00 PST", false},
		{"one-digit day ignored", "Thu, 1 Oct 2026 12:00:00 GMT", false},
		{"asctime with a zero-padded day ignored", "Thu Oct 01 12:00:00 2026", false},
		{"garbage ignored", "yesterday", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Classify(classifyReq("GET", http.Header{"If-Modified-Since": {tc.v}}), classifyCfg())
			if err != nil {
				t.Fatal(err)
			}
			got := c.ClientCond.IfModifiedSince
			if tc.ok && !got.Equal(want) || !tc.ok && !got.IsZero() {
				t.Fatalf("IfModifiedSince = %v, ok %v", got, tc.ok)
			}
		})
	}
}

func TestClassifyRequestDirectives(t *testing.T) {
	// FR-SRV-8; D5
	h := http.Header{"Cache-Control": {"no-cache, no-store, max-age=5"}}
	cfg := classifyCfg()
	c, _ := Classify(classifyReq("GET", h), cfg)
	if !c.ReqCC.NoStore || c.ReqCC.NoCache || c.ReqCC.MaxAge.Set {
		t.Fatalf("not honored: %+v", c.ReqCC)
	}
	cfg.HonorRevalidation = true
	c, _ = Classify(classifyReq("GET", h), cfg)
	if !c.ReqCC.NoCache || !c.ReqCC.MaxAge.Set {
		t.Fatalf("honored: %+v", c.ReqCC)
	}
}

func TestClassifyPassForward(t *testing.T) {
	// FR-FWD-3, FR-LIM-7; 04 §3.1
	h := http.Header{
		"X-Custom":          {"1"},
		"Cookie":            {"sid=1"},
		"Accept-Encoding":   {"br"},
		"Connection":        {"keep-alive, X-Hop"},
		"X-Hop":             {"1"},
		"Keep-Alive":        {"timeout=5"},
		"Transfer-Encoding": {"chunked"},
	}
	r := classifyReq("POST", h)
	r.Body = io.NopCloser(strings.NewReader("x"))
	c, err := Classify(r, classifyCfg())
	if err != nil {
		t.Fatal(err)
	}
	want := http.Header{"X-Custom": {"1"}, "Cookie": {"sid=1"}, "Accept-Encoding": {"br"}}
	if !equalHeader(c.Forwarded.Header, want) {
		t.Fatalf("forwarded header = %v, want %v", c.Forwarded.Header, want)
	}
	if c.Forwarded.Body != r.Body || !c.HasBody || c.Forwarded.RawQuery != r.RawQuery {
		t.Fatal("pass request lost its body or query")
	}
	r.Body = http.NoBody
	if c, _ = Classify(r, classifyCfg()); c.HasBody {
		t.Fatal("http.NoBody counted as a body")
	}
	r.Body = io.NopCloser(strings.NewReader(""))
	h["Content-Length"] = []string{"0"}
	if c, _ = Classify(r, classifyCfg()); c.HasBody {
		t.Fatal("Content-Length: 0 counted as a body")
	}
}

func TestClassifyForwardAll(t *testing.T) {
	// FR-FWD-2; G4
	cfg := classifyCfg()
	cfg.ForwardAll = true
	h := http.Header{
		"User-Agent":                {"x"},
		"Cookie":                    {"sid=1; lang=en"},
		"Accept-Encoding":           {"br"},
		"If-None-Match":             {`"a"`},
		"Range":                     {"bytes=0-1"},
		"Connection":                {"X-Hop, Accept-Encoding"},
		"X-Hop":                     {"1"},
		"Upgrade-Insecure-Requests": {"1"},
	}
	c, err := Classify(classifyReq("GET", h), cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := http.Header{
		"User-Agent": {"x"}, "Cookie": {"sid=1; lang=en"}, "Accept-Encoding": {"identity"},
		"Upgrade-Insecure-Requests": {"1"},
	}
	if !equalHeader(c.Forwarded.Header, want) {
		t.Fatalf("forwarded header = %v, want %v", c.Forwarded.Header, want)
	}
}

func TestPassURITagUsesRewrittenQuery(t *testing.T) {
	// FR-INV-1; 04 §3.1: POST /p?utm_source=x must invalidate the URI a GET is stored under
	cfg := classifyCfg()
	cfg.NormalizePath = true
	cfg.QuerySort = true
	r := classifyReq("POST", nil)
	r.Path = "/%7ep"
	r.RawQuery = "b=2&utm_source=x&a=1"
	c, err := Classify(r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	get := classifyReq("GET", nil)
	get.Path, get.RawQuery = "/~p", "a=1&b=2"
	g, err := Classify(get, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.URITag() != g.URITag() {
		t.Fatal("pass URI tag differs from the cacheable URI tag")
	}
	if c.Forwarded.Path != "/%7ep" || c.Forwarded.RawQuery != "b=2&utm_source=x&a=1" {
		t.Fatalf("pass target rewritten: %q %q", c.Forwarded.Path, c.Forwarded.RawQuery)
	}
}

func TestTraceparentValidated(t *testing.T) {
	// FR-FWD-6; T-40
	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	tests := []struct {
		name    string
		noTrace bool
		in      http.Header
		want    http.Header
	}{
		{"valid headers forwarded", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1", "b=2"}, "X-Request-Id": {"r1"}},
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1", "b=2"}, "X-Request-Id": {"r1"}}},
		{"all-zero trace id drops both trace headers", false,
			http.Header{"Traceparent": {"00-00000000000000000000000000000000-00f067aa0ba902b7-01"}, "Tracestate": {"a=1"}},
			http.Header{}},
		{"all-zero parent id drops both", false,
			http.Header{"Traceparent": {"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01"}, "Tracestate": {"a=1"}},
			http.Header{}},
		{"uppercase hex drops both", false,
			http.Header{"Traceparent": {strings.ToUpper(tp)}, "Tracestate": {"a=1"}},
			http.Header{}},
		{"other version drops both", false,
			http.Header{"Traceparent": {"01" + tp[2:]}, "Tracestate": {"a=1"}},
			http.Header{}},
		{"trailing bytes drop both", false,
			http.Header{"Traceparent": {tp + "-x"}},
			http.Header{}},
		{"two traceparent lines drop both", false,
			http.Header{"Traceparent": {tp, tp}, "Tracestate": {"a=1"}},
			http.Header{}},
		{"tracestate alone dropped", false,
			http.Header{"Tracestate": {"a=1"}},
			http.Header{}},
		{"512-byte tracestate kept, traceparent kept", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {strings.Repeat("a", 512)}},
			http.Header{"Traceparent": {tp}, "Tracestate": {strings.Repeat("a", 512)}}},
		{"513-byte tracestate dropped, traceparent kept", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {strings.Repeat("a", 513)}},
			http.Header{"Traceparent": {tp}}},
		{"tracestate over the limit combined across lines dropped", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {strings.Repeat("a", 300), strings.Repeat("b", 300)}},
			http.Header{"Traceparent": {tp}}},
		// T-31: trace fields go forward unkeyed and still allow markers, so
		// they carry no byte a WAF rule is likely to reject.
		{"tracestate with markup dropped, traceparent kept", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=<script>"}},
			http.Header{"Traceparent": {tp}}},
		{"tracestate with a quote in a later line dropped", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1", "b='or'1"}},
			http.Header{"Traceparent": {tp}}},
		{"vendor tracestate shapes kept", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"dd=s:1;o:rum;t.dm:-4,190@nr=0-0-1-2", "dt=fw4;0;0", "v*x/y=a|b~c!d+e_f"}},
			http.Header{"Traceparent": {tp}, "Tracestate": {"dd=s:1;o:rum;t.dm:-4,190@nr=0-0-1-2", "dt=fw4;0;0", "v*x/y=a|b~c!d+e_f"}}},
		{"257 empty tracestate lines dropped", false,
			http.Header{"Traceparent": {tp}, "Tracestate": make([]string, 257)},
			http.Header{"Traceparent": {tp}}},
		{"an empty tracestate line drops the field", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1", ""}},
			http.Header{"Traceparent": {tp}}},
		{"33 tracestate lines dropped", false,
			http.Header{"Traceparent": {tp}, "Tracestate": slices.Repeat([]string{"a=1"}, 33)},
			http.Header{"Traceparent": {tp}}},
		{"tracestate with a dot-dot segment dropped", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=../../etc/passwd"}},
			http.Header{"Traceparent": {tp}}},
		{"request id with a dot-dot segment dropped", false,
			http.Header{"X-Request-Id": {"../../../../etc/passwd"}},
			http.Header{}},
		{"empty request id dropped", false,
			http.Header{"X-Request-Id": {""}},
			http.Header{}},
		{"request id with markup dropped", false,
			http.Header{"X-Request-Id": {"<script>alert(1)</script>"}},
			http.Header{}},
		{"request id with a percent escape dropped", false,
			http.Header{"X-Request-Id": {"%3Cscript%3E"}},
			http.Header{}},
		{"uuid, base64 and hierarchical request ids kept", false,
			http.Header{"X-Request-Id": {"|7b2f.1_Zm9v+YmFy/Zg==:0af7-65@a"}},
			http.Header{"X-Request-Id": {"|7b2f.1_Zm9v+YmFy/Zg==:0af7-65@a"}}},
		{"tracestate with a space dropped, traceparent kept", false,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1 b=2"}},
			http.Header{"Traceparent": {tp}}},
		{"128-byte request id kept", false,
			http.Header{"X-Request-Id": {strings.Repeat("r", 128)}},
			http.Header{"X-Request-Id": {strings.Repeat("r", 128)}}},
		{"129-byte request id dropped", false,
			http.Header{"X-Request-Id": {strings.Repeat("r", 129)}},
			http.Header{}},
		{"request id with space dropped", false,
			http.Header{"X-Request-Id": {"a b"}},
			http.Header{}},
		{"NoTraceHeaders forwards none", true,
			http.Header{"Traceparent": {tp}, "Tracestate": {"a=1"}, "X-Request-Id": {"r1"}},
			http.Header{}},
	}
	for _, tt := range tests {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ForwardAll=%v", tt.name, all), func(t *testing.T) {
				cfg := classifyCfg()
				cfg.NoTraceHeaders, cfg.ForwardAll = tt.noTrace, all
				c, err := Classify(classifyReq("GET", tt.in.Clone()), cfg)
				if err != nil {
					t.Fatal(err)
				}
				got := c.Forwarded.Header.Clone()
				delete(got, "Accept-Encoding")
				if !equalHeader(got, tt.want) {
					t.Fatalf("ForwardAll=%v: forwarded %v, want %v", all, got, tt.want)
				}
			})
		}
	}
}

func equalHeader(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// FR-SRV-5, FR-FWD-4, T-7: the Range pass-through adds the client's Range and
// If-Range lines to a copy; the cacheable forward keeps neither.
func TestAsRangePass(t *testing.T) {
	h := http.Header{"Range": {"bytes=0-1", "bytes=5-6"}, "If-Range": {`"v1"`}}
	c, err := Classify(classifyReq(http.MethodHead, h), classifyCfg())
	if err != nil {
		t.Fatal(err)
	}
	p := c.AsRangePass()
	if p.Class != ClassPass || p.Forwarded.Method != http.MethodGet {
		t.Fatalf("class %v method %s, want ClassPass GET", p.Class, p.Forwarded.Method)
	}
	if got := p.Forwarded.Header["Range"]; !slices.Equal(got, h["Range"]) || p.Forwarded.Header.Get("If-Range") != `"v1"` {
		t.Fatalf("pass forward header %v", p.Forwarded.Header)
	}
	if c.Forwarded.Header["Range"] != nil || c.Forwarded.Header["If-Range"] != nil {
		t.Fatalf("cacheable forward changed: %v", c.Forwarded.Header)
	}
	p.Forwarded.Header["Range"][0] = "x"
	if h["Range"][0] != "bytes=0-1" {
		t.Fatal("pass forward aliases the client's Range lines")
	}
}

func TestH2CKeyedLikePlainRequest(t *testing.T) {
	// FR-UPG-1, INV-1: an h2c upgrade request has the plain request's key,
	// and Upgrade and HTTP2-Settings never reach the origin, in either
	// forwarding mode, even when Connection does not name them.
	for _, all := range []bool{false, true} {
		cfg := classifyCfg()
		cfg.ForwardAll = all
		cfg.Allow = []string{"Upgrade", "Http2-Settings"}
		plain, err := Classify(classifyReq("GET", nil), cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, conn := range []string{"Upgrade, HTTP2-Settings", "Upgrade"} {
			h := http.Header{"Connection": {conn}, "Upgrade": {"h2c"}, "Http2-Settings": {"AAMAAABkAAQAAP__"}}
			c, err := Classify(classifyReq("GET", h), cfg)
			if err != nil {
				t.Fatalf("ForwardAll=%v Connection %q: %v", all, conn, err)
			}
			if c.Primary != plain.Primary {
				t.Errorf("ForwardAll=%v Connection %q: key differs from the plain request", all, conn)
			}
			for _, name := range []string{"Upgrade", "Http2-Settings", "Connection"} {
				if v, ok := c.Forwarded.Header[name]; ok {
					t.Errorf("ForwardAll=%v Connection %q: forwarded %s %q", all, conn, name, v)
				}
			}
		}
	}
}

func TestClassifyCanonicalizesRequestKeys(t *testing.T) {
	// INV-1, FR-FWD-2, §5.2.3, T-15: keys in any case are read as their
	// canonical field. Under ForwardAll a lowercase accept-encoding must not
	// reach the origin next to the bucket, nor a lowercase hop-by-hop field.
	cfg := classifyCfg()
	cfg.ForwardAll = true
	h := http.Header{"accept-encoding": {"br"}, "connection": {"x-hop"}, "x-hop": {"1"}, "keep-alive": {"5"}, "x-a": {"1"}, "X-A": {"2"}}
	r := classifyReq("GET", maps.Clone(h))
	c, err := Classify(r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	fh := c.Forwarded.Header
	want := http.Header{"Accept-Encoding": {"identity"}, "X-A": {"2", "1"}}
	if !maps.EqualFunc(fh, want, slices.Equal) {
		t.Fatalf("forwarded %v, want %v", fh, want)
	}
	if !maps.EqualFunc(r.Header, h, slices.Equal) || len(h) != 6 { // h's keys stay as sent
		t.Fatalf("caller's header changed: %v", r.Header)
	}
	if pc, _ := Classify(classifyReq("POST", http.Header{"connection": {"close"}, "upgrade-insecure-requests": {"1"}}), cfg); len(pc.Forwarded.Header["Connection"]) != 0 {
		t.Fatalf("pass forward kept Connection: %v", pc.Forwarded.Header)
	}
}

// FR-FAIR-1: the host hash follows the normalized host, so spellings of one
// host share a limiter slot count and paths on one host do too.
func TestClassifyHostHash(t *testing.T) {
	hash := func(host, path string) uint64 {
		r := classifyReq("GET", nil)
		r.Host, r.Path = host, path
		c, err := Classify(r, classifyCfg())
		if err != nil {
			t.Fatal(err)
		}
		return c.HostH
	}
	t.Run("case and default port normalize to one host", func(t *testing.T) {
		if hash("Example.COM:443", "/a") != hash("example.com", "/a") {
			t.Error("two spellings of one host hashed apart")
		}
	})
	t.Run("paths on one host share a hash", func(t *testing.T) {
		if hash("example.com", "/a") != hash("example.com", "/b") {
			t.Error("host hash depends on the path")
		}
	})
	t.Run("different hosts differ", func(t *testing.T) {
		if hash("example.com", "/a") == hash("example.org", "/a") {
			t.Error("two hosts share a hash")
		}
	})
}

// T-31, INV-1: unkeyed fields travel as the client sent them, so a value with
// CR, LF or NUL is dropped before an Origin that is not net/http can put it
// on the wire and split the request.
func TestControlBytesInUnkeyedFieldsDropped(t *testing.T) {
	for _, bad := range []string{"a\r\nX-Injected: 1", "a\nb", "a\rb", "a\x00b"} {
		for _, name := range []string{"Authorization", "Cache-Control", "Pragma", "X-Request-Id"} {
			cfg := classifyCfg()
			c, err := Classify(classifyReq("GET", http.Header{name: {"ok", bad}}), cfg)
			if err != nil {
				continue // rejected outright is fine too
			}
			if v, ok := c.Forwarded.Header[name]; ok {
				t.Errorf("%s with %q reached the forward as %q", name, bad, v)
			}
			if _, ok := c.Forwarded.Header["X-Injected"]; ok {
				t.Errorf("injected field appeared for %s", name)
			}
		}
	}
	c, err := Classify(classifyReq("GET", http.Header{"Authorization": {"Bearer ok"}}), classifyCfg())
	if err != nil || c.Forwarded.Header.Get("Authorization") != "Bearer ok" {
		t.Fatalf("a clean Authorization was lost: %v %v", c.Forwarded.Header, err)
	}
}

// FR-FWD-10, T-5: a GET or HEAD that carries a body is a pass-through with
// that body, never a cacheable request whose key ignores it.
func TestGetWithBodyIsPass(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		r := classifyReq(method, http.Header{"Content-Length": {"3"}})
		r.Body = io.NopCloser(strings.NewReader("fat"))
		c, err := Classify(r, classifyCfg())
		if err != nil {
			t.Fatal(err)
		}
		if c.Class != ClassPass || c.FwdReason != FwdBypass || !c.HasBody || c.Forwarded.Body == nil ||
			c.Forwarded.Method != method || c.Primary != ([32]byte{}) {
			t.Errorf("%s with a body: class %v reason %v hasBody %v method %q, want a pass-through with the body and no key",
				method, c.Class, c.FwdReason, c.HasBody, c.Forwarded.Method)
		}
		// No body after all: http.NoBody, or a declared length of 0.
		for _, bodyless := range []*Request{classifyReq(method, nil), classifyReq(method, http.Header{"Content-Length": {"0"}})} {
			bodyless.Body = http.NoBody
			if c, err := Classify(bodyless, classifyCfg()); err != nil || c.Class != ClassCacheable {
				t.Errorf("%s without a body: class %v, err %v; want cacheable", method, c.Class, err)
			}
		}
	}
}

// deferCfgs are configurations for the deferred-forward property: the first
// three defer the header (nothing keyed), the last two build it at once.
var deferCfgs = []Config{
	{MaxPathBytes: 256, MaxQueryBytes: 256, MaxQueryParams: 8, MaxKeyedHeaderBytes: 128, AcceptEncoding: []string{"gzip"}},
	{MaxPathBytes: 256, MaxQueryBytes: 256, MaxQueryParams: 8, MaxKeyedHeaderBytes: 128, AcceptEncoding: []string{"zstd", "gzip"},
		Allow: []string{"X-Tenant", "Cookie", "Range"}, QueryDrop: []string{"utm_*"}, QuerySort: true, NormalizePath: true, HonorRevalidation: true},
	{MaxPathBytes: 256, MaxQueryBytes: 256, MaxQueryParams: 8, MaxKeyedHeaderBytes: 128, AcceptEncoding: []string{"gzip"},
		ForwardAll: true, NoTraceHeaders: true, BypassHeaders: []string{"X-Admin"}},
	{MaxPathBytes: 256, MaxQueryBytes: 256, MaxQueryParams: 8, MaxKeyedHeaderBytes: 128, AcceptEncoding: []string{"gzip"},
		Headers: []string{"X-Tenant"}},
	{MaxPathBytes: 256, MaxQueryBytes: 256, MaxQueryParams: 8, MaxKeyedHeaderBytes: 128, AcceptEncoding: []string{"gzip"},
		Cookies: []string{"sid"}},
}

// checkDeferred asserts that ClassifyDeferred followed by Forward gives what
// Classify gives: the same error, key, forwarded request and flags (INV-1).
func checkDeferred(t *testing.T, r *Request, cfg *Config) {
	t.Helper()
	want, werr := Classify(r, cfg)
	got, gerr := ClassifyDeferred(r, cfg)
	if (werr == nil) != (gerr == nil) {
		t.Fatalf("errors differ: %v against %v", werr, gerr)
	}
	if werr != nil {
		return
	}
	if got.Primary != want.Primary {
		t.Fatalf("the deferred key differs from the eager one")
	}
	pending := got.fwdPending
	if pending && got.Forwarded.Header != nil {
		t.Fatal("a pending forward already has a header")
	}
	if nothingKeyed := len(cfg.Headers) == 0 && len(cfg.Cookies) == 0 && cfg.Assign == nil; pending && (!nothingKeyed || want.Class != ClassCacheable) {
		t.Fatalf("forward deferred although the key or the class needs it (class %v)", want.Class)
	}
	got.Forward()
	got.Forward() // a second call changes nothing
	if got.fwdPending {
		t.Fatal("still pending after Forward")
	}
	// The unexported bookkeeping differs by design; everything the engine
	// reads must not.
	got.cfg, want.cfg = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("deferred then Forward:\n got %+v\nwant %+v", got, want)
	}
}

// INV-1, NFR-5, FR-FWD-1: deferring the forwarded header changes when it is
// built and nothing else.
func TestDeferredForwardEqualsClassify(t *testing.T) {
	headers := []http.Header{
		nil,
		{"Accept-Encoding": {"gzip, br"}, "Cookie": {"sid=1; lang=en"}, "X-Tenant": {"a"}},
		{"Authorization": {"Bearer t"}, "Cache-Control": {"no-store"}, "Pragma": {"no-cache"}, "Connection": {"close, X-Tenant"}, "X-Tenant": {"b"}},
		{"Range": {"bytes=0-1"}, "If-Range": {`"a"`}, "If-None-Match": {`"a", W/"b"`}, "Traceparent": {"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}},
		{"X-Admin": {"1"}, "Cookie": {"a\x00b"}, "Accept-Encoding": {"\xff"}},
		{"accept-encoding": {"gzip"}, "x-tenant": {"lower"}}, // non-canonical keys
		{"Upgrade": {"websocket"}, "Connection": {"upgrade"}},
	}
	for ci := range deferCfgs {
		for _, method := range []string{"GET", "HEAD", "POST", "OPTIONS", "get"} {
			for hi, h := range headers {
				r := &Request{Method: method, Scheme: "https", Host: "Example.com:443", Path: "/a%7e", RawQuery: "b=2&utm_x=1&a=1", Header: h.Clone()}
				t.Run(fmt.Sprintf("cfg%d/%s/h%d", ci, method, hi), func(t *testing.T) { checkDeferred(t, r, &deferCfgs[ci]) })
			}
		}
	}
	// The common case really is deferred: without it this card saves nothing.
	c, err := ClassifyDeferred(&Request{Method: "GET", Scheme: "https", Host: "example.com", Path: "/a", Header: http.Header{}}, &deferCfgs[0])
	if err != nil || !c.fwdPending {
		t.Fatalf("a plain GET under a config with nothing keyed is not deferred (err %v)", err)
	}
}

func FuzzDeferredForward(f *testing.F) {
	// INV-1, FR-FWD-1, NFR-5
	f.Add(byte(0), "GET", "/a", "a=1&utm_x=2", "sid=1; x=2", "gzip;q=0.5, br", "evil", "X-Tenant")
	f.Add(byte(1), "HEAD", "/%7e/%2f", "b2=1&a=0", "lang=en", "*", "close, cookie", "Connection")
	f.Add(byte(2), "GET", "/", "", "a=1; a=2", "zstd;q=0", "1", "X-Admin")
	f.Add(byte(3), "GET", "/a", "", "sid=1", "gzip", " a ,b", "X-Tenant")
	f.Add(byte(4), "POST", "/a", "x", "sid=\xff", "", "bytes=0-1", "Range")
	f.Fuzz(func(t *testing.T, sel byte, method, path, query, cookie, ae, extra, name string) {
		h := http.Header{}
		for k, v := range map[string]string{"Cookie": cookie, "Accept-Encoding": ae, name: extra} {
			if v != "" && k != "" {
				h[k] = []string{v}
			}
		}
		r := &Request{Method: method, Scheme: "https", Host: "example.com", Path: path, RawQuery: query, Header: h}
		checkDeferred(t, r, &deferCfgs[int(sel)%len(deferCfgs)])
	})
}
