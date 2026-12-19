package limiter

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// FR-LIM-3, T-11, CON-3: at the defaults (64 slots, 16 per partition, 8192
// queue places), four flooded partitions held every slot and every queue
// place, and a request for a fifth partition was shed at once. The last
// quarter of the queue is kept for partitions with few waiters, and freed
// slots go round the partitions, so the fifth one is served promptly.
func TestLimiterFourFloodsLeaveRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Config{Max: 64, MaxQueue: 8192, PerPartition: 16, Headroom: 16, Reserve: 8, MaxWait: 5 * time.Second})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		held := make(chan *Permit, 64+8192)
		for part := uint64(1); part <= 4; part++ {
			for range 2100 {
				go func() {
					if p, err := l.AcquireOver(ctx, part, 0); err == nil {
						held <- p
					}
				}()
			}
		}
		synctest.Wait()
		// A partition with fewer than PerPartition waiters may still enter the
		// reserved quarter, so each of the four may hold up to 16 places in
		// it, depending on the order its goroutines ran in.
		if in, q := l.Counts(); in != 64 || q > 8192-8192/4+4*16 {
			t.Fatalf("inflight %d, queued %d; want 64 and at most %d", in, q, 8192-8192/4+4*16)
		}
		got := make(chan error, 1)
		go func() {
			p, err := l.AcquireOver(t.Context(), 5, 0)
			if err == nil {
				p.Release()
			}
			got <- err
		}()
		synctest.Wait()
		select {
		case err := <-got:
			t.Fatalf("fifth partition answered at once: %v, want it queued", err)
		default:
		}
		// The flooded fetches end one at a time, 50 ms apart.
		// got is checked before each release: a select over both channels
		// picks at random when both are ready and would count extra releases.
		for i := 0; ; i++ {
			select {
			case err := <-got:
				if err != nil {
					t.Fatalf("fifth partition: %v", err)
				}
				if i > 2 {
					t.Fatalf("fifth partition served after %d releases, want within 2", i)
				}
				cancel()
				synctest.Wait()
				for len(held) > 0 {
					(<-held).Release()
				}
				return
			default:
			}
			p := <-held
			time.Sleep(50 * time.Millisecond)
			p.Release()
			synctest.Wait()
		}
	})
}

// FR-LIM-2, CON-3: the last quarter of the queue is open only to partitions
// with fewer than PerPartition waiters, so flooded partitions cannot fill it.
func TestLimiterQueueReserveForLightPartitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Config{Max: 1, MaxQueue: 8, PerPartition: 1, MaxWait: time.Hour})
		p, _ := l.Acquire(t.Context(), Foreground, 0, 0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errs := make(chan error, 32)
		for part := uint64(1); part <= 4; part++ {
			for range 4 {
				go func() { _, err := l.Acquire(ctx, Foreground, part, 0); errs <- err }()
				synctest.Wait()
			}
		}
		// queueCap is 2. Places 7 and 8 are kept for partitions with fewer
		// than PerPartition (1) waiters: partition 4 gets one of them.
		if _, q := l.Counts(); q != 7 {
			t.Fatalf("queued %d, want 7", q)
		}
		go func() { _, err := l.Acquire(ctx, Foreground, 5, 0); errs <- err }()
		synctest.Wait()
		if _, q := l.Counts(); q != 8 {
			t.Fatalf("queued %d, want the light partition admitted", q)
		}
		cancel()
		synctest.Wait()
		p.Release()
	})
}

// BenchmarkLimiterReleaseFlooded measures a Release while four partitions at
// their cap hold every slot and 6144 waiters (PERF-7: the grant walk passed
// every waiter of the other partitions under the lock).
func BenchmarkLimiterReleaseFlooded(b *testing.B) {
	l := New(Config{Max: 64, MaxQueue: 8192, PerPartition: 16, MaxWait: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	granted := make(chan *Permit, 8192)
	wait := func(part uint64) {
		go func() {
			if p, err := l.Acquire(ctx, Foreground, part, 0); err == nil {
				granted <- p
			}
		}()
	}
	held := make([]*Permit, 0, 64)
	for i := range 64 {
		p, err := l.Acquire(ctx, Foreground, uint64(i%4), 0)
		if err != nil {
			b.Fatal(err)
		}
		held = append(held, p)
	}
	for i := range 6000 { // in blocks, so a release of partition 3 sits behind the other three
		wait(uint64(i / 1500))
		if i%1500 == 1499 {
			for {
				if _, q := l.Counts(); q > i {
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	for {
		if _, q := l.Counts(); q >= 6000 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		p := held[i%64]
		p.Release()
		held[i%64] = <-granted
		wait(p.part)
	}
}
