package weir

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/store"
)

func storableConfig(t *testing.T, mod func(*Config)) *Config {
	t.Helper()
	var c Config
	if mod != nil {
		mod(&c)
	}
	p, err := prepareConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return &p
}

func classifiedGET(path string, authorized bool) *keys.Classified {
	const origin = "https://example.com"
	return &keys.Classified{
		Forwarded:  keys.Request{Method: http.MethodGet, Scheme: "https", Host: "example.com", Path: path},
		Authorized: authorized,
		Origin:     origin,
		TagPath:    path,
	}
}

// originResp builds a response from name/value pairs.
func originResp(status int, kv ...string) *Response {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return &Response{StatusCode: status, Header: h}
}

var testRespTime = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

func TestErrorStatusesNotStored(t *testing.T) {
	// FR-STO-2, T-7: error pages are outside the default set even with explicit freshness.
	cfg := storableConfig(t, nil)
	for _, status := range []int{400, 401, 403, 500, 502, 503, 504} {
		d := storability(cfg, classifiedGET("/", false), originResp(status, "Cache-Control", "max-age=60"), nil, testRespTime)
		if d.ok || d.reason != "status" || !d.responseDriven {
			t.Errorf("status %d: got %+v, want not stored for status", status, d)
		}
	}
	if d := storability(cfg, classifiedGET("/", false), originResp(200, "Cache-Control", "max-age=60"), nil, testRespTime); !d.ok {
		t.Errorf("200 max-age=60 not stored: %+v", d)
	}
}

func TestSetCookieNotStored(t *testing.T) {
	// FR-STO-6, T-8
	resp := originResp(200, "Cache-Control", "max-age=60", "Set-Cookie", "sid=abc")
	t.Run("set-cookie blocks storage by default", func(t *testing.T) {
		d := storability(storableConfig(t, nil), classifiedGET("/", false), resp, nil, testRespTime)
		if d.ok || d.reason != "set-cookie" || !d.responseDriven {
			t.Fatalf("got %+v, want not stored for set-cookie", d)
		}
	})
	t.Run("StripSetCookie stores without it and leaves the response intact", func(t *testing.T) {
		cfg := storableConfig(t, func(c *Config) { c.Storable.StripSetCookie = true })
		c := classifiedGET("/", false)
		d := storability(cfg, c, resp, nil, testRespTime)
		if !d.ok {
			t.Fatalf("not stored: %+v", d)
		}
		e := buildEntry(cfg, c, resp, nil, testRespTime, testRespTime, d)
		if _, ok := e.Header["Set-Cookie"]; ok {
			t.Error("stored entry carries Set-Cookie")
		}
		if resp.Header.Get("Set-Cookie") != "sid=abc" {
			t.Error("Set-Cookie removed from the response the triggering client receives")
		}
	})
}

func TestAuthorizationRules(t *testing.T) {
	// FR-STO-5, T-8: RFC 9111 §3.5.
	cfg := storableConfig(t, nil)
	for _, tc := range []struct {
		name, cc   string
		authorized bool
		ok         bool
	}{
		{"max-age alone is not enough", "max-age=60", true, false},
		{"public allows storing", "public, max-age=60", true, true},
		{"s-maxage allows storing", "s-maxage=60", true, true},
		{"must-revalidate allows storing", "must-revalidate, max-age=60", true, true},
		{"unauthorized max-age is stored", "max-age=60", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := classifiedGET("/", tc.authorized)
			resp := originResp(200, "Cache-Control", tc.cc)
			d := storability(cfg, c, resp, nil, testRespTime)
			if d.ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", d.ok, tc.ok, d)
			}
			if !tc.ok && (d.reason != "authorization" || d.responseDriven) {
				t.Errorf("got %+v, want request-driven authorization", d)
			}
			if tc.ok && tc.authorized {
				if e := buildEntry(cfg, c, resp, nil, testRespTime, testRespTime, d); e.Flags&store.FlagFromAuthorized == 0 {
					t.Error("entry lacks FlagFromAuthorized")
				}
			}
		})
	}
}

