package weirhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/AshwinSathian/weir"
	"github.com/AshwinSathian/weir/store"
)

// Admin API bounds (NFR-3). The same as the Caddy adapter's (08 §7).
const (
	maxAdminBody   = 1 << 20
	maxPurgeURLs   = 1000
	maxPurgeGroups = 100
	// normalModeTTL satisfies SetMode's ttl check when switching back to
	// normal, which has no expiry.
	normalModeTTL = time.Minute
)

// AdminHandler returns the operator API of one engine, with the same JSON
// shapes as the Caddy adapter's admin routes (08 §7):
//
//	POST /purge  {"mode":"soft|hard","all":bool,"urls":[...],"origin":"...","groups":[...],"eager":bool}
//	GET  /stats  {"inflight":n,"queued":n,"breaker_state":"closed|half-open|open","store_bytes":n}
//	PUT  /mode   {"mode":"normal|stale-on-error|bypass","ttl":"10m"}
//
// Mount it with http.StripPrefix under a path of your choice, and only on
// a listener clients cannot reach (loopback, a private network, or behind
// your own authentication): it has no authentication, and a purge of
// everything sends every following request to the origin (T-26). Requests
// that carry Origin, or Sec-Fetch-Site other than "none", are refused so a
// browser page cannot drive it, and a body must be application/json.
func AdminHandler(e *weir.Engine) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /purge", func(w http.ResponseWriter, r *http.Request) { adminPurge(w, r, e) })
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) { adminStats(w, e) })
	mux.HandleFunc("PUT /mode", func(w http.ResponseWriter, r *http.Request) { adminMode(w, r, e) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// T-26: a browser sends Origin on cross-origin POST and PUT and
		// Sec-Fetch-Site on every request; curl and scripts send neither.
		if r.Header.Get("Origin") != "" || (r.Header.Get("Sec-Fetch-Site") != "" && r.Header.Get("Sec-Fetch-Site") != "none") {
			adminError(w, http.StatusForbidden, "requests from browser pages are refused")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type adminPurgeBody struct {
	Mode   string   `json:"mode,omitempty"`
	All    bool     `json:"all,omitempty"`
	URLs   []string `json:"urls,omitempty"`
	Origin string   `json:"origin,omitempty"`
	Groups []string `json:"groups,omitempty"`
	Eager  bool     `json:"eager,omitempty"`
}

func adminPurge(w http.ResponseWriter, r *http.Request, e *weir.Engine) {
	var b adminPurgeBody
	if !decodeAdmin(w, r, &b) {
		return
	}
	if len(b.URLs) > maxPurgeURLs || len(b.Groups) > maxPurgeGroups {
		adminError(w, http.StatusBadRequest, "a purge takes at most 1000 urls and 100 groups")
		return
	}
	if !b.All && len(b.URLs) == 0 && len(b.Groups) == 0 {
		adminError(w, http.StatusBadRequest, "name what to purge: all, urls or groups")
		return
	}
	p := weir.Purge{All: b.All, URLs: b.URLs, Origin: b.Origin, Groups: b.Groups, Eager: b.Eager}
	switch b.Mode {
	case "", "soft":
		p.Mode = weir.PurgeSoft
	case "hard":
		p.Mode = weir.PurgeHard
	default:
		adminError(w, http.StatusBadRequest, "mode must be soft or hard")
		return
	}
	reply := map[string]string{"status": "accepted"}
	switch err := e.Purge(r.Context(), p); {
	case err == nil:
	case errors.Is(err, weir.ErrEagerUnsupported):
		reply["warning"] = "the store cannot delete records; the epochs are written and the entries are unreachable"
	default:
		adminError(w, adminStatus(err), err.Error())
		return
	}
	writeAdmin(w, http.StatusAccepted, reply)
}

var breakerNames = [...]string{weir.BreakerClosed: "closed", weir.BreakerHalfOpen: "half-open", weir.BreakerOpen: "open"}

func adminStats(w http.ResponseWriter, e *weir.Engine) {
	s := e.Stats()
	bs := "unknown"
	if int(s.BreakerState) < len(breakerNames) {
		bs = breakerNames[s.BreakerState]
	}
	writeAdmin(w, http.StatusOK, struct {
		Inflight     int    `json:"inflight"`
		Queued       int    `json:"queued"`
		BreakerState string `json:"breaker_state"`
		StoreBytes   int64  `json:"store_bytes"`
	}{s.Inflight, s.Queued, bs, s.StoreBytes})
}

var adminModes = map[string]weir.Mode{"normal": weir.ModeNormal, "stale-on-error": weir.ModeStaleOnError, "bypass": weir.ModeBypass}

func adminMode(w http.ResponseWriter, r *http.Request, e *weir.Engine) {
	var b struct {
		Mode string `json:"mode"`
		TTL  string `json:"ttl,omitempty"`
	}
	if !decodeAdmin(w, r, &b) {
		return
	}
	m, ok := adminModes[b.Mode]
	if !ok {
		adminError(w, http.StatusBadRequest, "mode must be normal, stale-on-error or bypass")
		return
	}
	ttl := normalModeTTL
	if m != weir.ModeNormal {
		var err error
		if ttl, err = time.ParseDuration(b.TTL); err != nil {
			adminError(w, http.StatusBadRequest, "ttl: a duration such as 10m is required")
			return
		}
	}
	if err := e.SetMode(m, ttl); err != nil {
		adminError(w, adminStatus(err), err.Error())
		return
	}
	reply := map[string]string{"mode": b.Mode}
	if m != weir.ModeNormal {
		reply["ttl"] = ttl.String()
	}
	writeAdmin(w, http.StatusOK, reply)
}

// decodeAdmin reads one JSON object of at most maxAdminBody bytes, refusing
// other content types, unknown fields and trailing data. It writes the error
// response itself and reports whether dst was filled.
func decodeAdmin(w http.ResponseWriter, r *http.Request, dst any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		adminError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		if _, terr := dec.Token(); !errors.Is(terr, io.EOF) {
			err = errors.New("trailing data after the JSON object")
		}
	}
	if err == nil {
		return true
	}
	if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
		adminError(w, http.StatusRequestEntityTooLarge, "request body over 1 MiB")
	} else {
		adminError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
	}
	return false
}

// adminStatus maps an engine error to a status. The API is operator-only,
// so store failure details stay in the message.
func adminStatus(err error) int {
	switch {
	case errors.Is(err, weir.ErrInvalidRequest), errors.Is(err, weir.ErrInvalidConfig):
		return http.StatusBadRequest
	case errors.Is(err, weir.ErrClosed), errors.Is(err, store.ErrUnavailable),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func adminError(w http.ResponseWriter, status int, msg string) {
	writeAdmin(w, status, map[string]string{"error": msg})
}

func writeAdmin(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client is gone; nothing left to tell it
}
