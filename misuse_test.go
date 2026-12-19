package weir_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/internal/testorigin"
)

// panicObserver panics on one event kind.
type panicObserver struct{ kind weir.EventKind }

func (p panicObserver) Observe(ev weir.Event) {
	if ev.Kind == p.kind {
		panic("observer bug")
	}
}

// D-R9, NFR-2: an Observer panic drops the event, is logged once and never
// turns into an origin error. Before, a panic on EvFetchEnd ran inside the
// flight's recover and answered 502 with "origin panic".
func TestObserverPanicIsNotAnOriginError(t *testing.T) {
	for _, kind := range []weir.EventKind{weir.EvFetchStart, weir.EvFetchEnd, weir.EvRequest} {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := testorigin.New()
				o.Default(testorigin.Behavior{Status: 200, Header: http.Header{"Cache-Control": {"max-age=60"}}, Body: []byte("ok")})
				var logs bytes.Buffer
				e := newEngine(t, weir.Config{Observer: panicObserver{kind}, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
				defer closeEngine(t, e)
				for i := range 3 {
					resp, err := e.Serve(t.Context(), getReq("/p"), o)
					if err != nil {
						t.Fatalf("request %d: %v", i, err)
					}
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK || string(body) != "ok" {
						t.Fatalf("request %d: %d %q", i, resp.StatusCode, body)
					}
				}
				if got := o.Calls("/p"); got != 1 {
					t.Errorf("origin calls = %d, want 1 (stored despite the panic)", got)
				}
				if n := strings.Count(logs.String(), "Observer panicked"); n != 1 {
					t.Errorf("logged %d times, want once:\n%s", n, logs.String())
				}
			})
		})
	}
}

// Review API-9: ModeNormal needs no ttl, the mode can be read back, and a
// closed engine refuses a change.
func TestSetModeNormalAndMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEngine(t, weir.Config{})
		if m, until := e.Mode(); m != weir.ModeNormal || !until.IsZero() {
			t.Fatalf("Mode() = %v, %v, want normal", m, until)
		}
		if err := e.SetMode(weir.ModeBypass, time.Minute); err != nil {
			t.Fatal(err)
		}
		if m, until := e.Mode(); m != weir.ModeBypass || !until.Equal(time.Now().Add(time.Minute)) {
			t.Fatalf("Mode() = %v, %v, want bypass for a minute", m, until)
		}
		if err := e.SetMode(weir.ModeNormal, 0); err != nil {
			t.Fatalf("SetMode(ModeNormal, 0) = %v", err)
		}
		if m, _ := e.Mode(); m != weir.ModeNormal {
			t.Fatalf("Mode() = %v after reset", m)
		}
		if err := e.SetMode(weir.ModeBypass, 0); !errors.Is(err, weir.ErrInvalidConfig) {
			t.Fatalf("SetMode(ModeBypass, 0) = %v, want ErrInvalidConfig", err)
		}
		closeEngine(t, e)
		if err := e.SetMode(weir.ModeBypass, time.Minute); !errors.Is(err, weir.ErrClosed) {
			t.Fatalf("SetMode after Close = %v, want ErrClosed", err)
		}
	})
}

// Review API-11: caller bugs are request errors on the caller's goroutine,
// never a panic in an engine goroutine or an origin failure.
func TestNilArgumentsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := testorigin.New()
		o.Default(testorigin.Behavior{Status: 200})
		e := newEngine(t, weir.Config{})
		defer closeEngine(t, e)
		var nilCtx context.Context
		for name, call := range map[string]func() error{
			"Serve nil ctx":     func() error { _, err := e.Serve(nilCtx, getReq("/a"), o); return err },
			"Serve nil origin":  func() error { _, err := e.Serve(t.Context(), getReq("/a"), nil); return err },
			"Warm nil ctx":      func() error { _, err := e.Warm(nilCtx, slices.Values([]*weir.Request{getReq("/a")}), o); return err },
			"Warm nil requests": func() error { _, err := e.Warm(t.Context(), nil, o); return err },
			"Warm nil origin": func() error {
				_, err := e.Warm(t.Context(), slices.Values([]*weir.Request{getReq("/a")}), nil)
				return err
			},
			"empty Purge": func() error { return e.Purge(t.Context(), weir.Purge{}) },
		} {
			if err := call(); !errors.Is(err, weir.ErrInvalidRequest) {
				t.Errorf("%s = %v, want ErrInvalidRequest", name, err)
			}
		}
		if n := o.TotalCalls(); n != 0 {
			t.Errorf("origin calls = %d, want 0", n)
		}
	})
}