func TestAuthorizationNeedsBarePublic(t *testing.T) {
	// FR-STO-5, T-8: the permission needs a well-formed field. "public=no"
	// is not the public directive, and a directive read out of an unclosed
	// quote is a guess that may restrict but never widen.
	cfg := storableConfig(t, nil)
	for _, cc := range []string{
		"public=no, max-age=60",
		"public, public=no, max-age=60",
		`foo="bar, public, max-age=60`,
		`max-age="60, public, s-maxage=60`,
		`foo="bar, must-revalidate, max-age=60`,
		"must-revalidate=no, max-age=60",
		`s-maxage=60, foo="bar`,
	} {
		d := storability(cfg, classifiedGET("/", true), originResp(200, "Cache-Control", cc), nil, testRespTime)
		if d.ok || d.reason != "authorization" {
			t.Errorf("%s on an Authorization request: %+v, want refused for authorization", cc, d)
		}
	}
	for _, cc := range []string{"public, max-age=60", `public, foo="a,b", max-age=60`, "must-revalidate, max-age=60"} {
		if d := storability(cfg, classifiedGET("/", true), originResp(200, "Cache-Control", cc), nil, testRespTime); !d.ok {
			t.Errorf("%s on an Authorization request refused: %+v", cc, d)
		}
	}
}

func TestAuthorizationNeedsValidSMaxage(t *testing.T) {
	// FR-STO-5, T-8: RFC 9111 §4.2.1 makes an invalid or conflicting
	// s-maxage unusable, so it cannot grant the §3.5 permission.
	cfg := storableConfig(t, nil)
	for _, tc := range []struct {
		name, cc string
		ok       bool
	}{
		{"invalid s-maxage does not permit", "s-maxage=abc", false},
		{"differing s-maxage values do not permit", "s-maxage=60, s-maxage=120", false},
		{"repeated equal s-maxage permits", "s-maxage=60, s-maxage=60", true},
		{"valid s-maxage beside invalid max-age does not permit", "s-maxage=600, max-age=abc, stale-if-error=86400", false},
		{"valid s-maxage beside conflicting max-age does not permit", "s-maxage=600, max-age=60, max-age=0", false},
		{"public with invalid s-maxage still permits", "public, s-maxage=abc, max-age=60", true},
		{"must-revalidate with invalid s-maxage still permits", "must-revalidate, s-maxage=abc, max-age=60", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := originResp(200, "Cache-Control", tc.cc, "Etag", `"v1"`)
			d := storability(cfg, classifiedGET("/", true), resp, nil, testRespTime)
			if d.ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", d.ok, tc.ok, d)
			}
			if !tc.ok && (d.reason != "authorization" || d.responseDriven) {
				t.Errorf("got %+v, want request-driven authorization", d)
			}
		})
	}
}

func TestNoExtensionBasedCaching(t *testing.T) {
	// FR-STO-8, T-6: storability comes from origin headers, never the path.
	cfg := storableConfig(t, nil)
	for _, path := range []string{"/static/app.css", "/account;x.css", "/a.js", "/img.png"} {
		resp := originResp(200, "Content-Type", "text/css")
		d := storability(cfg, classifiedGET(path, false), resp, []byte("body{}"), testRespTime)
		if d.ok || d.reason != "no-freshness" || !d.responseDriven {
			t.Errorf("%s: got %+v, want not stored for no-freshness", path, d)
		}
	}
}

func TestRedirect302NeedsExplicitFreshness(t *testing.T) {
	// FR-STO-2, FR-STO-8, D39
	cfg := storableConfig(t, nil)
	lm := testRespTime.Add(-24 * time.Hour).Format(http.TimeFormat)
	for _, tc := range []struct {
		name   string
		status int
		kv     []string
		ok     bool
	}{
		{"302 with max-age is stored", 302, []string{"Cache-Control", "max-age=60"}, true},
		{"307 with Expires is stored", 307, []string{"Expires", testRespTime.Add(time.Minute).Format(http.TimeFormat)}, true},
		{"302 with only Last-Modified is not stored", 302, []string{"Last-Modified", lm}, false},
		{"307 with only public is not stored", 307, []string{"Cache-Control", "public"}, false},
		{"301 with only Last-Modified is stored heuristically", 301, []string{"Last-Modified", lm}, true},
		// FR-TCC-2: a targeted field replaces Expires, so a targeted field
		// with no freshness of its own leaves the 302 without any.
		{"302 with Expires under a targeted field is not stored", 302, []string{"Expires", testRespTime.Add(time.Minute).Format(http.TimeFormat), "Cdn-Cache-Control", "public=?0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := storability(cfg, classifiedGET("/", false), originResp(tc.status, tc.kv...), nil, testRespTime)
			if d.ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", d.ok, tc.ok, d)
			}
			if !tc.ok && d.reason != "no-freshness" {
				t.Errorf("reason = %q, want no-freshness", d.reason)
			}
		})
	}
}

