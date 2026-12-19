package weir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AshwinSathian/weir/internal/breaker"
	"github.com/AshwinSathian/weir/internal/httpcc"
	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/internal/limiter"
	"github.com/AshwinSathian/weir/store"
)

var (
	// Causes inside an OriginError, which adds "weir: origin error: ".
	errNilResponse = errors.New("origin returned no response and no error")
	errBadStatus   = errors.New("origin returned an informational or invalid status")
)

// fetchResult is what fetch produced: a response the caller owns, or an
// error. A buffered fetch also returns the body it read.
type fetchResult struct {
	resp   *Response
	recv   http.Header // resp.Header as received, when it had Connection; storability reads it (FR-FWD-7, T-8)
	body   []byte      // buffered fetches: the whole body; nil when over
	notMod bool        // resp is a 304 validating the prior entry (FR-SRV-3)
	over   bool        // buffered fetches: the body exceeded MaxObjectBytes and resp.Body streams it all
	stream bool        // an event-stream response; resp.Body streams it, never stored (FR-STR-1)
	// unbuffered: a fetch-and-store that ran behind an over-size marker, so
	// resp.Body streams the response and nothing is stored (FR-STO-12).
	unbuffered bool
	// refused: the headers alone refused storage (fetchOpts.streamRefused),
	// so resp.Body streams the response and nothing is stored.
	refused  *storeDecision
	reqTime  time.Time
	respTime time.Time // when the buffered body ended, or the headers arrived
	err      error
	// bgDropped: a background fetch found no limiter slot, or a warm
	// fetch's caller left. Foreground requests that joined its flight fetch
	// again rather than fail (04 §6.8).
	bgDropped bool
}

// fetchOpts are the per-call choices of fetch.
type fetchOpts struct {
	buffered bool // read the body up to MaxObjectBytes before returning
	// patient: wait for a half-open breaker's probe instead of failing
	// behind it (FR-CB-4). False when the caller has a stale response to
	// serve.
	patient bool
	// streamRefused: behind a hit-for-miss marker, stream a response whose
	// headers already refuse storage instead of reading it whole (PERF-2).
	streamRefused bool
}

