package weir

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/store"
)

// shareLagGrace is the total time the readers of a shared stream may spend
// waiting for the slowest one before it is moved off the stream (FR-COA-10).
// The waits add up across pauses, so a client that drips a few bytes at a
// time cannot hold the others longer than one that stops.
const shareLagGrace = time.Second

// shareRingMin is the smallest ring a shared stream allocates: two reads'
// worth of the 32 KiB fill buffer.
const shareRingMin = 64 << 10

// errSharedTooSlow ends the read of a client that was moved off a shared
// stream and could not resume on a fetch of its own (FR-COA-10). Its
// connection is cut, as with a stream idle timeout (FR-TMO-2).
var errSharedTooSlow = errors.New("weir: client too slow for a shared stream")

// resumeFunc fetches the rest of the body from off, on a request of its own,
// for the reader whose request is c and whose request context is ctx, moved
// off the stream. Nil when the response cannot be resumed.
type resumeFunc func(ctx context.Context, c *keys.Classified, off int64) (io.ReadCloser, error)

// sharedStream gives one over-size origin body to every request that waited
// on its flight (FR-COA-10, T-18). Readers pull: the reader that needs bytes
// past what was read reads the origin, at most window bytes ahead of the
// slowest reader, into a ring that grows with the bytes held, up to window.
// When the faster readers have waited shareLagGrace in total on a full
// window, every reader in the older half of the window is moved off: each
// resumes the body from its offset on a range request of its own when the
// response allows it, or is cut off. The origin
// body is closed when the last reader closes, or at once when no counted
// request takes it.
type sharedStream struct {
	src    io.ReadCloser
	status int
	header http.Header // the fetch's header, for the creator's response
	// shared is the header a follower gets: the fields a stored entry keeps
	// (FR-STO-11), so a Set-Cookie that StripSetCookie lets through to the
	// creator never reaches another client (FR-STO-6, T-8).
	shared http.Header
	vary   []string  // the response's Vary names; a follower shares only its own variant (FR-KEY-7)
	vk     store.Key // the variant key the response answers
	window int64
	resume resumeFunc

	mu      sync.Mutex
	cond    sync.Cond
	ring    []byte // the bytes from base to end, at offset % len(ring); grows to at most window
	base    int64  // the oldest offset the ring still holds
	end     int64  // bytes read from src
	err     error  // how src ended: io.EOF, or the read error
	reading bool   // a reader is in src.Read
	// readers attached and not closed; bounded by the flight's waiter count,
	// itself bounded by the limiter queue (04 §8.3).
	readers   map[*sharedReader]struct{}
	lo        int64 // the lowest offset of an attached reader, kept as readers move (PERF-3)
	atLo      int   // readers at lo; lo is found again by a scan only when it drops to 0
	pending   int   // counted requests that have neither attached nor released
	closed    bool  // src was closed
	waitSince time.Time
	waited    time.Duration // time readers waited on a full window since the last move-off
	wake      *time.Timer   // wakes waiting readers when the budget runs out; only broadcasts
	tmp       []byte
}

func newSharedStream(resp *Response, shared http.Header, vary []string, vk store.Key, window int64, resume resumeFunc) *sharedStream {
	s := &sharedStream{src: resp.Body, status: resp.StatusCode, header: resp.Header, shared: shared, vary: vary, vk: vk,
		window: window, resume: resume, readers: make(map[*sharedReader]struct{})}
	s.cond.L = &s.mu
	return s
}

// setPending records how many requests will attach or release. The flight
// calls it while it publishes (coalesce.Flight.PublishCounted).
func (s *sharedStream) setPending(n int) {
	s.mu.Lock()
	s.pending = n
	s.mu.Unlock()
}

// release is a counted request that will not read the stream: a HEAD, a
// request for another variant, a warm or background joiner, or one that left.
func (s *sharedStream) release() {
	s.mu.Lock()
	s.pending--
	s.unlockAndMaybeClose()
}

// closeIfUnused closes src when no request takes it.
func (s *sharedStream) closeIfUnused() {
	s.mu.Lock()
	s.unlockAndMaybeClose()
}

// attach gives a counted request a reader from the first byte, or nil when
// those bytes are gone because readers went ahead while this one was slow to
// attach; the caller then fetches for itself.
// c is the request the reader serves: a resume is charged to its partition
// and host, not to the creator's. ctx is that request's context: the reader
// is its response body and lives no longer than it.
func (s *sharedStream) attach(ctx context.Context, c *keys.Classified) *sharedReader {
	s.mu.Lock()
	s.pending--
	if s.base > 0 || s.closed {
		s.unlockAndMaybeClose()
		return nil
	}
	r := &sharedReader{s: s, ctx: ctx, c: c}
	if len(s.readers) == 0 || s.lo > 0 {
		s.lo, s.atLo = 0, 0
	}
	s.atLo++
	s.readers[r] = struct{}{}
	s.mu.Unlock()
	return r
}