// FR-STO-14: identity is the absence of a coding in any letter case, so it
// adds no Accept-Encoding variant; any other coding does.
func TestContentEncodingIdentityAnyCase(t *testing.T) {
	cfg := storableConfig(t, nil)
	for _, tc := range []struct {
		ce   string
		vary bool
	}{
		{"identity", false},
		{"IDENTITY", false},
		{"Identity, identity", false},
		{"gzip", true},
		{"identity, br", true},
	} {
		d := storability(cfg, classifiedGET("/", false), originResp(200, "Cache-Control", "max-age=60", "Content-Encoding", tc.ce), nil, testRespTime)
		if got := slices.Contains(d.varyNames, "Accept-Encoding"); got != tc.vary {
			t.Errorf("Content-Encoding %q: Accept-Encoding variant = %v, want %v", tc.ce, got, tc.vary)
		}
	}
}

func TestStorabilityReasons(t *testing.T) {
	// FR-STO-1, FR-STO-3, FR-STO-4, FR-STO-7, FR-STO-8, FR-STO-9, FR-STO-12, T-31
	etag := `"v1"`
	for _, tc := range []struct {
		name           string
		method         string
		reqNoStore     bool
		kv             []string
		body           int
		reason         string // "" means stored
		responseDriven bool
	}{
		{name: "HEAD forward is not stored", method: http.MethodHead, kv: []string{"Cache-Control", "max-age=60"}, reason: "method"},
		{name: "request no-store is request-driven", reqNoStore: true, kv: []string{"Cache-Control", "max-age=60"}, reason: "no-store"},
		{name: "response no-store", kv: []string{"Cache-Control", "no-store, max-age=60"}, reason: "no-store", responseDriven: true},
		{name: "must-understand overrides response no-store", kv: []string{"Cache-Control", "no-store, must-understand, max-age=60"}},
		{name: "qualified private counts", kv: []string{"Cache-Control", `private="x", max-age=60`}, reason: "private", responseDriven: true},
		{name: "Vary is stored as a variant", kv: []string{"Cache-Control", "max-age=60", "Vary", "Accept-Language"}},
		{name: "Vary: * is refused", kv: []string{"Cache-Control", "max-age=60", "Vary", "accept, *"}, reason: "vary-star", responseDriven: true},
		{name: "public alone is stored", kv: []string{"Cache-Control", "public"}},
		{name: "ETag with no-cache is stored", kv: []string{"Cache-Control", "no-cache", "ETag", etag}},
		{name: "ETag with max-age=0 is stored", kv: []string{"Cache-Control", "max-age=0", "ETag", etag}},
		{name: "body plus headers over the limit", kv: []string{"Cache-Control", "max-age=60"}, body: 1024 - len("Cache-Control") - len("max-age=60") + 1, reason: "too-large", responseDriven: true},
		{name: "body plus headers at the limit", kv: []string{"Cache-Control", "max-age=60"}, body: 1024 - len("Cache-Control") - len("max-age=60")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := storableConfig(t, func(c *Config) { c.Storable.MaxObjectBytes = 1024 })
			c := classifiedGET("/", false)
			if tc.method != "" {
				c.Forwarded.Method = tc.method
			}
			c.ReqCC.NoStore = tc.reqNoStore
			d := storability(cfg, c, originResp(200, tc.kv...), make([]byte, tc.body), testRespTime)
			if tc.reason == "" {
				if !d.ok {
					t.Fatalf("not stored: %+v", d)
				}
				return
			}
			if d.ok || d.reason != tc.reason || d.responseDriven != tc.responseDriven {
				t.Fatalf("got %+v, want reason %q responseDriven %v", d, tc.reason, tc.responseDriven)
			}
		})
	}
}

