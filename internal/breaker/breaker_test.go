package breaker

import (
	"errors"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func testConfig() Config {
	return Config{
		Window:         10 * time.Second,
		MinRequests:    20,
		FailureRatio:   0.5,
		OpenFor:        5 * time.Second,
		MaxOpenFor:     12 * time.Second,
		HalfOpenProbes: 1,
	}
}

type transition struct{ from, to State }

func record(b *Breaker, o Outcome, n int) {
	for range n {
		p, err := b.Allow()
		if err != nil {
			return
		}
		b.Record(p, o)
	}
}

// openAt asserts the breaker rejects 1 ms before d and admits a probe 1 ms
// after it.
func openAt(t *testing.T, b *Breaker, d time.Duration) Probe {
	t.Helper()
	time.Sleep(d - time.Millisecond)
	if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("Allow %v before %v = %v, want ErrCircuitOpen", d-time.Millisecond, d, err)
	}
	time.Sleep(2 * time.Millisecond)
	p, err := b.Allow()
	if err != nil {
		t.Fatalf("Allow after %v = %v, want probe", d, err)
	}
	if b.State() != HalfOpen {
		t.Fatalf("state = %v, want HalfOpen", b.State())
	}
	return p
}

// FR-CB-1, FR-CB-3, FR-CB-4, FR-CB-6, ADR-7
func TestBreakerOpensHalfOpenCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := 0.0
		var got []transition
		b := New(testConfig(), func() float64 { return r }, func(from, to State) {
			got = append(got, transition{from, to})
		})

		// 30 gateway failures in 2 s open it.
		for range 30 {
			record(b, Failure, 1)
			time.Sleep(2 * time.Second / 30)
		}
		if b.State() != Open {
			t.Fatalf("state = %v after 30 failures, want Open", b.State())
		}
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("Allow while open = %v, want ErrCircuitOpen", err)
		}

		// Jitter low bound: rnd 0 gives 0.8 × OpenFor, counted from the
		// 20th failure, 11 sleeps before the loop ended.
		elapsed := 30 * (2 * time.Second / 30)
		openedAt := 19 * (2 * time.Second / 30)
		p := openAt(t, b, 4*time.Second-(elapsed-openedAt))
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("second Allow while half-open = %v, want ErrCircuitOpen", err)
		}

		// Probe failure reopens with OpenFor doubled (10 s); rnd near 1
		// gives the high bound, 10 s × 1.19996, then the cap: 12 s at
		// 0.8 = 9.6 s.
		r = 0.9999
		b.Record(p, Failure)
		p = openAt(t, b, 11999600*time.Microsecond)
		r = 0
		b.Record(p, Failure)
		p = openAt(t, b, 9600*time.Millisecond)

		// Success closes, forgets the window and resets OpenFor.
		b.Record(p, Success)
		if b.State() != Closed {
			t.Fatalf("state = %v after probe success, want Closed", b.State())
		}
		record(b, Failure, 20)
		openAt(t, b, 4*time.Second)

		want := []transition{
			{Closed, Open}, {Open, HalfOpen}, {HalfOpen, Open}, {Open, HalfOpen},
			{HalfOpen, Open}, {Open, HalfOpen}, {HalfOpen, Closed},
			{Closed, Open}, {Open, HalfOpen},
		}
		if len(got) != len(want) {
			t.Fatalf("transitions = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("transitions = %v, want %v", got, want)
			}
		}
	})
}

// FR-CB-2, T-16
func TestBreaker500DoesNotTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Status500, 100)
		if b.State() != Closed {
			t.Fatalf("state = %v after 100 × 500, want Closed", b.State())
		}

		// CountStatus500 makes 500 count.
		cfg := testConfig()
		cfg.CountStatus500 = true
		b = New(cfg, func() float64 { return 0 }, nil)
		record(b, Status500, 20)
		if b.State() != Open {
			t.Fatalf("state = %v with CountStatus500, want Open", b.State())
		}
	})
}

// FR-CB-2: buckets stay aligned for any Window, including ones that are not
// a whole number of seconds or are shorter than 10 ns.
func TestBreakerOddWindow(t *testing.T) {
	for _, w := range []time.Duration{7 * time.Second, 1234567 * time.Microsecond, 5} {
		synctest.Test(t, func(t *testing.T) {
			cfg := testConfig()
			cfg.Window = w
			b := New(cfg, func() float64 { return 0 }, nil)
			for range 20 {
				record(b, Failure, 1)
				time.Sleep(w / 40)
			}
			if b.State() != Open {
				t.Fatalf("Window %v: state = %v after 20 failures inside it, want Open", w, b.State())
			}
		})
	}
}

