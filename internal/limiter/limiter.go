package limiter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Shed errors. ErrQueueFull and ErrQueueTimeout wrap ErrShed so the engine
// can test errors.Is(err, ErrShed) and still name the EvShed detail
// (04 §11). The engine maps all three to its own ErrShed.
var (
	// ErrShed means a background fetch found no slot outside the reserve.
	ErrShed = errors.New("weir: limiter shed")
	// ErrQueueFull means the queue already held MaxQueue waiters, or
	// queueCap waiters for the same partition.
	ErrQueueFull = fmt.Errorf("%w: queue full", ErrShed)
	// ErrQueueTimeout means a foreground waiter waited MaxWait.
	ErrQueueTimeout = fmt.Errorf("%w: queue timeout", ErrShed)
)

// Class says how an Acquire may wait (FR-LIM-2, FR-LIM-4, FR-WRM-*).
type Class uint8

const (
	// Foreground fetches use every slot and queue for at most MaxWait.
	Foreground Class = iota
	// Background fetches stay out of the reserve and never queue.
	Background
	// Warm fetches stay out of the reserve and queue until their context ends.
	Warm
	// Refresh fetches are the refreshes stale serving owes (FR-STL-1). They
	// stay out of the reserve and wait until their context ends, in a
	// backlog of their own that is granted only after every Foreground and
	// Warm waiter that can run (FR-LIM-4).
	Refresh
)

// Config holds the limiter's bounds. The engine fills defaults (04 §5).
type Config struct {
	Max int // slots in flight at once (FR-LIM-1)
	// Ceiling, above Max, makes the limit adaptive (FR-LIM-8): it starts at
	// Max, grows toward Ceiling while fetches wait for a slot and the origin
	// answers well, and falls back toward Max when it does not. At or below
	// Max the limit is Max.
	Ceiling      int
	MaxQueue     int // waiters at once (FR-LIM-2)
	PerPartition int // slots per partition (FR-LIM-3)
	// Headroom lets a fetch taken with AcquireOver run although its
	// partition is at PerPartition, while more than Reserve + Headroom slots
	// are free (FR-LIM-3). Zero makes PerPartition a strict cap for every
	// fetch.
	Headroom int
	PerHost  int           // slots per host; 0 disables (FR-FAIR-1)
	Reserve  int           // slots only Foreground may take (FR-LIM-4)
	MaxWait  time.Duration // Foreground queue wait (FR-LIM-2)
}

// Limiter bounds concurrent origin fetches globally and per partition,
// with a queue of per-partition FIFOs served round-robin, which skips
// partitions that are full (ADR-8), and a second one of the same bound for
// Refresh fetches. Its memory is O(Max + MaxQueue) whatever the number of
// partitions (FR-LIM-6).
type Limiter struct {
	mu       sync.Mutex
	cfg      Config
	inflight int
	// borrowed counts the slots held past a partition's cap (FR-LIM-3).
	// inflight includes them and byPart does not, so the fetches a caller
	// vouched for never use up the cap the partition's other fetches share.
	borrowed int
	byPart   map[uint64]int // only partitions with a slot under their cap; len <= Max
	byHost   map[uint64]int // only hosts with inflight > 0, and only when PerHost > 0; len <= Max
	queue    fq             // Foreground and Warm waiters, at most MaxQueue
	// The Refresh backlog, of the same bound and share per partition. Apart
	// from queue so that stale entries waiting for a refresh never take a
	// place a client is waiting in (FR-LIM-4).
	later fq

	// The newest miss-rate report (FR-MR-3): cap overrides per partition,
	// at most missrate's TopK of them, in force until thrUntil. thrEnd is
	// the end of the window the report closed; only a later one replaces it.
	throttled map[uint64]int
	thrEnd    time.Time
	thrUntil  time.Time

	// The adaptive limit (FR-LIM-8); all zero when Ceiling <= Max.
	cur        int           // the limit now, Max..Ceiling
	samples    int           // reports in this window
	timed      int           // those that were answered
	rttSum     time.Duration // the fetch times of those
	failed     bool          // one of them was an origin failure
	limited    bool          // a fetch found every slot taken in this window
	baseline   time.Duration // fetch time when not overloaded
	bad        int           // the last level that was too much
	badUntil   time.Time     // until when bad is remembered
	cool       int           // reports still to ignore after a cut
	lastReport time.Time
}