func TestEntryHeadersClipped(t *testing.T) {
	// FR-STO-11, FR-STO-13, P4, 04 §6.10: every stored value slice has
	// len == cap, so a served clone's Header.Add never writes into it.
	cfg := storableConfig(t, nil)
	c := classifiedGET("/", false)
	h := http.Header{}
	for _, kv := range [][2]string{
		{"Cache-Control", "max-age=60"}, {"Content-Type", "text/plain"}, {"X-Multi", "a"}, {"X-Multi", "b"},
		{"Connection", "X-Hop"}, {"X-Hop", "1"}, {"Keep-Alive", "timeout=5"}, {"Transfer-Encoding", "chunked"},
		{"Proxy-Authenticate", "Basic"}, {"Proxy-Authentication-Info", "x"}, {"Age", "10"},
		{"Clear-Site-Data", `"cookies"`}, {"Authentication-Info", "nextnonce=x"}, {"Set-Cookie2", "a=1"},
	} {
		h.Add(kv[0], kv[1])
	}
	h["X-Spare"] = append(make([]string, 0, 8), "v") // spare capacity to clip
	resp := &Response{StatusCode: 200, Header: h}
	before := h.Clone()
	d := storability(cfg, c, resp, nil, testRespTime)
	if !d.ok {
		t.Fatalf("not stored: %+v", d)
	}
	e := buildEntry(cfg, c, resp, []byte("hi"), testRespTime.Add(-time.Second), testRespTime, d)

	for name, vals := range e.Header {
		if len(vals) != cap(vals) {
			t.Errorf("%s: len %d cap %d", name, len(vals), cap(vals))
		}
	}
	// SEC-13 of the v1.2 review: fields meant for the one client that got
	// the response are never replayed to the others (Clear-Site-Data would
	// log every visitor out for the TTL).
	for _, name := range []string{"Connection", "X-Hop", "Keep-Alive", "Transfer-Encoding", "Proxy-Authenticate", "Proxy-Authentication-Info", "Age",
		"Clear-Site-Data", "Authentication-Info", "Set-Cookie2"} {
		if _, ok := e.Header[name]; ok {
			t.Errorf("stored header keeps %s", name)
		}
	}
	if got := e.Header["X-Multi"]; !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("X-Multi = %q", got)
	}
	if got := e.Header.Get("Date"); got != testRespTime.Format(http.TimeFormat) {
		t.Errorf("Date = %q, want the response time", got)
	}
	if !e.Date.Equal(testRespTime) {
		t.Errorf("entry Date = %v", e.Date)
	}

	if len(h) != len(before) || h.Get("Age") != "10" || h.Get("Date") != "" {
		t.Error("buildEntry modified the origin response header")
	}
}