// FR-CB-2, T-16
func TestBreakerNeedsVolume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Failure, 19)
		if b.State() != Closed {
			t.Fatalf("state = %v after 19 failures, want Closed", b.State())
		}

		// Below the ratio: 10 failures in 21 outcomes.
		b = New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Success, 11)
		record(b, Failure, 10)
		if b.State() != Closed {
			t.Fatalf("state = %v at ratio 10/21, want Closed", b.State())
		}

		// The ratio is inclusive: 10 failures in 20 outcomes trips it.
		b = New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Success, 10)
		record(b, Failure, 10)
		if b.State() != Open {
			t.Fatalf("state = %v at ratio 10/20, want Open", b.State())
		}

		// Outcomes older than Window drop out of the count.
		b = New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Failure, 19)
		time.Sleep(15 * time.Second) // a slot no later outcome reuses
		record(b, Failure, 1)
		if b.State() != Closed {
			t.Fatalf("state = %v with 19 failures outside the window, want Closed", b.State())
		}
		record(b, Failure, 19)
		if b.State() != Open {
			t.Fatalf("state = %v with 20 failures in the window, want Open", b.State())
		}
	})
}

// FR-CB-4: a cancelled probe frees its place; a probe from an earlier
// half-open period neither closes nor reopens a later one.
func TestBreakerProbeLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.HalfOpenProbes = 2
		b := New(cfg, func() float64 { return 0 }, nil)
		record(b, Failure, 20)
		p := openAt(t, b, 4*time.Second)
		b.Cancel(p)
		b.Cancel(p) // a second Cancel frees nothing
		old, err := b.Allow()
		if err != nil {
			t.Fatalf("Allow after Cancel = %v, want probe", err)
		}
		if _, err := b.Allow(); err != nil {
			t.Fatalf("second probe = %v", err)
		}
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("third probe with HalfOpenProbes 2 = %v, want ErrCircuitOpen", err)
		}

		// A probe fails and reopens.
		p, err = old, nil
		if err != nil {
			t.Fatal(err)
		}
		b.Record(p, Failure)
		p = openAt(t, b, 8*time.Second)

		b.Record(old, Success)
		if b.State() != HalfOpen {
			t.Fatalf("state = %v after a stale probe succeeded, want HalfOpen", b.State())
		}
		b.Cancel(old)
		if _, err := b.Allow(); err != nil {
			t.Fatalf("Allow with one of two probes in flight = %v", err)
		}
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("Allow with two probes in flight = %v, want ErrCircuitOpen", err)
		}
		b.Record(p, Success)
		if b.State() != Closed {
			t.Fatalf("state = %v, want Closed", b.State())
		}
	})
}

// FR-CB-1, 04 §8.3: a nil breaker (Breaker.Disable) allows everything and
// records nothing.
func TestBreakerNilReceiver(t *testing.T) {
	var b *Breaker
	for range 100 {
		p, err := b.Allow()
		if err != nil {
			t.Fatalf("nil Allow = %v", err)
		}
		b.Record(p, Failure)
		b.Cancel(p)
	}
	if b.State() != Closed || b.Remaining() != 0 {
		t.Fatalf("nil State = %v, Remaining = %v; want Closed, 0", b.State(), b.Remaining())
	}
}

// FR-CB-5, 04 §1.3: Remaining is the rest of the open period, the Retry-After hint
// for ErrCircuitOpen, and 0 once the breaker is not open.
func TestBreakerRemaining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0.5 }, nil)
		if d := b.Remaining(); d != 0 {
			t.Fatalf("closed: Remaining = %v, want 0", d)
		}
		record(b, Failure, 20)
		time.Sleep(time.Second)
		if d := b.Remaining(); d != 4*time.Second {
			t.Fatalf("1 s into a 5 s open period: Remaining = %v, want 4s", d)
		}
		time.Sleep(4 * time.Second)
		if d := b.Remaining(); d != 0 {
			t.Fatalf("half-open: Remaining = %v, want 0", d)
		}
	})
}