type waiter struct {
	part    uint64
	host    uint64
	class   Class
	over    bool          // taken with AcquireOver
	ready   chan struct{} // closed when granted
	granted bool
	borrow  bool // granted past the partition's cap
	gone    bool // left before a grant; dropped from its partition's FIFO lazily
}

// fq is one queue: a FIFO of waiters per partition, the partitions served
// round-robin (FR-LIM-3, T-11, CON-3). A freed slot goes to the next
// partition in turn that can use it, so a partition with one waiter is
// served within a round however many waiters a flooded partition holds, and
// a release passes partitions, not every waiter (PERF-7). Within a
// partition order is FIFO.
type fq struct {
	parts map[uint64]*pq // partitions on ring; len <= len(ring)
	ring  []*pq          // round-robin order; nil marks a removed entry
	holes int            // nil entries in ring
	next  int            // ring index the next walk starts at
	n     int            // waiters, <= MaxQueue
}

// pq is one partition's FIFO.
type pq struct {
	part uint64
	idx  int       // index in ring
	ws   []*waiter // FIFO; entries with gone set are skipped and dropped lazily
	live int       // waiters in ws without gone
}

func (q *fq) count(part uint64) int {
	if p := q.parts[part]; p != nil {
		return p.live
	}
	return 0
}

func (q *fq) push(w *waiter) {
	if q.parts == nil {
		q.parts = make(map[uint64]*pq)
	}
	p := q.parts[w.part]
	if p == nil {
		p = &pq{part: w.part, idx: len(q.ring)}
		q.parts[w.part] = p
		q.ring = append(q.ring, p)
	}
	p.ws = append(p.ws, w)
	p.live++
	q.n++
}

// remove takes out a waiter that left before a grant, in O(1) amortized: it
// is marked and dropped when it reaches the head or when the dead outnumber
// the live (P5: a partition's FIFO is at most twice its live waiters).
func (q *fq) remove(w *waiter) {
	p := q.parts[w.part]
	w.gone = true
	p.live--
	q.n--
	if dead := len(p.ws) - p.live; dead > p.live {
		kept := p.ws[:0]
		for _, x := range p.ws {
			if !x.gone {
				kept = append(kept, x)
			}
		}
		clear(p.ws[len(kept):])
		p.ws = kept
	}
	if p.live == 0 {
		q.drop(p)
	}
}

// drop takes partition p off the ring. Its entry becomes a hole; the ring is
// compacted, in order, once holes are the majority (P5: len(ring) is at most
// twice the partitions with waiters, plus one).
func (q *fq) drop(p *pq) {
	delete(q.parts, p.part)
	q.ring[p.idx] = nil
	q.holes++
	if q.holes*2 > len(q.ring) {
		kept, next := q.ring[:0], 0
		for i, x := range q.ring {
			if x == nil {
				continue
			}
			if i < q.next {
				next++
			}
			x.idx = len(kept)
			kept = append(kept, x)
		}
		clear(q.ring[len(kept):])
		q.ring, q.holes, q.next = kept, 0, next
	}
}

// Permit is one held slot. Release returns it.
type Permit struct {
	l        *Limiter
	part     uint64
	host     uint64
	borrow   bool // the slot is counted in borrowed, not byPart
	released bool // guarded by l.mu
}

// Counts returns the slots held and the waiters queued, for gauges.
func (l *Limiter) Counts() (inflight, queued int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight, l.queue.n
}

// New returns a limiter with the given bounds.
func New(cfg Config) *Limiter {
	l := &Limiter{cfg: cfg, byPart: make(map[uint64]int), byHost: make(map[uint64]int)}
	if cfg.Ceiling > cfg.Max {
		l.cur, l.lastReport = cfg.Max, time.Now()
	}
	return l
}

// limit is the global cap: Max, or the adaptive limit between Max and
// Ceiling (D13, FR-LIM-8).
func (l *Limiter) limit() int {
	if l.cur > 0 {
		return l.cur
	}
	return l.cfg.Max
}

const (
	adaptHold = 10 * time.Second // how long a level that failed is remembered
	adaptIdle = 10 * time.Second // with no fetch reported for this long, back to Max
)