func TestBuildEntry(t *testing.T) {
	// FR-FRS-5, FR-STO-13, 04 §4.2 retention, 05 §4 tags.
	t0 := testRespTime.Add(-2 * time.Second)
	date := testRespTime.Add(-time.Hour).Format(http.TimeFormat)
	lm := testRespTime.Add(-48 * time.Hour).Format(http.TimeFormat)
	for _, tc := range []struct {
		name     string
		kv       []string
		u        float64
		lifetime time.Duration
		flags    store.Flags
		expires  time.Duration // after StoredAt
	}{
		{
			name: "jitter shortens, retention adds the stale window",
			kv:   []string{"Cache-Control", "max-age=100, stale-while-revalidate=30, stale-if-error=50", "Date", date},
			u:    0.5, lifetime: 95 * time.Second,
			expires: 95*time.Second - 2*time.Second + 50*time.Second,
		},
		{
			name: "Keep applies with a validator",
			kv:   []string{"Cache-Control", "max-age=100", "ETag", `"x"`},
			u:    0, lifetime: 100 * time.Second,
			expires: 98*time.Second + 5*time.Minute,
		},
		{
			name: "short lifetimes are not jittered",
			kv:   []string{"Cache-Control", "max-age=5"},
			u:    0.99, lifetime: 5 * time.Second,
			expires: 3 * time.Second,
		},
		{
			name: "no-cache heuristic entry has no stale windows",
			kv:   []string{"Cache-Control", "no-cache", "Last-Modified", lm, "Age", "600"},
			u:    0, lifetime: time.Hour, // 10% of 48h, capped at HeuristicMax
			flags:   store.FlagNoCache | store.FlagHeuristic,
			expires: time.Hour - 602*time.Second + 5*time.Minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := storableConfig(t, func(c *Config) {
				u := tc.u
				c.Rand = func() float64 { return u }
			})
			c := classifiedGET("/p", false)
			resp := originResp(200, tc.kv...)
			d := storability(cfg, c, resp, []byte("body"), testRespTime)
			if !d.ok {
				t.Fatalf("not stored: %+v", d)
			}
			e := buildEntry(cfg, c, resp, []byte("body"), t0, testRespTime, d)
			if e.Kind != store.KindResponse || e.Status != 200 || string(e.Body) != "body" {
				t.Fatalf("entry = %+v", e)
			}
			if !e.StoredAt.Equal(testRespTime) || !e.RequestTime.Equal(t0) || e.FetchDuration != 2*time.Second {
				t.Errorf("times: stored %v request %v fetch %v", e.StoredAt, e.RequestTime, e.FetchDuration)
			}
			// 05 E-8: no purge names an origin, so the origin tag is the owner only.
			if !slices.Equal(e.Tags, []store.Tag{store.TagGlobal(), c.URITag(), c.PathTag()}) || e.Owner != c.OriginTag() {
				t.Error("tags or owner wrong")
			}
			if e.Flags != tc.flags {
				t.Errorf("flags = %b, want %b", e.Flags, tc.flags)
			}
			if e.Lifetime != tc.lifetime {
				t.Errorf("lifetime = %v, want %v", e.Lifetime, tc.lifetime)
			}
			if got := e.Expires.Sub(e.StoredAt); got != tc.expires {
				t.Errorf("retention = %v, want %v", got, tc.expires)
			}
		})
	}
}

// FR-STO-11: a stored body carries its own length. An Origin that declares
// a Content-Length its body does not have (a custom Origin or a handler, not
// TransportOrigin, which checks it) must not plant a wrong length that every
// hit repeats; net/http would cut those connections short.
func TestBuildEntryContentLengthIsBodyLength(t *testing.T) {
	cfg := storableConfig(t, nil)
	c := classifiedGET("/p", false)
	for _, tc := range []struct {
		name   string
		status int
		kv     []string
		want   string
	}{
		{"declared length larger than the body is replaced", 200, []string{"Cache-Control", "max-age=60", "Content-Length", "100"}, "4"},
		{"declared length smaller than the body is replaced", 200, []string{"Cache-Control", "max-age=60", "Content-Length", "1"}, "4"},
		{"missing length is added", 200, []string{"Cache-Control", "max-age=60"}, "4"},
		{"a 204 gets none", 204, []string{"Cache-Control", "max-age=60"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := originResp(tc.status, tc.kv...)
			body := []byte("body")
			if tc.status == 204 {
				body = nil
			}
			d := storability(cfg, c, resp, body, testRespTime)
			if !d.ok {
				t.Fatalf("not stored: %+v", d)
			}
			e := buildEntry(cfg, c, resp, body, testRespTime, testRespTime, d)
			if got := e.Header.Get("Content-Length"); got != tc.want {
				t.Errorf("Content-Length = %q, want %q", got, tc.want)
			}
		})
	}
}