// FR-CB-4: a probe that never ends in Record or Cancel (a bug, or a fetch
// stuck past every timeout) does not hold the breaker half-open forever:
// after MaxOpenFor a new half-open period admits fresh probes.
func TestBreakerLeakedProbeExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Failure, 20)
		leaked := openAt(t, b, 4*time.Second)
		time.Sleep(12*time.Second - time.Millisecond)
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("Allow before MaxOpenFor with the probe held = %v, want ErrCircuitOpen", err)
		}
		time.Sleep(time.Millisecond)
		p, err := b.Allow()
		if err != nil {
			t.Fatalf("Allow after MaxOpenFor with a leaked probe = %v, want probe", err)
		}
		b.Record(leaked, Failure) // late: names the superseded period
		if b.State() != HalfOpen {
			t.Fatalf("state = %v after a superseded probe failed, want HalfOpen", b.State())
		}
		b.Record(p, Success)
		if b.State() != Closed {
			t.Fatalf("state = %v, want Closed", b.State())
		}
	})
}

// FR-CB-3, NFR-1: Config.Rand is drawn only when the breaker opens, never on
// an ordinary fetch.
func TestBreakerDrawsOnlyOnOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		draws := 0
		b := New(testConfig(), func() float64 { draws++; return 0 }, nil)
		record(b, Success, 100)
		record(b, Status500, 100)
		if draws != 0 {
			t.Fatalf("Rand drawn %d times while closed, want 0", draws)
		}
		record(b, Failure, 300) // 200 successes above: trips at 200 of 400
		if draws != 1 {
			t.Fatalf("Rand drawn %d times for one open, want 1", draws)
		}
	})
}

// FR-CB-2: the check runs on every outcome, so a success that brings the
// window to MinRequests at FailureRatio trips it.
func TestBreakerTripsWhenVolumeArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Failure, 10)
		record(b, Success, 10)
		if b.State() != Open {
			t.Fatalf("state = %v at 10 failures in 20, want Open", b.State())
		}
	})
}

// FR-CB-3: doubling an enormous open period does not overflow into the past.
func TestBreakerDoublingSaturates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.OpenFor = math.MaxInt64/2 + 1
		cfg.MaxOpenFor = math.MaxInt64 / 2
		b := New(cfg, func() float64 { return 0 }, nil)
		b.mu.Lock()
		b.state, b.gen, b.probes, b.openFor = HalfOpen, 1, 1, cfg.OpenFor
		b.openUntil = time.Now().Add(time.Hour)
		b.mu.Unlock()
		b.Record(Probe{1}, Failure)
		if _, err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("Allow right after reopen = %v, want ErrCircuitOpen", err)
		}
	})
}

// FR-CB-4: under concurrent Allow, Record and Cancel, no more than
// HalfOpenProbes probes are in flight at once.
func TestBreakerConcurrentProbesBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.HalfOpenProbes = 3
		b := New(cfg, func() float64 { return 0.5 }, nil)
		var mu sync.Mutex
		inflight, peak := 0, 0
		var wg sync.WaitGroup
		for i := range 64 {
			wg.Go(func() {
				for j := range 200 {
					p, err := b.Allow()
					if err != nil {
						time.Sleep(time.Second)
						continue
					}
					if p.gen != 0 {
						mu.Lock()
						inflight++
						peak = max(peak, inflight)
						mu.Unlock()
					}
					time.Sleep(time.Duration(i+j) % 7 * 100 * time.Millisecond)
					if p.gen != 0 {
						mu.Lock()
						inflight--
						mu.Unlock()
					}
					switch (i + j) % 3 {
					case 0:
						b.Record(p, Failure)
					case 1:
						b.Record(p, Success)
					default:
						b.Cancel(p)
					}
				}
			})
		}
		wg.Wait()
		if peak > 3 {
			t.Fatalf("peak probes in flight = %d, want <= 3", peak)
		}
		if peak == 0 {
			t.Fatal("no probe ever ran; the test did not reach half-open")
		}
	})
}

// FR-CB-4: closing forgets the window, so the failures that opened the
// breaker do not reopen it on the next single failure.
func TestBreakerCloseClearsWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		record(b, Failure, 20)
		p := openAt(t, b, 4*time.Second) // the 20 failures are still inside Window
		b.Record(p, Success)
		record(b, Failure, 1)
		if b.State() != Closed {
			t.Fatalf("state = %v: failures from before the close still counted", b.State())
		}
	})
}

