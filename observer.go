package weir

import (
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// Observer receives engine events (04 §9). Observe is called synchronously on
// the request path, so implementations must be fast, must not block, must not
// panic and must be safe for concurrent use. The engine recovers an Observer
// panic: the event is dropped, the first panic is logged at error level
// through Config.Logger, and the request, the flight and the breaker carry on
// as if the event had been delivered. A panic is never reported as an origin
// failure.
type Observer interface{ Observe(Event) }

// guardedObserver recovers a panic in the caller's Observer (D-R9). Before,
// a panic on EvFetchEnd ran inside the flight's recover and became an origin
// error: a 502, a breaker failure and a negative entry caused by the caller's
// metrics code.
type guardedObserver struct {
	obs    Observer
	log    *slog.Logger
	logged atomic.Bool
}

func (g *guardedObserver) Observe(ev Event) {
	defer func() {
		if r := recover(); r != nil && g.logged.CompareAndSwap(false, true) {
			g.log.Error("weir: Observer panicked; event dropped (logged once)", "kind", ev.Kind.String(), "panic", fmt.Sprint(r))
		}
	}()
	g.obs.Observe(ev)
}

// Event is one engine event. Reason uses a fixed vocabulary per Kind and
// never contains request data.
type Event struct {
	Kind      EventKind
	Time      time.Time
	Partition string        // truncated to 256 bytes; empty for engine-wide events; never a metric label
	Duration  time.Duration // fetch, wait, or open duration where relevant
	Status    int
	Reason    string    // fixed vocabulary per kind, safe as a metric label
	Info      CacheInfo // for EvRequest
	// Set only on EvExposure. Experiment and Variant are operator
	// configuration. Visitor is a 16-character hex prefix of SHA-256 of the
	// visitor id.
	Experiment string // experiment name, from configuration
	Variant    string // variant name, from configuration
	Visitor    string // 16 hex characters; unbounded, never a metric label
}

// EventKind identifies an event. Its String form is safe as a metric label.
type EventKind uint8

// EventKind values (04 §9.2).
const (
	EvRequest         EventKind = iota + 1 // every Serve return
	EvFetchStart                           // before every Origin.Fetch
	EvFetchEnd                             // after every Origin.Fetch
	EvCoalesceJoin                         // a request joined an existing flight
	EvCoalesceTimeout                      // a wait on a flight expired and the request stopped waiting
	EvShed                                 // the limiter refused
	EvStaleServed                          // a stale response was served
	EvRefreshDropped                       // a background refresh was not started
	EvBreakerState                         // breaker transition
	EvStoreError                           // the store guard saw store.ErrUnavailable
	EvStoreBreaker                         // the store guard opened or closed
	EvKeyRejected                          // request validation failed
	EvNotStored                            // storability failed
	EvVaryOverflow                         // the variant cap was reached
	EvNegativeServed                       // a negative entry was used
	EvPurge                                // Purge or invalidation wrote epochs
	EvMissRateAnomaly                      // a window closed with an anomalous partition
	EvEvict                                // the memory store evicted
	EvMode                                 // the incident mode changed (FR-MODE-1)
	EvExposure                             // a visitor was first seen in an experiment variant (docs/10 E1)
	evCount
)

var eventKindNames = [evCount]string{
	EvRequest:         "request",
	EvFetchStart:      "fetch-start",
	EvFetchEnd:        "fetch-end",
	EvCoalesceJoin:    "coalesce-join",
	EvCoalesceTimeout: "coalesce-timeout",
	EvShed:            "shed",
	EvStaleServed:     "stale-served",
	EvRefreshDropped:  "refresh-dropped",
	EvBreakerState:    "breaker-state",
	EvStoreError:      "store-error",
	EvStoreBreaker:    "store-breaker",
	EvKeyRejected:     "key-rejected",
	EvNotStored:       "not-stored",
	EvVaryOverflow:    "vary-overflow",
	EvNegativeServed:  "negative-served",
	EvPurge:           "purge",
	EvMissRateAnomaly: "miss-rate-anomaly",
	EvEvict:           "evict",
	EvMode:            "mode",
	EvExposure:        "exposure",
}

// String returns the kind's label name, or "unknown".
func (k EventKind) String() string {
	if k == 0 || k >= evCount {
		return "unknown"
	}
	return eventKindNames[k]
}

// maxPartitionBytes caps Event.Partition, the one field built from request
// input, so an observer that retains events holds bounded data (04 §9.1).
const maxPartitionBytes = 256

// emit delivers ev to obs; a nil obs discards it.
func emit(obs Observer, ev Event) {
	if obs == nil {
		return
	}
	if len(ev.Partition) > maxPartitionBytes {
		ev.Partition = strings.Clone(ev.Partition[:maxPartitionBytes]) // drop the long backing array
	}
	obs.Observe(ev)
}