// FR-FRS-3: NoHeuristic turns the Last-Modified heuristic off. The response
// is still stored for its validator, with a lifetime of zero, so every use
// revalidates. DefaultTTL, an explicit operator choice, still applies.
func TestNoHeuristic(t *testing.T) {
	lm := testRespTime.Add(-48 * time.Hour).Format(http.TimeFormat)
	c := classifiedGET("/p", false)
	for _, tc := range []struct {
		name string
		mod  func(*Config)
		kv   []string
		want time.Duration
	}{
		{"default heuristic is 10% capped at 1h", nil, []string{"Last-Modified", lm}, time.Hour},
		{"NoHeuristic gives zero", func(c *Config) { c.Freshness.NoHeuristic = true }, []string{"Last-Modified", lm}, 0},
		{"NoHeuristic wins over a fraction", func(c *Config) {
			c.Freshness.NoHeuristic = true
			c.Freshness.HeuristicFraction = 0.5
		}, []string{"Last-Modified", lm}, 0},
		{"NoHeuristic leaves explicit max-age alone", func(c *Config) { c.Freshness.NoHeuristic = true }, []string{"Last-Modified", lm, "Cache-Control", "max-age=60"}, time.Minute},
		{"NoHeuristic leaves DefaultTTL alone", func(c *Config) {
			c.Freshness.NoHeuristic = true
			c.Freshness.DefaultTTL = 30 * time.Second
		}, []string{"ETag", `"a"`}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := storableConfig(t, tc.mod)
			d := storability(cfg, c, originResp(200, tc.kv...), []byte("body"), testRespTime)
			if !d.ok {
				t.Fatalf("not stored: %+v", d)
			}
			if d.lifetime != tc.want {
				t.Errorf("lifetime = %v, want %v", d.lifetime, tc.want)
			}
		})
	}
}

func TestRetentionFloorAndSaturation(t *testing.T) {
	// FR-STL-2, FR-FRS-4, 04 §4.2: retention is at least StoredAt + 1s, and a
	// huge Keep never wraps it into the past.
	cfg := storableConfig(t, func(c *Config) { c.Freshness.Keep = 1<<63 - 1 })
	c := classifiedGET("/", false)
	resp := originResp(200, "Cache-Control", "max-age=0", "ETag", `"x"`)
	d := storability(cfg, c, resp, nil, testRespTime)
	e := buildEntry(cfg, c, resp, nil, testRespTime, testRespTime, d)
	if !e.Expires.After(e.StoredAt.Add(time.Hour)) {
		t.Errorf("huge Keep: expires %v", e.Expires)
	}
	cfg = storableConfig(t, nil)
	resp = originResp(200, "Cache-Control", "public, max-age=10", "Age", "100")
	d = storability(cfg, c, resp, nil, testRespTime)
	e = buildEntry(cfg, c, resp, nil, testRespTime, testRespTime, d)
	if got := e.Expires.Sub(e.StoredAt); got != time.Second {
		t.Errorf("retention = %v, want the 1s floor", got)
	}
}

func TestOriginHeaderKeysCanonicalized(t *testing.T) {
	// INV-4, FR-STO-4, FR-STO-6, T-8: storability reads canonical keys, so a
	// non-canonical key from a custom Origin must not skip a check.
	origin := OriginFunc(func(context.Context, *Request) (*Response, error) {
		return &Response{StatusCode: 200, Header: http.Header{
			"Cache-Control": {"max-age=60"},
			"cache-control": {"private"},
			"set-cookie":    {"sid=victim"},
		}}, nil
	})
	resp, err := safeFetch(t.Context(), origin, &Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Header["Cache-Control"]; !slices.Equal(got, []string{"max-age=60", "private"}) {
		t.Errorf("Cache-Control = %q, want both lines merged", got)
	}
	if len(resp.Header) != 2 || resp.Header.Get("Set-Cookie") != "sid=victim" {
		t.Errorf("header = %v, want Set-Cookie canonical", resp.Header)
	}
	d := storability(storableConfig(t, nil), classifiedGET("/", false), resp, nil, testRespTime)
	if d.ok || d.reason != "private" {
		t.Errorf("got %+v, want not stored for private", d)
	}
}

func TestUnkeyedRequestNeverResponseDriven(t *testing.T) {
	// FR-STO-12, T-31: Authorization and a request no-store reach the origin
	// unkeyed, so no refusal under them may license a hit-for-miss marker,
	// whatever reason wins.
	cfg := storableConfig(t, nil)
	for _, tc := range []struct {
		name string
		mod  func(*keys.Classified)
		resp *Response
	}{
		{"authorized error status", func(c *keys.Classified) { c.Authorized = true }, originResp(500, "Cache-Control", "public, max-age=60")},
		{"authorized set-cookie", func(c *keys.Classified) { c.Authorized = true }, originResp(200, "Cache-Control", "public, max-age=60", "Set-Cookie", "a=b")},
		{"authorized private", func(c *keys.Classified) { c.Authorized = true }, originResp(200, "Cache-Control", "private, s-maxage=60")},
		{"no-store request, error status", func(c *keys.Classified) { c.ReqCC.NoStore = true }, originResp(403, "Cache-Control", "max-age=60")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := classifiedGET("/", false)
			tc.mod(c)
			if d := storability(cfg, c, tc.resp, nil, testRespTime); d.ok || d.responseDriven {
				t.Errorf("got %+v, want refused and not response-driven", d)
			}
		})
	}
}