// fetch is the only caller of Origin.Fetch (P3, 04 §6.7). It forwards
// c.Forwarded holding a limiter slot of class for c's partition, from before
// the request is sent until it returns: after the buffered body, or at the
// headers of a stream (FR-LIM-1, T-18). Requests with a body take the slot
// from the upload pool (FR-LIM-7, T-39). The breaker admits the fetch before
// the limiter and counts its outcome at the headers, or after a buffered
// body (FR-CB-1, FR-CB-5). A
// streamed fetch returns resp.Body for the caller to read; a buffered one
// reads up to MaxObjectBytes and, when the body is larger, returns a stream
// of the whole body instead of storing it. The origin timeout starts once
// the slot is held and bounds the headers and a buffered body (FR-TMO-1,
// T-41). A stream has no total deadline; a read that makes no progress for
// StreamIdle fails it (FR-TMO-2).
//
// A non-nil prior, which must have validators, makes the fetch conditional
// (FR-SRV-3). A 304 whose entity-tag does not weakly match prior's is discarded and
// the request repeated without conditionals under the same timeout and
// limiter slot. A 304 to that retry is an origin misbehaving; it passes
// through unstored like any other 304.
//
// A non-nil held is a slot the caller already acquired from limFor(c);
// fetch releases it like its own.
func (e *Engine) fetch(ctx context.Context, c *keys.Classified, origin Origin, class limiter.Class, fo fetchOpts, prior *store.Entry, held *limiter.Permit) fetchResult {
	buffered := fo.buffered
	if held != nil {
		// CON-15: a panic before the slot is in use (an Observer called by
		// a breaker transition) must not leak it. Release is idempotent.
		defer held.Release()
	}
	probe, err := e.breakerAdmit(ctx, c, class, fo.patient && held == nil)
	if err != nil {
		if !errors.Is(err, breaker.ErrCircuitOpen) {
			return fetchResult{err: err} // the caller left while waiting
		}
		return e.circuitOpen(c, class)
	}
	// NFR-2, FR-CB-4: whatever ends this call (a panic in an Observer, a
	// Goexit in the origin) must free a half-open probe slot; a leaked one
	// shuts the breaker for MaxOpenFor against a healthy origin.
	settled := false
	cancelProbe := func() {
		if !settled {
			settled = true
			e.cb.Cancel(probe)
		}
	}
	defer cancelProbe()
	permit := held
	if permit == nil {
		if class == limiter.Foreground {
			// FR-LIM-3: any client's fetch may use slots the other
			// partitions leave idle.
			permit, err = e.limFor(c).AcquireOver(ctx, c.PartitionH, c.HostH)
		} else {
			permit, err = e.limFor(c).Acquire(ctx, class, c.PartitionH, c.HostH)
		}
		if err != nil {
			return e.shed(c, class, err)
		}
	}
	defer permit.Release()
	if err := ctx.Err(); err != nil { // granted as the caller left (04 §8.2): send nothing
		return fetchResult{err: err}
	}
	req := (*Request)(&c.Forwarded)
	// A timer, not WithTimeout, so a stream can drop the deadline at its
	// headers and keep the context (04 §14).
	tctx, cancelCause := context.WithCancelCause(ctx)
	// FR-CB-1, T-39: the origin reads a request body from the client, so a
	// fetch that fails while that read is stuck or broken says nothing about
	// the origin. upload is nil for a fetch without a body.
	var upload *uploadBody
	if c.HasBody && req.Body != nil {
		upload = &uploadBody{ReadCloser: req.Body, ctx: tctx}
		r := *req // c.Forwarded is not modified
		r.Body = upload
		req = &r
	}
	deadline := time.AfterFunc(e.timeoutFor(class), func() {
		upload.sample() // before the cancel, which ends the blocked Read
		cancelCause(ErrOriginTimeout)
	})
	cancel := func() { deadline.Stop(); cancelCause(nil) }
	fwd := req
	if prior != nil {
		fwd = withValidators(req, prior)
	}
	// FR-OBS-1: an event on each side of every origin call. EvFetchEnd is the
	// headers arriving, or the error; its Status is 0 for an error.
	// ponytail: with no Observer the end event still costs one clock read
	// per fetch; guard it if a profile ever shows it next to an origin call.
	reason := fetchReason(class, c.Class == keys.ClassPass)
	var reqTime time.Time
	send := func(r *Request) (resp *Response, err error) {
		reqTime = time.Now()
		emit(e.cfg.Observer, Event{Kind: EvFetchStart, Time: reqTime, Partition: c.Partition, Reason: reason})
		// Deferred: an origin that calls runtime.Goexit still ends its
		// fetch, so starts and ends pair up for an exporter.
		defer func() {
			end := Event{Kind: EvFetchEnd, Time: time.Now(), Partition: c.Partition, Reason: reason}
			end.Duration = end.Time.Sub(reqTime)
			if err == nil && resp != nil {
				end.Status = resp.StatusCode
			}
			emit(e.cfg.Observer, end)
		}()
		return safeFetch(tctx, origin, r)
	}
	resp, err := send(fwd)
	if err == nil && prior != nil && resp.StatusCode == http.StatusNotModified && etagMismatch(resp.Header, prior.ETag) {
		closeBody(resp)
		prior = nil
		resp, err = send(req)
	}
	// The outcome is counted at the headers, or after a buffered body. A
	// fetch whose caller left says nothing about the origin.
	record := func(o breaker.Outcome) {
		if o == breaker.Failure && ctx.Err() != nil {
			cancelProbe()
		} else {
			settled = true
			e.cb.RecordFor(probe, c.PartitionH, o)
			if !c.HasBody { // the upload pool has its own, fixed limit
				// FR-LIM-8: the same verdict tells an adaptive limit
				// whether the origin took this level of concurrency.
				e.lim.Report(o != breaker.Failure, time.Since(reqTime))
			}
		}
	}
	if err != nil {
		if berr := upload.blame(); berr != nil && ctx.Err() == nil {
			cancelProbe() // not an outcome of the origin
			cancel()
			return fetchResult{err: berr}
		}
		record(breaker.Failure)
		cancel()
		return fetchResult{err: timeoutOrOrigin(ctx, tctx, err)}
	}
	resp.Cache = CacheInfo{} // ignored on origin responses (01 §4); Serve sets it
	// Serve adds Cache-Status; an Origin may reuse its header map (INV-4).
	// Value slices stay shared, and only full slice expressions append to them.
	resp.Header = maps.Clone(resp.Header)
	res := fetchResult{resp: resp, reqTime: reqTime, notMod: prior != nil && resp.StatusCode == http.StatusNotModified}
	if len(resp.Header["Connection"]) > 0 {
		res.recv = maps.Clone(resp.Header)
	}
	// FR-FWD-7: strip once here, on the single origin path (P3), so no
	// adapter or stored entry sees the origin connection's fields.
	keys.DropHopByHop(resp.Header, resp.Header["Connection"])
	if buffered && fo.streamRefused && !res.notMod && !serverError(resp.StatusCode) {
		// FR-STO-12, PERF-2: the body can only add a size refusal, so when
		// the headers already refuse storage reading it first gains nothing.
		// A 5xx stays buffered: it is an error condition (01 §7.2).
		if d := storability(&e.cfg, c, res.received(), nil, time.Now()); !d.ok {
			buffered, res.refused = false, &d
		}
	}
	if !buffered || res.notMod || isEventStream(res.received().Header, e.cfg.Storable.StreamTypes) {
		record(outcome(resp))
	}
	if res.notMod { // a 304 body means nothing; never read or stream it (04 §6.7)
		closeBody(resp)
		cancel()
		resp.Body = http.NoBody
		res.respTime = time.Now()
		stampDate(resp.Header, res.respTime)
		return res
	}
	if !buffered || isEventStream(res.received().Header, e.cfg.Storable.StreamTypes) {
		res.respTime = time.Now()
		stampDate(resp.Header, res.respTime)
		res.stream = buffered
		res.unbuffered = !buffered && res.refused == nil
		if resp.Body == http.NoBody {
			cancel() // nothing left to bound; keeps NoBody visible to adapters
		} else {
			deadline.Stop()
			resp.Body = newIdleBody(tctx, resp.Body, cancelCause, e.cfg.Timeouts.StreamIdle)
		}
		return res
	}
	limit := e.cfg.Storable.MaxObjectBytes
	if declaredLength(resp.Header) > limit {
		// The length already says it cannot be stored: stream it without
		// holding MaxObjectBytes of it in memory first (T-18).
		record(outcome(resp))
		res.respTime = time.Now()
		stampDate(resp.Header, res.respTime)
		deadline.Stop()
		resp.Body = newIdleBody(tctx, resp.Body, cancelCause, e.cfg.Timeouts.StreamIdle)
		res.over = true
		return res
	}
	body, rerr := readBounded(resp.Body, limit+1)
	res.respTime = time.Now()
	stampDate(resp.Header, res.respTime)
	if rerr != nil { // a truncated body is never stored or served
		if ctx.Err() == nil { // a caller that left cut the body itself
			emit(e.cfg.Observer, Event{Kind: EvNotStored, Time: res.respTime, Partition: c.Partition, Reason: "incomplete"})
		}
		record(breaker.Failure)
		closeBody(resp)
		cancel()
		return fetchResult{err: timeoutOrOrigin(ctx, tctx, rerr)}
	}
	if dl := declaredLength(resp.Header); dl >= 0 && dl != int64(len(body)) && int64(len(body)) <= limit && hasBody(resp.StatusCode) {
		// FR-STO-9, RFC 9111 §3.3: the body ended before (or ran past) the
		// length the origin declared, so it is not the complete response.
		// TransportOrigin and HandlerOrigin already refuse this; a custom
		// Origin can deliver it with a clean EOF.
		if ctx.Err() == nil {
			emit(e.cfg.Observer, Event{Kind: EvNotStored, Time: res.respTime, Partition: c.Partition, Reason: "incomplete"})
		}
		record(breaker.Failure)
		closeBody(resp)
		cancel()
		return fetchResult{err: &OriginError{Err: io.ErrUnexpectedEOF}}
	}
	record(outcome(resp))
	if int64(len(body)) > limit {
		rest := resp.Body
		deadline.Stop()
		resp.Body = newIdleBody(tctx, readCloser{io.MultiReader(bytes.NewReader(body), rest), rest}, cancelCause, e.cfg.Timeouts.StreamIdle)
		res.over = true
		return res
	}
	closeBody(resp)
	cancel()
	resp.Body = http.NoBody
	res.body = body
	return res
}