// adaptStep is how far the limit moves up at a time: an eighth, so a level
// the origin cannot take is overshot by at most that much.
func adaptStep(n int) int { return max(1, n/8) }

// lowered is the limit a drop to want may take effect at now. Fetches
// admitted under the higher limit are still in flight, and a limit at or
// below their number would refuse every other partition until they end:
// the room FR-LIM-3 keeps for the others (the reserve and the headroom)
// must still be there after the drop, so the limit stops that far above
// what is in flight and comes down the rest of the way as they finish.
// Caller holds l.mu.
func (l *Limiter) lowered(want int) int {
	return min(l.limit(), max(want, l.inflight+l.cfg.Reserve+l.cfg.Headroom))
}

// Report tells an adaptive limiter how one fetch ended: whether the origin
// answered (ok is false for a timeout, a transport error or a 502, 503 or
// 504, the breaker's failures) and how long it took to answer. A limiter
// with no Ceiling ignores it.
//
// The limit is judged once per window of as many reports as the limit:
//   - a failure in the window, or a mean fetch time over twice the baseline
//     (the origin slows before it refuses), takes a quarter off, never below
//     Max, and the level is remembered for adaptHold: until then the limit
//     grows back only to one step below it. As many reports as that level
//     are then ignored: they are fetches that started under it;
//   - otherwise, if some fetch had to wait for a slot in the window, the
//     limit grows by a step, never past Ceiling. A limit nobody waited on
//     stays where it is.
func (l *Limiter) Report(ok bool, rtt time.Duration) {
	if l.cfg.Ceiling <= l.cfg.Max {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.lastReport = now
	if l.cool > 0 {
		// A fetch that started under the level just cut: its failure is
		// the same event, not a second one.
		l.cool--
		return
	}
	l.samples++
	if ok {
		// A refusal is fast. Counted in, it would make an overloaded origin
		// look quick, and every healthy window after it look slow.
		l.timed++
		l.rttSum += rtt
	} else {
		l.failed = true
	}
	if l.samples < l.limit() {
		return
	}
	slow := false
	if l.timed > 0 {
		mean := l.rttSum / time.Duration(l.timed)
		slow = l.baseline > 0 && mean > 2*l.baseline
		switch {
		case l.failed:
			// Not a window to learn the baseline from.
		case l.baseline == 0 || mean < l.baseline:
			l.baseline = mean
		default:
			// The origin's own latency drifts; follow it slowly. Slow
			// windows count too, or a lasting change (a deploy, a heavier
			// mix of pages) would read as overload for ever and pin the
			// limit at Max.
			l.baseline += (mean - l.baseline) / 64
		}
	}
	cur := l.limit()
	switch {
	case l.failed || slow:
		l.bad, l.badUntil = cur, now.Add(adaptHold)
		l.cur = l.lowered(max(l.cfg.Max, cur*3/4))
		l.cool = cur
	case l.limited:
		top := l.cfg.Ceiling
		if now.Before(l.badUntil) {
			top = min(top, l.bad-adaptStep(l.bad))
		}
		l.cur = max(cur, min(top, cur+adaptStep(cur)))
	}
	l.samples, l.timed, l.rttSum, l.failed, l.limited = 0, 0, 0, false, false
	if l.cur > cur {
		l.grant() // the cap rose: waiters it held back may run
	}
}

// settle returns an adaptive limit to Max after adaptIdle without a report:
// a burst after a quiet spell meets the budget the operator vouched for,
// not what the origin could take a while ago. Caller holds l.mu.
func (l *Limiter) settle() {
	if l.cur > l.cfg.Max && time.Since(l.lastReport) >= adaptIdle && l.lowered(l.cfg.Max) == l.cfg.Max {
		l.cur, l.baseline = l.cfg.Max, 0
		l.samples, l.timed, l.rttSum, l.failed, l.limited, l.cool = 0, 0, 0, false, false, 0
	}
}

// capFor is the cap for one partition: PerPartition, or a lower override
// from the miss-rate report in force (FR-MR-3). Caller holds l.mu.
//
// Whatever changes limit or capFor (an adaptive policy, a throttle ending)
// must run the grant walk when a cap rises, or queued waiters stay parked
// while the fast path in Acquire admits newcomers.
func (l *Limiter) capFor(part uint64) int {
	if c, ok := l.throttled[part]; ok {
		return min(c, l.cfg.PerPartition)
	}
	return l.cfg.PerPartition
}

// Throttle replaces the cap overrides with those of the miss-rate window
// that closed at end; they hold until until (FR-MR-3). It reports whether
// caps from this report are now in force. A cap below 1 would park its
// partition's waiters with no Release to wake them, so it counts as 1.
//
// Reports can arrive late or out of order (04 §8.4), so one that is not
// newer than the report held is ignored, and one already past until only
// clears the map: a flood, an idle hour and one request must not throttle
// on the hour-old window.
func (l *Limiter) Throttle(end, until time.Time, caps map[uint64]int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !end.After(l.thrEnd) {
		return false
	}
	l.thrEnd, l.thrUntil = end, until
	l.throttled = nil
	if len(caps) > 0 && time.Now().Before(until) {
		l.throttled = make(map[uint64]int, len(caps))
		for part, c := range caps {
			l.throttled[part] = max(c, 1)
		}
	}
	l.grant() // a partition the new report left out has its cap back
	return l.throttled != nil
}

// expire drops the throttle report at its deadline and reports whether it
// did. Caller holds l.mu.
//
// ponytail: no timer. The next Acquire, Release or waiter timeout after the
// deadline drops the report, so a waiter parked behind a throttle waits for
// that call. One always comes: the waiter is parked because a fetch of its
// partition is in flight, whose Release runs the grant walk, and a
// Foreground waiter's own MaxWait timer ends the wait before that if the
// fetch is slow. A time.AfterFunc here would be a goroutine for Close to
// own (hard rule 10).
func (l *Limiter) expire() bool {
	if l.throttled == nil || time.Now().Before(l.thrUntil) {
		return false
	}
	l.throttled = nil
	return true
}

// queueCap is how many waiters one partition may queue (FR-LIM-3, T-11):
// a quarter of the queue, so one flooded path leaves three quarters to the
// rest, but never fewer than the partition's slots. A cap as low as
// PerPartition sheds most of a legitimate cold start on one path with many
// query strings.
func (l *Limiter) queueCap() int { return max(l.cfg.PerPartition, l.cfg.MaxQueue/4) }

// queueFull reports whether q has no place for one more waiter of a
// partition that has queued waiters already. The last quarter of the queue
// is kept for partitions with fewer than PerPartition waiters: four flooded
// partitions at queueCap filled it whole, and every other path was shed at
// once (CON-3).
func (l *Limiter) queueFull(q *fq, queued int) bool {
	return q.n >= l.cfg.MaxQueue || queued >= l.queueCap() ||
		queued >= l.cfg.PerPartition && q.n >= l.cfg.MaxQueue-l.cfg.MaxQueue/4
}

// canRun reports whether a fetch of class c for part and host may take a
// slot now, and whether that slot is one past the partition's cap. Caller
// holds l.mu.
func (l *Limiter) canRun(c Class, over bool, part, host uint64) (ok, borrow bool) {
	limit := l.limit()
	if c != Foreground {
		limit -= l.cfg.Reserve
	}
	if l.cfg.PerHost > 0 && l.byHost[host] >= l.cfg.PerHost {
		return false, false // FR-FAIR-1: one host cannot take every slot
	}
	if l.inflight >= limit {
		return false, false
	}
	if l.byPart[part] < l.capFor(part) {
		return true, false
	}
	// FR-LIM-3: past its cap a partition runs only the fetches the caller
	// asks it for (a client's, with AcquireOver) and the refreshes stale
	// serving owes, and only while Headroom slots stay free below the
	// reserve, so a foreground or a background fetch for any other partition
	// still starts at once. A partition the miss-rate report throttles has
	// no such allowance (FR-MR-3); the slots it already holds past the cap
	// run out and are not replaced.
	if !over && c != Refresh || l.cfg.Headroom <= 0 {
		return false, false
	}
	if _, thr := l.throttled[part]; thr {
		return false, false
	}
	return l.inflight < l.limit()-l.cfg.Reserve-l.cfg.Headroom, true
}

// take records a granted slot. Caller holds l.mu.
func (l *Limiter) take(part, host uint64, borrow bool) *Permit {
	l.hold(part, host, borrow)
	return &Permit{l: l, part: part, host: host, borrow: borrow}
}

// hold counts one more slot in flight. Caller holds l.mu.
func (l *Limiter) hold(part, host uint64, borrow bool) {
	l.inflight++
	if borrow {
		l.borrowed++
	} else {
		l.byPart[part]++
	}
	if l.cfg.PerHost > 0 {
		l.byHost[host]++
	}
}

// Acquire takes a slot for part and host (both hashes), waiting as its class
// allows; host matters only when Config.PerHost is set. It returns
// an error wrapping ErrShed when no slot comes free in time, or ctx.Err()
// when ctx ends first.
func (l *Limiter) Acquire(ctx context.Context, c Class, part, host uint64) (*Permit, error) {
	return l.acquire(ctx, c, false, part, host)
}

// AcquireOver is Acquire for a Foreground fetch that may run past its
// partition's cap while Config.Headroom slots stay free (FR-LIM-3). The
// engine uses it for every client's fetch (v1.2). The cap cannot tell a
// cache-busting flood from a search page with many honest queries, and
// holding either to it while the origin's budget sits idle refuses clients
// for nothing (CMP-F5). What the flood must not do is take slots another
// path needs, and Headroom is what guarantees that (T-11).
func (l *Limiter) AcquireOver(ctx context.Context, part, host uint64) (*Permit, error) {
	return l.acquire(ctx, Foreground, true, part, host)
}

func (l *Limiter) acquire(ctx context.Context, c Class, over bool, part, host uint64) (*Permit, error) {
	l.mu.Lock()
	l.settle()
	if l.expire() {
		l.grant() // parked waiters of the freed partitions go first
	}
	// Release, Throttle and the lines above grant every runnable waiter
	// before they unlock, so no queued waiter is runnable here and canRun
	// alone keeps FIFO order among them.
	if ok, borrow := l.canRun(c, over, part, host); ok {
		p := l.take(part, host, borrow)
		l.mu.Unlock()
		return p, nil
	}
	// FR-LIM-8: what held this fetch back? The global cap, or the margin
	// the borrow rule keeps below it (a partition over its cap that may
	// borrow never sees the cap itself), is pressure an adaptive limit
	// answers. A partition's own cap with nothing to borrow against, or a
	// throttle, is not.
	if _, thr := l.throttled[part]; l.inflight >= l.limit() ||
		(over || c == Refresh) && l.cfg.Headroom > 0 && !thr && l.byPart[part] >= l.capFor(part) {
		l.limited = true
	}
	if c == Background {
		l.mu.Unlock()
		return nil, ErrShed
	}
	// ponytail: waiters held back by PerHost share MaxQueue; a flood of
	// distinct paths on one host can fill it. Ceiling: foreground requests for
	// other hosts then shed. Upgrade: a per-host queued count like queuedBy.
	// T-11: a flood on one partition, whose waiters cannot run anyway,
	// must not fill the queue every other partition shares (FR-LIM-3).
	q := &l.queue
	if c == Refresh {
		q = &l.later
	}
	if l.queueFull(q, q.count(part)) {
		l.mu.Unlock()
		return nil, ErrQueueFull
	}
	w := &waiter{part: part, host: host, class: c, over: over, ready: make(chan struct{})}
	q.push(w)
	l.mu.Unlock()

	var expired <-chan time.Time
	if c == Foreground {
		t := time.NewTimer(l.cfg.MaxWait)
		defer t.Stop()
		expired = t.C
	}
	var err error
	select {
	case <-w.ready:
		return &Permit{l: l, part: part, host: host, borrow: w.borrow}, nil // written before ready closed
	case <-expired:
		err = ErrQueueTimeout
	case <-ctx.Done():
		err = ctx.Err()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	// On a quiet limiter this timeout is the first call past a throttle's
	// deadline; without it the waiter is shed with room in its partition.
	if l.expire() {
		l.grant()
	}
	if w.granted { // a grant won the race: the slot is ours, keep it.
		return &Permit{l: l, part: part, host: host, borrow: w.borrow}, nil
	}
	q.remove(w)
	return nil, err
}

// Release returns the slot and grants it, in FIFO order, to every waiter
// that can now run. A second call is a no-op.
func (p *Permit) Release() {
	l := p.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	l.inflight--
	if p.borrow {
		l.borrowed--
	} else if l.byPart[p.part]--; l.byPart[p.part] <= 0 {
		delete(l.byPart, p.part)
	}
	if l.cfg.PerHost > 0 {
		if l.byHost[p.host]--; l.byHost[p.host] <= 0 {
			delete(l.byHost, p.host)
		}
	}
	l.expire()
	l.grant()
}

// grant gives a slot to every waiter that can now run: first the clients'
// queue, then the refresh backlog with what is left. Caller holds l.mu.
func (l *Limiter) grant() {
	l.grantFrom(&l.queue)
	l.grantFrom(&l.later)
}

// grantFrom is grant for one queue. It goes round the partitions from where
// the last walk stopped, one grant per partition per round, until a round
// grants nothing or no slot is left.
//
// ponytail: a partition whose head cannot run is scanned for one that can
// (another class, another host) unless the partition is at its cap with
// nothing to borrow, which rules out all of its waiters at once. Waiters
// held back by the reserve or by PerHost are therefore passed one by one,
// at most MaxQueue of them; warm-ups and floods of one host are the cases.
// Per-host FIFOs if that ever shows.
func (l *Limiter) grantFrom(q *fq) {
	for q.n > 0 && l.inflight < l.limit() {
		// The partition holding the fewest slots goes first. A plain walk
		// from where the last one stopped let a flooded partition that had
		// just released a slot win it back ahead of a path holding none
		// (CON-3: a fifth path waited 10 releases).
		if p := l.leastLoaded(q); p != nil && l.grantOne(q, p) {
			q.next = p.idx + 1
			continue
		}
		granted := false
		for range len(q.ring) {
			if l.inflight >= l.limit() {
				// No slot is left for any class: nobody can run.
				return
			}
			if len(q.ring) == 0 {
				return
			}
			if q.next >= len(q.ring) {
				q.next = 0
			}
			p := q.ring[q.next]
			q.next++
			if p == nil || l.partBlocked(p.part) {
				continue
			}
			if l.grantOne(q, p) {
				granted = true
			}
		}
		if !granted {
			return
		}
	}
}

// leastLoaded returns the waiting partition that holds the fewest slots
// and is not blocked, the first one from q.next on a tie, or nil. It stops
// at a partition holding none. Caller holds l.mu.
//
// ponytail: one pass over the ring per grant, so O(partitions with
// waiters), at most MaxQueue; the flood case has a handful. A heap keyed
// on slots held if many-path floods show up in the limiter benchmark.
func (l *Limiter) leastLoaded(q *fq) *pq {
	var best *pq
	n := len(q.ring)
	for i := range n {
		p := q.ring[(q.next+i)%n]
		if p == nil || l.partBlocked(p.part) {
			continue
		}
		if best == nil || l.byPart[p.part] < l.byPart[best.part] {
			best = p
			if l.byPart[p.part] == 0 {
				break
			}
		}
	}
	return best
}

// partBlocked reports whether no waiter of part can run because the
// partition is at its cap and may not borrow past it (FR-LIM-3). Caller
// holds l.mu.
func (l *Limiter) partBlocked(part uint64) bool {
	if l.byPart[part] < l.capFor(part) {
		return false
	}
	if _, thr := l.throttled[part]; thr || l.cfg.Headroom <= 0 {
		return true
	}
	return l.inflight >= l.limit()-l.cfg.Reserve-l.cfg.Headroom
}

// grantOne grants the first waiter of p that can run, if any, and reports
// whether it did. Caller holds l.mu.
func (l *Limiter) grantOne(q *fq, p *pq) bool {
	for i, w := range p.ws {
		if w.gone {
			continue
		}
		ok, borrow := l.canRun(w.class, w.over, w.part, w.host)
		if !ok {
			continue
		}
		l.hold(w.part, w.host, borrow)
		w.granted, w.borrow = true, borrow
		close(w.ready)
		if i > 0 {
			q.remove(w) // taken out like a waiter that left
			return true
		}
		// The head: drop it and any dead entries behind it.
		j := 1
		for j < len(p.ws) && p.ws[j].gone {
			j++
		}
		clear(p.ws[:j])
		p.ws = p.ws[j:]
		p.live--
		q.n--
		if p.live == 0 {
			q.drop(p)
		}
		return true
	}
	return false
}