func TestNormalizeResponseLeavesOriginHeaderAlone(t *testing.T) {
	// INV-4, P4: canonicalizing must not write into a header map or value
	// array the Origin may reuse across responses, and duplicate keys merge
	// canonical-first in a fixed order.
	shared := http.Header{
		"Cache-Control": append(make([]string, 0, 4), "max-age=60"),
		"cache-control": {"private"},
		"CACHE-CONTROL": {"no-cache"},
	}
	snapshot := map[string][]string{}
	for k, v := range shared {
		snapshot[k] = slices.Clone(v[:cap(v)])
	}
	for range 20 {
		r := &Response{StatusCode: 200, Header: shared}
		normalizeResponse(r)
		if got := r.Header["Cache-Control"]; !slices.Equal(got, []string{"max-age=60", "no-cache", "private"}) {
			t.Fatalf("Cache-Control = %q", got)
		}
	}
	for k, v := range shared {
		if !slices.Equal(v[:cap(v)], snapshot[k]) || len(shared) != 3 {
			t.Fatalf("origin header changed: %s = %q", k, v[:cap(v)])
		}
	}
}

func TestVaryPolicyStorability(t *testing.T) {
	// FR-KEY-9, T-15: sensitive names refuse storage unless allowed;
	// VaryStrict refuses any name not in VaryAllow.
	for _, tc := range []struct {
		name   string
		mode   VaryMode
		allow  []string
		vary   string
		reason string // "" means stored
	}{
		{name: "auto folds an unconfigured name", vary: "X-Custom"},
		{name: "auto refuses Cookie", vary: "accept, cookie", reason: "vary-sensitive"},
		{name: "auto refuses Authorization", vary: "Authorization", reason: "vary-sensitive"},
		{name: "auto refuses Proxy-Authorization", vary: "proxy-authorization", reason: "vary-sensitive"},
		{name: "VaryAllow admits Cookie", allow: []string{"Cookie"}, vary: "Cookie"},
		{name: "strict refuses an unlisted name", mode: VaryStrict, allow: []string{"Accept-Language"}, vary: "Accept-Language, X-Custom", reason: "vary-strict"},
		{name: "strict stores listed names", mode: VaryStrict, allow: []string{"Accept-Language"}, vary: "accept-language"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := storableConfig(t, func(c *Config) { c.Key.Vary, c.Key.VaryAllow = tc.mode, tc.allow })
			d := storability(cfg, classifiedGET("/", false), originResp(200, "Cache-Control", "max-age=60", "Vary", tc.vary), nil, testRespTime)
			if tc.reason == "" {
				if !d.ok {
					t.Fatalf("not stored: %+v", d)
				}
				return
			}
			if d.ok || d.reason != tc.reason || !d.responseDriven {
				t.Fatalf("got %+v, want reason %q, response-driven", d, tc.reason)
			}
		})
	}
}