// declaredLength returns a response's Content-Length when it has exactly one
// line of digits, else -1: a length Weir cannot read decides nothing.
// hasBody reports whether a response with this status carries content whose
// length Content-Length gives. A 304 and a 204 do not (a 304 may still send
// the selected representation's length, RFC 9110 §8.6).
func hasBody(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}

func declaredLength(h http.Header) int64 {
	cl := h["Content-Length"]
	if len(cl) != 1 {
		return -1
	}
	n, ok := digits(cl[0])
	if !ok {
		return -1
	}
	return n
}

// fetchReason is the EvFetchStart and EvFetchEnd reason (04 §9.2).
func fetchReason(class limiter.Class, pass bool) string {
	switch {
	case class == limiter.Background:
		return "background"
	case class == limiter.Warm:
		return "warm"
	case pass:
		return "pass"
	}
	return "foreground"
}

// breakerAdmit asks the breaker for the fetch (FR-CB-4, FR-CB-5). Only
// foreground fetches probe. A patient foreground fetch refused because the
// half-open probe is in flight waits for its outcome, for at most
// Limiter.MaxQueueWait, and then asks again: a burst that arrives with the
// probe is served by the recovered origin instead of failing behind it. A
// caller with a stale response to serve, or holding a limiter slot, is not
// patient. At most a quarter of Limiter.MaxQueue requests wait at once (P5):
// a flight waits here on a context detached from its client, so without the
// cap a flood of distinct keys during a slow probe would park a flight each.
// One past the cap is refused at once, as every request was before v1.1.
func (e *Engine) breakerAdmit(ctx context.Context, c *keys.Classified, class limiter.Class, patient bool) (breaker.Probe, error) {
	if c.HasBody {
		// FR-CB-4, T-39: a client can stall its body, so the fetch is never
		// a verdict on the origin and must not hold a half-open probe.
		return e.cb.AllowPlain(c.PartitionH)
	}
	if class != limiter.Foreground || !patient {
		probe, err := e.cb.AllowFor(c.PartitionH)
		// Only a client's fetch may be the first probe of a half-open
		// period. Once one has succeeded the breaker is ramping up
		// (FR-CB-4), and a refresh may take one of the probes it admits:
		// refused for the whole ramp, every refresh owed after an outage
		// would be dropped just as the origin came back.
		if err == nil && class != limiter.Foreground && probe != (breaker.Probe{}) && !e.cb.Ramping() {
			e.cb.Cancel(probe)
			err = breaker.ErrCircuitOpen
		}
		return probe, err
	}
	var expired <-chan time.Time
	for {
		probe, ended, err := e.cb.AllowOrWait(c.PartitionH)
		if err == nil || ended == nil {
			return probe, err
		}
		if expired == nil {
			if e.cbWaiting.Add(1) > int64(max(1, e.cfg.Limiter.MaxQueue/4)) {
				e.cbWaiting.Add(-1)
				return breaker.Probe{}, breaker.ErrCircuitOpen
			}
			defer e.cbWaiting.Add(-1)
			t := time.NewTimer(e.cfg.Limiter.MaxQueueWait)
			defer t.Stop()
			expired = t.C
		}
		select {
		case <-ended:
		case <-expired:
			// Asked once more: the probe may have ended in this instant.
			probe, _, err := e.cb.AllowOrWait(c.PartitionH)
			return probe, err
		case <-ctx.Done():
			return breaker.Probe{}, ctx.Err()
		}
	}
}

