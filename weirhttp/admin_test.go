package weirhttp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/weirhttp"
)

// adminDo sends one request to AdminHandler and decodes the JSON reply.
func adminDo(t *testing.T, h http.Handler, method, path, ctype, body string, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	if w.Code == http.StatusMethodNotAllowed { // written by http.ServeMux, with an Allow header
		if w.Header().Get("Allow") == "" {
			t.Errorf("%s %s: 405 without Allow", method, path)
		}
		return w.Code, nil
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: reply is not JSON: %q", method, path, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("%s %s: Cache-Control %q, want no-store", method, path, cc)
	}
	return w.Code, out
}

// FR-PRG-1, FR-MODE-1, T-26: the operator API refuses browser pages, wrong
// content types and malformed bodies, and drives the engine otherwise.
func TestAdminHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, err := weir.New(weir.Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Close(context.Background()) }()
		h := weirhttp.AdminHandler(e)
		const js = "application/json"

		tests := []struct {
			name, method, path, ctype, body string
			hdr                             map[string]string
			want                            int
		}{
			{"soft purge of a URL is accepted", "POST", "/purge", js, `{"urls":["https://example.com/a"]}`, nil, 202},
			{"hard purge of everything is accepted", "POST", "/purge", "application/json; charset=utf-8", `{"mode":"hard","all":true}`, nil, 202},
			{"purge naming nothing is refused", "POST", "/purge", js, `{}`, nil, 400},
			{"unknown purge mode is refused", "POST", "/purge", js, `{"mode":"medium","all":true}`, nil, 400},
			{"relative purge URL is refused by the engine", "POST", "/purge", js, `{"urls":["/a"]}`, nil, 400},
			{"unknown field is refused", "POST", "/purge", js, `{"all":true,"everything":true}`, nil, 400},
			{"trailing data is refused", "POST", "/purge", js, `{"all":true}{}`, nil, 400},
			{"form body is refused (CSRF)", "POST", "/purge", "application/x-www-form-urlencoded", `all=true`, nil, 415},
			{"missing content type is refused", "POST", "/purge", "", `{"all":true}`, nil, 415},
			{"request with Origin is refused (CSRF)", "POST", "/purge", js, `{"all":true}`, map[string]string{"Origin": "https://evil.example"}, 403},
			{"cross-site fetch metadata is refused", "GET", "/stats", "", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
			{"typed-in browser navigation is allowed", "GET", "/stats", "", "", map[string]string{"Sec-Fetch-Site": "none"}, 200},
			{"oversize body is refused", "POST", "/purge", js, `{"urls":["` + strings.Repeat("a", 1<<20) + `"]}`, nil, 413},
			{"bypass mode with a ttl is set", "PUT", "/mode", js, `{"mode":"bypass","ttl":"10m"}`, nil, 200},
			{"mode without a ttl is refused", "PUT", "/mode", js, `{"mode":"bypass"}`, nil, 400},
			{"mode over 24h is refused by the engine", "PUT", "/mode", js, `{"mode":"bypass","ttl":"25h"}`, nil, 400},
			{"normal mode needs no ttl", "PUT", "/mode", js, `{"mode":"normal"}`, nil, 200},
			{"unknown mode is refused", "PUT", "/mode", js, `{"mode":"off","ttl":"1m"}`, nil, 400},
			{"wrong method is refused", "GET", "/purge", "", "", nil, 405},
		}
		// t.Run cannot be called inside a synctest bubble; the name goes in
		// the message instead.
		for _, tt := range tests {
			code, out := adminDo(t, h, tt.method, tt.path, tt.ctype, tt.body, tt.hdr)
			if code != tt.want {
				t.Errorf("%s: status %d, want %d (%v)", tt.name, code, tt.want, out)
			}
		}

		code, out := adminDo(t, h, "GET", "/stats", "", "", nil)
		if code != 200 || out["breaker_state"] != "closed" || out["inflight"] != float64(0) {
			t.Errorf("stats: %d %v", code, out)
		}

		if err := e.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if code, out := adminDo(t, h, "POST", "/purge", js, `{"all":true}`, nil); code != 503 {
			t.Errorf("purge after Close: %d %v, want 503", code, out)
		}
	})
}