func partConfig() Config {
	c := testConfig()
	c.MinPartitions = 2
	return c
}

func recordFor(b *Breaker, part uint64, o Outcome, n int) {
	for range n {
		p, err := b.AllowFor(part)
		if err != nil {
			return
		}
		b.RecordFor(p, part, o)
	}
}

// FR-CB-2: failures from one partition do not open the breaker while another
// partition succeeds; a second failing partition does.
func TestBreakerNeedsTwoPartitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		recordFor(b, 2, Success, 1)
		recordFor(b, 1, Failure, 100)
		if s := b.State(); s != Closed {
			t.Fatalf("state = %v after 100 failures of one partition, want closed", s)
		}
		recordFor(b, 3, Failure, 1)
		if s := b.State(); s != Open {
			t.Fatalf("state = %v after a second partition failed, want open", s)
		}
	})
}

// FR-CB-2: an origin with one URL is still covered: nothing succeeded.
func TestBreakerOpensWhenNothingSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		recordFor(b, 1, Failure, 20)
		if s := b.State(); s != Open {
			t.Fatalf("state = %v after 20 failures and no success, want open", s)
		}
	})
}

// FR-CB-2, P5: a bucket remembers at most bucketParts partitions; more count
// as enough.
func TestBreakerManyPartitionsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := partConfig()
		c.MinPartitions = 50
		b := New(c, func() float64 { return 0.5 }, nil)
		recordFor(b, 1000, Success, 1)
		for i := range uint64(bucketParts) {
			recordFor(b, i+1, Failure, 3)
		}
		if s := b.State(); s != Closed {
			t.Fatalf("state = %v with %d failing partitions of 50, want closed", s, bucketParts)
		}
		recordFor(b, 99, Failure, 1)
		if s := b.State(); s != Open {
			t.Fatalf("state = %v once a bucket overflowed, want open", s)
		}
	})
}

// FR-CB-4: the partition whose probe failed does not take the next probe
// while another partition is there to try, and still probes after probeYield
// when it is alone.
func TestBreakerProbeYieldsFailedPartition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		recordFor(b, 1, Failure, 20)
		time.Sleep(6 * time.Second) // past OpenFor
		p, err := b.AllowFor(1)
		if err != nil {
			t.Fatalf("first probe: %v", err)
		}
		b.RecordFor(p, 1, Failure)
		time.Sleep(11 * time.Second) // past the doubled open period
		if _, err := b.AllowFor(1); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("failed partition probing again at once: %v, want ErrCircuitOpen", err)
		}
		p, err = b.AllowFor(2)
		if err != nil {
			t.Fatalf("another partition's probe: %v", err)
		}
		b.RecordFor(p, 2, Failure)

		time.Sleep(13 * time.Second) // MaxOpenFor 12 s with jitter 1.0
		if _, err := b.AllowFor(1); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("partition 1 inside the yield: %v, want ErrCircuitOpen", err)
		}
		time.Sleep(probeYield)
		p, err = b.AllowFor(1)
		if err != nil {
			t.Fatalf("partition 1 after the yield: %v, want a probe", err)
		}
		b.RecordFor(p, 1, Success)
		if s := b.State(); s != Closed {
			t.Fatalf("state = %v after a successful probe, want closed", s)
		}
	})
}