// limFor returns the pool c's fetch takes its slot from: the upload pool
// for requests with a body (FR-LIM-7, T-39).
func (e *Engine) limFor(c *keys.Classified) *limiter.Limiter {
	if c.HasBody {
		return e.upl
	}
	return e.lim
}

// shed maps a limiter refusal to the fetch result (FR-LIM-5, 04 §8.2). A
// context error is the caller's own and passes through.
func (e *Engine) shed(c *keys.Classified, class limiter.Class, err error) fetchResult {
	if !errors.Is(err, limiter.ErrShed) {
		return fetchResult{err: err}
	}
	now := time.Now()
	reason := "background"
	switch {
	case errors.Is(err, limiter.ErrQueueFull):
		reason = "queue-full"
	case errors.Is(err, limiter.ErrQueueTimeout):
		reason = "queue-timeout"
	}
	emit(e.cfg.Observer, Event{Kind: EvShed, Time: now, Partition: c.Partition, Reason: reason})
	if class == limiter.Background {
		emit(e.cfg.Observer, Event{Kind: EvRefreshDropped, Time: now, Partition: c.Partition, Reason: "no-slot"})
	}
	// FR-LIM-5: the queue wait plus a whole number of seconds, up to half
	// the wait again, so the clients shed in one burst do not all come back
	// in the same second. Whole seconds, because Retry-After has no finer
	// unit: a fraction would round every draw up to the same value.
	after := e.cfg.Limiter.MaxQueueWait
	spread := after/2 + time.Second
	after += (time.Duration(float64(spread)*e.cfg.Rand()) / time.Second) * time.Second
	return fetchResult{err: &RetryError{Err: ErrShed, After: after}, bgDropped: class == limiter.Background}
}