// FR-STO-10, T-21: a Cache-Groups field that is not an RFC 9651 List of
// Strings, or that exceeds Limits.MaxGroups or Limits.MaxGroupBytes, makes
// the response unstorable; a purge could otherwise miss it. FR-PRG-6: each
// distinct member becomes one group tag scoped to the entry's origin.
func TestCacheGroupsStorability(t *testing.T) {
	// names returns n distinct names of size bytes, in byte order.
	names := func(n, size int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = (string(rune('0'+i/10)) + string(rune('0'+i%10)) + strings.Repeat("x", size))[:size]
		}
		return out
	}
	list := func(n, size int) string { return `"` + strings.Join(names(n, size), `", "`) + `"` }
	for _, tc := range []struct {
		name   string
		lines  []string
		ignore bool
		groups []string
		refuse bool
	}{
		{name: "no field"},
		{name: "empty field", lines: []string{""}},
		{name: "two lines, parameters dropped", lines: []string{`"a";x=1, "b c"`, `""`}, groups: []string{"", "a", "b c"}},
		{name: "a repeated member gives one tag", lines: []string{`"b", "a", "b"`, `"a"`}, groups: []string{"a", "b"}},
		{name: "32 members of 128 bytes", lines: []string{list(32, 128)}, groups: names(32, 128)},
		{name: "33 members", lines: []string{list(33, 1)}, refuse: true},
		{name: "129-byte member", lines: []string{list(1, 129)}, refuse: true},
		{name: "token member", lines: []string{`"a", b`}, refuse: true},
		{name: "unterminated string", lines: []string{`"a`}, refuse: true},
		// CacheGroups.Ignore switches off Cache-Group-Invalidation only (FR-INV-2).
		{name: "Ignore still refuses a malformed field", lines: []string{`"a", b`}, ignore: true, refuse: true},
		{name: "Ignore keeps the group tags", lines: []string{`"a"`}, ignore: true, groups: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := storableConfig(t, func(c *Config) { c.CacheGroups.Ignore = tc.ignore })
			c := classifiedGET("/", false)
			resp := originResp(200, "Cache-Control", "max-age=60")
			if tc.lines != nil {
				resp.Header["Cache-Groups"] = tc.lines
			}
			d := storability(cfg, c, resp, nil, testRespTime)
			if tc.refuse {
				if d.ok || d.reason != "groups" || !d.responseDriven {
					t.Fatalf("got %+v, want reason groups, response-driven", d)
				}
				return
			}
			if !d.ok {
				t.Fatalf("not stored: %q", d.reason)
			}
			// 05 E-12, T-29: storeGuard.newestEpoch splits Entry.Tags after
			// the second tag, so this order is load-bearing. D-R10: the path
			// tag is shared by many entries and sits after the split.
			want := []store.Tag{store.TagGlobal(), c.URITag(), c.PathTag()}
			for _, g := range tc.groups {
				want = append(want, keys.TagGroup(c.Origin, g))
			}
			e := buildEntry(cfg, c, resp, nil, testRespTime.Add(-time.Second), testRespTime, d)
			if !slices.Equal(e.Tags, want) {
				t.Fatalf("entry has %d tags, want %d: global, URI, path and one per group", len(e.Tags), len(want))
			}
		})
	}
}

// FR-STO-9, RFC 9111 §3.3: a body that ends before, or runs past, the length
// the origin declared is not the complete response. A custom Origin can
// deliver one with a clean EOF; it is an origin error (the client gets a 502,
// possibly from the short negative entry, FR-NEG-1), never stored, never
// served as the 200 it claimed to be.
func TestDeclaredLengthMismatchNotStored(t *testing.T) {
	for _, tc := range []struct {
		name, cl, body string
	}{
		{"body shorter than declared", "100", "short"},
		{"body longer than declared", "2", "longer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := OriginFunc(func(context.Context, *Request) (*Response, error) {
					return &Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Length": {tc.cl}, "Cache-Control": {"max-age=60"}},
						Body:   io.NopCloser(strings.NewReader(tc.body))}, nil
				})
				e, err := New(Config{})
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close(context.Background())
				for i := range 3 {
					resp, err := e.Serve(t.Context(), &Request{Method: http.MethodGet, Scheme: "http", Host: "example.com", Path: "/cl", Header: http.Header{}}, o)
					switch {
					case err != nil && errors.Is(err, ErrOrigin):
					case err != nil:
						t.Fatalf("request %d: err = %v, want ErrOrigin", i, err)
					default:
						resp.Body.Close()
						if resp.StatusCode != http.StatusBadGateway || resp.Cache.Stored {
							t.Fatalf("request %d: %d %+v, want an origin error", i, resp.StatusCode, resp.Cache)
						}
					}
				}
			})
		})
	}
}