// FR-CB-4: a caller refused because the probe is in flight gets a channel
// that closes when the probe ends, whichever way, or is cancelled. An open
// breaker and a closed one hand out no channel.
func TestBreakerAllowOrWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(testConfig(), func() float64 { return 0 }, nil)
		if _, ended, err := b.AllowOrWait(0); err != nil || ended != nil {
			t.Fatalf("closed breaker: (%v, %v), want admitted with no channel", ended, err)
		}
		record(b, Failure, 20)
		if _, ended, err := b.AllowOrWait(0); !errors.Is(err, ErrCircuitOpen) || ended != nil {
			t.Fatalf("open breaker: (%v, %v), want ErrCircuitOpen with no channel", ended, err)
		}
		open := func(ch <-chan struct{}) bool {
			select {
			case <-ch:
				return false
			default:
				return true
			}
		}

		// Cancelled probe: the waiter is woken and takes the probe.
		p := openAt(t, b, 4*time.Second)
		_, ended, err := b.AllowOrWait(0)
		if !errors.Is(err, ErrCircuitOpen) || ended == nil || !open(ended) {
			t.Fatalf("probe in flight: (%v, %v), want ErrCircuitOpen and an open channel", ended, err)
		}
		b.Cancel(p)
		if open(ended) {
			t.Fatal("channel still open after the probe was cancelled")
		}
		p, ended, err = b.AllowOrWait(0)
		if err != nil || ended != nil {
			t.Fatalf("after Cancel: (%v, %v), want the probe", ended, err)
		}

		// Failed probe: woken, then refused with no channel.
		_, ended, _ = b.AllowOrWait(0)
		b.Record(p, Failure)
		if ended == nil || open(ended) {
			t.Fatal("channel still open after the probe failed")
		}
		if _, ended, err := b.AllowOrWait(0); !errors.Is(err, ErrCircuitOpen) || ended != nil {
			t.Fatalf("after a failed probe: (%v, %v), want ErrCircuitOpen with no channel", ended, err)
		}

		// Successful probe: woken, then admitted.
		p = openAt(t, b, 8*time.Second)
		_, ended, _ = b.AllowOrWait(0)
		b.Record(p, Success)
		if ended == nil || open(ended) {
			t.Fatal("channel still open after the probe succeeded")
		}
		if _, _, err := b.AllowOrWait(0); err != nil {
			t.Fatalf("after a successful probe: %v, want admitted", err)
		}
	})
}

func tripped(t *testing.T, cfg Config) *Breaker {
	t.Helper()
	b := New(cfg, func() float64 { return 0.5 }, nil) // no jitter: open for exactly OpenFor
	record(b, Failure, cfg.MinRequests)
	if b.State() != Open {
		t.Fatalf("state = %v after %d failures, want Open", b.State(), cfg.MinRequests)
	}
	return b
}

// admit takes probes until the breaker refuses, 1000 at most (a closed
// breaker never refuses), and returns them.
func admit(b *Breaker) []Probe {
	var ps []Probe
	for range 1000 {
		p, err := b.Allow()
		if err != nil {
			break
		}
		ps = append(ps, p)
	}
	return ps
}

// FR-CB-4 (v1.2), CMP-F7: with RampTo set, a probe that succeeds does not
// close the breaker at once. Each success doubles the probes admitted at a
// time, and the breaker closes when that number reaches RampTo: an origin
// that has just come back meets 1, then 2, then 4 requests at once, not
// everything that was waiting.
func TestBreakerRampsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.RampTo = 8
		b := tripped(t, cfg)
		time.Sleep(cfg.OpenFor)
		first := admit(b)
		if len(first) != 1 || b.State() != HalfOpen {
			t.Fatalf("%d probes admitted in state %v, want 1 while half-open", len(first), b.State())
		}
		b.Record(first[0], Success) // 2 at a time
		second := admit(b)
		if len(second) != 2 || b.State() != HalfOpen {
			t.Fatalf("%d probes after one success in state %v, want 2 while half-open", len(second), b.State())
		}
		b.Record(second[0], Success) // 4 at a time: one still out, three more
		if n := len(admit(b)); n != 3 || b.State() != HalfOpen {
			t.Fatalf("%d more probes after two successes in state %v, want 3 while half-open", n, b.State())
		}
		b.Record(second[1], Success) // 8: RampTo
		if b.State() != Closed {
			t.Fatalf("state = %v after the ramp reached RampTo, want Closed", b.State())
		}
		// Closed for good: a failure is an outcome in a fresh window, not a reopening.
		record(b, Failure, cfg.MinRequests-1)
		if b.State() != Closed {
			t.Fatalf("state = %v after %d failures in a new window, want Closed", b.State(), cfg.MinRequests-1)
		}
	})
}