// circuitOpen is the fetch result while the breaker refuses fetches
// (FR-CB-5): ErrCircuitOpen with the rest of the open period as the
// Retry-After hint (04 §1.3). A background refresh is dropped.
func (e *Engine) circuitOpen(c *keys.Classified, class limiter.Class) fetchResult {
	if class == limiter.Background {
		emit(e.cfg.Observer, Event{Kind: EvRefreshDropped, Time: time.Now(), Partition: c.Partition, Reason: "circuit-open"})
	}
	// Half-open has no end time; a second keeps refused clients from all
	// retrying at once against a recovering origin.
	after := max(e.cb.Remaining(), time.Second)
	return fetchResult{err: &RetryError{Err: ErrCircuitOpen, After: after}, bgDropped: class == limiter.Background}
}

// outcome classifies a response for the breaker (ADR-7): gateway statuses
// are failures, 500 is the breaker's call. Transport errors, timeouts and
// failed bodies are failures too; fetch records those itself.
func outcome(resp *Response) breaker.Outcome {
	switch {
	case resp.StatusCode == http.StatusInternalServerError:
		return breaker.Status500
	case serverError(resp.StatusCode):
		return breaker.Failure
	}
	return breaker.Success
}

// received returns resp with its header as the origin sent it. Engine
// decisions read it; the served and stored copies lose the hop-by-hop
// fields (FR-FWD-7).
func (r *fetchResult) received() *Response {
	if r.recv == nil {
		return r.resp
	}
	c := *r.resp
	c.Header = r.recv
	return &c
}

// isEventStream reports whether h names text/event-stream or a type in
// extra as its Content-Type (FR-STR-1). Parameters and case are ignored
// (RFC 9110 §8.3.1); extra is already lowercased (config.go canonicalize).
func isEventStream(h http.Header, extra []string) bool {
	ct := h.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	return ct == "text/event-stream" || slices.Contains(extra, ct)
}