// unlockAndMaybeClose closes src, outside the lock, once nobody can read it.
func (s *sharedStream) unlockAndMaybeClose() {
	closeNow := !s.closed && s.pending <= 0 && len(s.readers) == 0
	if closeNow {
		s.closed = true
		if s.wake != nil {
			s.wake.Stop()
			s.wake = nil
		}
		s.ring = nil
	}
	s.advance()
	s.cond.Broadcast()
	s.mu.Unlock()
	if closeNow {
		_ = s.src.Close()
	}
}

// low is the offset of the slowest reader. While a counted request has not
// attached, nothing is dropped: it reads from the first byte.
func (s *sharedStream) low() int64 {
	switch {
	case s.pending > 0:
		return 0
	case len(s.readers) == 0:
		return s.end
	}
	return s.lo
}

// leaveLo records that a reader left offset off, by reading or by leaving
// the stream. Called with mu held, after the reader's offset or membership
// changed.
func (s *sharedStream) leaveLo(off int64) {
	if off != s.lo || s.atLo == 0 {
		return
	}
	if s.atLo--; s.atLo == 0 {
		s.findLo()
	}
}

// findLo scans the readers for the lowest offset.
// ponytail: called each time the last reader at the minimum moves, so
// readers moving in step cost O(1) each on average; a heap if readers ever
// spread out one per offset and all read at once.
func (s *sharedStream) findLo() {
	s.lo, s.atLo = s.end, 0
	for r := range s.readers {
		switch {
		case r.off < s.lo:
			s.lo, s.atLo = r.off, 1
		case r.off == s.lo:
			s.atLo++
		}
	}
}

// advance drops what every reader has read, and ends a wait on a full
// window, adding it to the budget.
func (s *sharedStream) advance() {
	s.base = max(s.base, s.low())
	if !s.waitSince.IsZero() && s.end-s.base < s.window {
		s.waited += time.Since(s.waitSince)
		s.waitSince = time.Time{}
	}
}

// moveOffSlowest takes every reader in the older half of the window off the
// stream: together they held it full for the whole budget. Taking only the
// readers at the lowest offset cost the others a full budget per distinct
// offset (CON-8). The budget starts again.
func (s *sharedStream) moveOffSlowest() {
	cut := s.end - s.window/2
	s.pending = 0 // a request that has not attached by now never will in time
	for r := range s.readers {
		if r.off < cut {
			r.movedOff = true
			delete(s.readers, r)
		}
	}
	s.findLo()
	s.waited, s.waitSince = 0, time.Time{}
	s.advance()
}

// sharedReader is one request's view of a sharedStream. After it is moved
// off, own carries the rest of the body when it could resume.
type sharedReader struct {
	s *sharedStream
	// ctx is the reader's own request context, kept for a resume: the reader
	// is that request's response body, so it never outlives the request
	// (FR-COA-9).
	ctx      context.Context
	c        *keys.Classified
	off      int64
	movedOff bool
	done     bool
	own      io.ReadCloser
	failed   bool // a resume failed; the reader stays cut off, with no second fetch
}

func (r *sharedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s := r.s
	s.mu.Lock()
	if own := r.own; own != nil {
		s.mu.Unlock()
		n, err := own.Read(p)
		r.off += int64(n) // only the reading goroutine touches off once moved off
		return n, err
	}
	for {
		switch {
		case r.done: // before movedOff: a closed reader never resumes
			s.mu.Unlock()
			return 0, io.ErrClosedPipe
		case r.movedOff:
			s.unlockAndMaybeClose()
			return r.resumeOwn(p)
		case r.off < s.end:
			n := s.copyOut(p, r.off)
			before := s.low()
			r.off += int64(n)
			s.leaveLo(r.off - int64(n))
			if s.low() != before { // only a new minimum frees room for a waiter (PERF-3)
				s.advance()
				s.cond.Broadcast()
			}
			s.mu.Unlock()
			return n, nil
		case s.err != nil:
			err := s.err
			s.mu.Unlock()
			return 0, err
		case s.reading:
			s.cond.Wait()
		case s.end-s.low() < s.window:
			s.fill()
		default: // the window is full: the slowest reader holds everyone
			now := time.Now()
			if s.waitSince.IsZero() {
				s.waitSince = now
			}
			left := shareLagGrace - s.waited - now.Sub(s.waitSince)
			if left <= 0 {
				s.moveOffSlowest()
				s.cond.Broadcast()
				continue
			}
			if s.wake == nil {
				s.wake = time.AfterFunc(left, func() {
					s.mu.Lock()
					s.wake = nil
					s.cond.Broadcast()
					s.mu.Unlock()
				})
			}
			s.cond.Wait()
		}
	}
}