// FR-CB-3, FR-CB-4: one failure during the ramp reopens the breaker, and
// the next half-open period starts again from HalfOpenProbes.
func TestBreakerRampFailureReopens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.RampTo, cfg.MaxOpenFor = 8, cfg.OpenFor
		b := tripped(t, cfg)
		time.Sleep(cfg.OpenFor)
		b.Record(admit(b)[0], Success)
		ps := admit(b)
		if len(ps) != 2 {
			t.Fatalf("%d probes after one success, want 2", len(ps))
		}
		b.Record(ps[0], Failure)
		if b.State() != Open {
			t.Fatalf("state = %v after a failure in the ramp, want Open", b.State())
		}
		b.Record(ps[1], Success) // an outcome of the period that ended: ignored
		if b.State() != Open {
			t.Fatalf("state = %v, want Open: a success from the old period must not count", b.State())
		}
		time.Sleep(cfg.OpenFor) // MaxOpenFor == OpenFor: the reopening is no longer
		if n := len(admit(b)); n != 1 {
			t.Fatalf("%d probes in the next period, want 1", n)
		}
	})
}

// FR-CB-4: on a quiet site the ramp never fills. A half-open period that
// ends with a success and no failure closes the breaker; one that ends with
// no outcome at all (a probe that never came back) starts another period.
func TestBreakerQuietRampCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.RampTo, cfg.MaxOpenFor = 64, cfg.OpenFor
		b := tripped(t, cfg)
		time.Sleep(cfg.OpenFor)
		lost := admit(b) // one probe, never recorded
		time.Sleep(cfg.MaxOpenFor)
		if b.State() != HalfOpen {
			t.Fatalf("state = %v after a period with no outcome, want HalfOpen", b.State())
		}
		b.Record(lost[0], Success) // too late: its period is over
		ps := admit(b)
		if len(ps) != 1 {
			t.Fatalf("%d probes in the new period, want 1", len(ps))
		}
		b.Record(ps[0], Success)
		if b.State() != HalfOpen {
			t.Fatalf("state = %v after one success of a ramp to 64, want HalfOpen", b.State())
		}
		time.Sleep(cfg.MaxOpenFor)
		if b.State() != Closed {
			t.Fatalf("state = %v after a period with a success and no failure, want Closed", b.State())
		}
	})
}

// FR-CB-4, FR-CB-3: the partition whose probe failed stands aside for half
// of OpenFor when that is shorter than a second, so with the default period
// of 1 s a site whose every request is for one failing path still probes
// about once per period and a half, not once every two.
func TestBreakerYieldScalesWithOpenFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.OpenFor, cfg.MaxOpenFor, cfg.MinPartitions = time.Second, time.Second, 2
		b := New(cfg, func() float64 { return 0.5 }, nil)
		for range cfg.MinRequests {
			p, _ := b.AllowFor(7)
			b.RecordFor(p, 7, Failure)
		}
		time.Sleep(time.Second)
		p, err := b.AllowFor(7)
		if err != nil {
			t.Fatalf("first probe: %v", err)
		}
		b.RecordFor(p, 7, Failure) // 7 now yields
		time.Sleep(time.Second)
		if _, err := b.AllowFor(7); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("the failed partition at the start of the next period: %v, want it to stand aside", err)
		}
		time.Sleep(500 * time.Millisecond)
		if _, err := b.AllowFor(7); err != nil {
			t.Fatalf("the failed partition half a period later: %v, want the probe", err)
		}
	})
}

// FR-CB-2, CON-4: an origin failing on one partition, with nothing else in
// the window, opens the breaker for that partition only. Another partition
// is still admitted (as an ordinary fetch, not a probe), and its success
// closes the breaker.
func TestBreakerOnePartitionOpensForItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		recordFor(b, 1, Failure, 20)
		if s := b.State(); s != Open {
			t.Fatalf("state = %v, want Open", s)
		}
		if _, err := b.AllowFor(1); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("failing partition admitted: %v", err)
		}
		p, err := b.AllowFor(2)
		if err != nil || p != (Probe{}) {
			t.Fatalf("other partition: probe %v, err %v; want an ordinary admission", p, err)
		}
		b.RecordFor(p, 2, Success)
		if s := b.State(); s != Closed {
			t.Fatalf("state = %v after another partition succeeded, want Closed", s)
		}
	})
}

// FR-CB-2, CON-4: while open for one partition, a second partition failing
// opens it for all.
func TestBreakerScopedOpenWidens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		recordFor(b, 1, Failure, 20)
		p, err := b.AllowFor(2)
		if err != nil {
			t.Fatal(err)
		}
		b.RecordFor(p, 2, Failure)
		if _, err := b.AllowFor(3); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("third partition after two failed: %v, want ErrCircuitOpen", err)
		}
	})
}