// readCloser joins a reader with the closer of the body it reads.
type readCloser struct {
	io.Reader
	io.Closer
}

// Trailer forwards the trailers of the body being read (FR-FWD-8).
func (r readCloser) Trailer() http.Header { return trailerOf(r.Closer) }

// safeFetch calls origin.Fetch and turns misbehavior into errors: a panic,
// (nil, nil), and a status net/http would reject or treat as interim (NFR-2).
// A nil Header or Body on a valid response is filled in.
func safeFetch(ctx context.Context, origin Origin, req *Request) (resp *Response, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp, err = nil, fmt.Errorf("origin panic: %v", r)
		}
	}()
	resp, err = origin.Fetch(ctx, req)
	switch {
	case err != nil:
		closeBody(resp)
		return nil, err
	case resp == nil:
		return nil, errNilResponse
	case resp.StatusCode < 200 || resp.StatusCode > 999:
		closeBody(resp)
		return nil, errBadStatus
	}
	normalizeResponse(resp)
	return resp, nil
}

// readBounded reads up to n bytes. A body whose Read panics (an Origin bug)
// becomes an error here, so the caller closes it and the connection is not
// leaked; runFlight's recover alone could not reach the body (NFR-2). It
// covers the buffered read only; a body streamed to the client reads on the
// caller's goroutine.
func readBounded(r io.Reader, n int64) (b []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			b, err = nil, fmt.Errorf("origin body panic: %v", p)
		}
	}()
	b, err = io.ReadAll(io.LimitReader(r, n))
	// NFR-3: io.ReadAll grows its buffer and leaves up to half of it spare
	// (512 bytes for any body under 512). A stored body keeps its whole
	// array alive, so copy it to its exact size when the spare part is more
	// than an eighth.
	if cap(b)-len(b) > len(b)/8 {
		b = bytes.Clone(b)
	}
	return b, err
}

func closeBody(r *Response) {
	if r != nil && r.Body != nil {
		_ = r.Body.Close() // the response is discarded; its close error changes nothing
	}
}

// timeoutOrOrigin maps a fetch error from the contexts, never from err, so an
// origin cannot pose as a caller cancellation or timeout (04 §1.3). ctx is
// the request context; flights will map its end to ErrClosed.
func timeoutOrOrigin(ctx, tctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if errors.Is(context.Cause(tctx), ErrOriginTimeout) {
		return ErrOriginTimeout
	}
	return &OriginError{Err: err}
}

// uploadBody is a request body on its way to the origin. It records whether
// the client, not the origin, is why a fetch failed (FR-CB-1, T-39): a Read
// that returned an error while the fetch was still live, or a Read still
// blocked when the origin deadline fired. An origin that is slow to read the
// body, or slow to answer after it, leaves no Read blocked and is counted as
// an origin failure like any other.
type uploadBody struct {
	io.ReadCloser
	ctx     context.Context // the fetch context
	reading atomic.Bool     // a Read is in progress
	failed  atomic.Bool     // a Read failed while the fetch was live
	stalled atomic.Bool     // a Read was in progress when the deadline fired
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.reading.Store(true)
	n, err := b.ReadCloser.Read(p)
	b.reading.Store(false)
	// A Read that the fetch's own cancellation ended is not the client's.
	if err != nil && !errors.Is(err, io.EOF) && b.ctx.Err() == nil {
		b.failed.Store(true)
	}
	return n, err
}

// sample runs when the origin deadline fires, before the fetch is cancelled.
func (b *uploadBody) sample() {
	if b != nil && b.reading.Load() {
		b.stalled.Store(true)
	}
}

// blame returns the error for a fetch that failed because of the client's
// body, or nil when the body is not the reason.
func (b *uploadBody) blame() error {
	switch {
	case b == nil:
		return nil
	case b.stalled.Load():
		return ErrRequestBodyTimeout
	case b.failed.Load():
		return ErrRequestBody
	}
	return nil
}