// resumeOwn continues a reader that was moved off on a fetch of its own. A
// Close that ran while the fetch was on its way finds no body to close, so
// the body is closed here instead of being kept.
func (r *sharedReader) resumeOwn(p []byte) (int, error) {
	s := r.s
	if s.resume == nil || r.failed {
		return 0, errSharedTooSlow
	}
	own, err := s.resume(r.ctx, r.c, r.off)
	if err != nil {
		r.failed = true // only the reading goroutine touches failed
		return 0, errSharedTooSlow
	}
	s.mu.Lock()
	if r.done {
		s.mu.Unlock()
		_ = own.Close()
		return 0, io.ErrClosedPipe
	}
	r.own = own
	s.mu.Unlock()
	return r.Read(p)
}

// copyOut copies bytes from offset off into p and returns how many.
func (s *sharedStream) copyOut(p []byte, off int64) int {
	n := int(min(int64(len(p)), s.end-off))
	i := int(off % int64(len(s.ring)))
	first := min(n, len(s.ring)-i)
	copy(p, s.ring[i:i+first])
	copy(p[first:n], s.ring[:n-first])
	return n
}

// fill reads the next bytes from src for every reader. Called with mu held;
// the read itself runs unlocked, and no other reader starts one meanwhile.
func (s *sharedStream) fill() {
	s.reading = true
	if s.tmp == nil {
		s.tmp = make([]byte, min(32<<10, s.window))
	}
	room := s.window - (s.end - s.low())
	buf := s.tmp[:min(int64(len(s.tmp)), room)]
	s.mu.Unlock()
	n, err := s.src.Read(buf)
	s.mu.Lock()
	s.reading = false
	// n == 0 leaves the ring alone: before the first byte it is still nil,
	// and the modulo below would divide by zero with mu held.
	if !s.closed && n > 0 {
		if need := s.end + int64(n) - s.base; need > int64(len(s.ring)) {
			s.grow(need)
		}
		i := int(s.end % int64(len(s.ring)))
		first := min(n, len(s.ring)-i)
		copy(s.ring[i:], buf[:first])
		copy(s.ring, buf[first:n])
	}
	s.end += int64(n)
	if err != nil {
		s.err = err
	}
	s.cond.Broadcast()
}

// grow replaces the ring with one of at least need bytes, at most window,
// doubling so a stream copies each byte O(1) times on average. A ring sized
// to the window on the first read cost every lone reader of an over-size
// object MaxObjectBytes (CON-2); it now holds about what readers are apart.
func (s *sharedStream) grow(need int64) {
	n := min(s.window, max(need, 2*int64(len(s.ring)), shareRingMin))
	ring := make([]byte, n)
	held := int(s.end - s.base)
	if held > 0 {
		i := int(s.base % n)
		first := min(held, int(n)-i)
		s.copyOut(ring[i:i+first], s.base)
		s.copyOut(ring[:held-first], s.base+int64(first))
	}
	s.ring = ring
}

// Close leaves the stream; the last reader to leave closes the origin body.
func (r *sharedReader) Close() error {
	s := r.s
	s.mu.Lock()
	if r.done {
		s.mu.Unlock()
		return nil
	}
	r.done = true
	if _, ok := s.readers[r]; ok {
		delete(s.readers, r)
		s.leaveLo(r.off)
	}
	own := r.own
	s.unlockAndMaybeClose()
	if own != nil {
		return own.Close()
	}
	return nil
}

// StreamIdle forwards the origin stream's idle bound, so weirhttp bounds each
// write to this client by it (FR-TMO-2).
func (r *sharedReader) StreamIdle() time.Duration {
	if b, ok := r.s.src.(interface{ StreamIdle() time.Duration }); ok {
		return b.StreamIdle()
	}
	return 0
}

// Trailer returns the origin's trailers once this reader has seen the end
// (FR-FWD-8).
func (r *sharedReader) Trailer() http.Header {
	s := r.s
	s.mu.Lock()
	own := r.own
	ended := r.off == s.end && errors.Is(s.err, io.EOF)
	s.mu.Unlock()
	if own != nil {
		return trailerOf(own)
	}
	if !ended {
		return nil
	}
	return trailerOf(s.src)
}