// FR-CB-4, CON-10: during the ramp, a probe of one partition failing after
// another partition's probe succeeded does not reopen the breaker; the ramp
// goes on and closes it.
func TestBreakerRampIgnoresOnePartition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := partConfig()
		cfg.RampTo = 4
		b := New(cfg, func() float64 { return 0.5 }, nil)
		recordFor(b, 1, Failure, 10)
		recordFor(b, 2, Failure, 10) // two partitions: open for all
		time.Sleep(cfg.OpenFor + time.Millisecond)
		p, err := b.AllowFor(3)
		if err != nil {
			t.Fatal(err)
		}
		b.RecordFor(p, 3, Success) // allowed 2
		p1, err := b.AllowFor(1)
		if err != nil {
			t.Fatal(err)
		}
		b.RecordFor(p1, 1, Failure)
		if s := b.State(); s != HalfOpen {
			t.Fatalf("state = %v after one partition's probe failed in the ramp, want HalfOpen", s)
		}
		p, err = b.AllowFor(4)
		if err != nil {
			t.Fatal(err)
		}
		b.RecordFor(p, 4, Success) // allowed 4 = RampTo
		if s := b.State(); s != Closed {
			t.Fatalf("state = %v, want Closed", s)
		}
	})
}

// FR-CB-4, CON-5, T-39: AllowPlain never hands out a probe, so a request
// with a body cannot hold the half-open probe; outside the probe it is
// admitted as usual.
func TestBreakerAllowPlainTakesNoProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := tripped(t, testConfig())
		time.Sleep(testConfig().OpenFor + time.Millisecond)
		if _, err := b.AllowPlain(0); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("AllowPlain while half-open = %v, want ErrCircuitOpen", err)
		}
		p, err := b.Allow()
		if err != nil {
			t.Fatalf("probe still free for a plain caller: %v", err)
		}
		b.Record(p, Success)
		if p, err := b.AllowPlain(0); err != nil || p != (Probe{}) {
			t.Fatalf("AllowPlain when closed = %v, %v", p, err)
		}
	})
}

// FR-STL-1, CON-9: Blocked says whether a fetch for a partition would be
// refused right now, without moving the breaker; owed refreshes use it to
// skip the whole attempt while the breaker is open.
func TestBreakerBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(partConfig(), func() float64 { return 0.5 }, nil)
		if b.Blocked(1) {
			t.Fatal("closed breaker blocks")
		}
		recordFor(b, 1, Failure, 20) // open for partition 1 only
		if !b.Blocked(1) || b.Blocked(2) {
			t.Fatalf("scoped open: Blocked(1) %v, Blocked(2) %v; want true, false", b.Blocked(1), b.Blocked(2))
		}
		time.Sleep(partConfig().OpenFor + time.Millisecond)
		if b.Blocked(1) {
			t.Fatal("half-open breaker blocks: a refresh may be a probe of the ramp")
		}
		var nb *Breaker
		if nb.Blocked(1) {
			t.Fatal("nil breaker blocks")
		}
	})
}

// FR-CB-4, T-39: an origin that only receives requests with a body still
// recovers. A plain caller may take the probe once probeYield of the period
// has passed with none taken, and runs as an ordinary fetch during the ramp.
func TestBreakerAllowPlainRecoversUploadOnlyOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		b := tripped(t, cfg)
		time.Sleep(cfg.OpenFor + time.Millisecond)
		if _, err := b.AllowPlain(0); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("AllowPlain at the start of half-open = %v, want ErrCircuitOpen", err)
		}
		time.Sleep(min(probeYield, cfg.OpenFor/2))
		p, err := b.AllowPlain(0)
		if err != nil || p == (Probe{}) {
			t.Fatalf("AllowPlain after the yield = %v, %v; want the probe", p, err)
		}
		if _, err := b.AllowPlain(0); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("second AllowPlain while the probe runs = %v, want ErrCircuitOpen", err)
		}
		b.Record(p, Success)
		if b.State() == Open {
			t.Fatal("probe success reopened the breaker")
		}
		if b.State() == HalfOpen {
			if p, err := b.AllowPlain(0); err != nil || p != (Probe{}) {
				t.Fatalf("AllowPlain during the ramp = %v, %v; want an ordinary fetch", p, err)
			}
		}
	})
}