// errStreamUnread is the cause set on a stream whose consumer read nothing
// for Timeouts.StreamIdle (FR-TMO-2, T-18).
var errStreamUnread = errors.New("weir: stream not read within Timeouts.StreamIdle")

// idleBody is a streamed origin body (FR-TMO-2). One timer of idle is always
// armed while the body is open. It is reset when a Read starts and when it
// returns, so it fires when the origin sends nothing for idle (the fetch ends
// with ErrOriginTimeout) and also when the consumer asks for nothing for idle
// (errStreamUnread): a reader that stopped reading must not hold the origin
// connection (T-18). Close cancels the context.
type idleBody struct {
	io.ReadCloser
	ctx     context.Context
	cancel  context.CancelCauseFunc
	idle    time.Duration
	timer   *time.Timer
	reading atomic.Bool // a Read is waiting on the origin
}

func newIdleBody(ctx context.Context, rc io.ReadCloser, cancel context.CancelCauseFunc, idle time.Duration) *idleBody {
	b := &idleBody{ReadCloser: rc, ctx: ctx, cancel: cancel, idle: idle}
	b.timer = time.AfterFunc(idle, func() {
		if b.reading.Load() {
			cancel(ErrOriginTimeout)
		} else {
			cancel(errStreamUnread)
		}
	})
	return b
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.reading.Store(true)
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(p)
	b.reading.Store(false)
	if err != nil {
		b.timer.Stop() // the stream is over; nothing is left to bound
		if !errors.Is(err, io.EOF) && b.ctx.Err() != nil {
			err = context.Cause(b.ctx) // the origin's own error cannot pose as the timeout (04 §1.3)
		}
		return n, err
	}
	b.timer.Reset(b.idle)
	return n, nil
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

// StreamIdle reports the idle bound of a live origin stream. weirhttp reads
// it through this method to give its writes the same bound (FR-TMO-2).
func (b *idleBody) StreamIdle() time.Duration { return b.idle }

// Trailer returns the trailers of the origin response, complete once Read has
// returned io.EOF (FR-FWD-8). Nil when the Origin's body reports none.
func (b *idleBody) Trailer() http.Header { return trailerOf(b.ReadCloser) }

// trailerOf asks an origin body, or a wrapper around one, for its trailers.
func trailerOf(v any) http.Header {
	if t, ok := v.(interface{ Trailer() http.Header }); ok {
		return t.Trailer()
	}
	return nil
}

// cancelOnClose runs cancel after the body closes.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Trailer forwards the wrapped stream's trailers (FR-FWD-8).
func (c *cancelOnClose) Trailer() http.Header { return trailerOf(c.ReadCloser) }

// StreamIdle forwards the wrapped stream's idle bound, 0 when it has none.
func (c *cancelOnClose) StreamIdle() time.Duration {
	if s, ok := c.ReadCloser.(interface{ StreamIdle() time.Duration }); ok {
		return s.StreamIdle()
	}
	return 0
}

// timeoutFor is the origin deadline of a fetch of class (FR-TMO-1):
// Timeouts.Origin when a request waits on it, else Timeouts.Background, so
// an operator can fail foreground fetches fast and still give refreshes
// and Warm a slow origin's full answer time.
func (e *Engine) timeoutFor(class limiter.Class) time.Duration {
	if class == limiter.Foreground {
		return e.cfg.Timeouts.Origin
	}
	return e.cfg.Timeouts.Background
}

// stampDate gives h a Date when it has no valid one, set to the time the
// response was received. Stored and forwarded copies then agree, and the
// predicate is the one buildEntry uses (FR-STO-13, RFC 9110 §6.6.1). h is
// the fetch's own clone, and the new value slice is not shared (P4).
func stampDate(h http.Header, respTime time.Time) {
	if _, ok := httpcc.ParseDate(h.Get("Date")); !ok {
		h["Date"] = []string{respTime.UTC().Format(http.TimeFormat)}
	}
}
