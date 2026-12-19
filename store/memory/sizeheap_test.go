package memory

import (
	"net/http"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/AshwinSathian/weir/store"
)

// NFR-3, 04 §2: the bytes the store accounts track the heap its records
// hold. With a fixed charge of 256 and no header-map charge a 100-byte
// response held about 2.5 times its accounted size, so MaxBytes bounded
// nothing. The bound here is loose (heap within 0.8 to 1.25 times the
// accounted bytes) because the heap also holds map growth slack.
func TestSizeTracksHeap(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates about 300 MB")
	}
	for _, tc := range []struct{ headers, body int }{{1, 100}, {4, 100}, {8, 100}, {1, 1024}, {8, 1024}} {
		t.Run(strconv.Itoa(tc.headers)+" headers "+strconv.Itoa(tc.body)+" byte body", func(t *testing.T) {
			s, err := New(Config{MaxBytes: 8 << 30})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close() //nolint:errcheck // no snapshot
			const n = 50000
			now := time.Now()
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			for i := range n {
				h := make(http.Header, tc.headers)
				for j := range tc.headers {
					h["X-H"+strconv.Itoa(j)] = []string{"value-" + strconv.Itoa(i)}
				}
				var k store.Key
				k[0], k[1], k[2] = byte(i), byte(i>>8), byte(i>>16)
				e := &store.Entry{Kind: store.KindResponse, Status: 200, Header: h, Body: make([]byte, tc.body),
					RequestTime: now, ResponseTime: now, Expires: now.Add(time.Hour), Tags: []store.Tag{store.TagGlobal()}}
				if err := s.Set(t.Context(), k, e); err != nil {
					t.Fatal(err)
				}
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			heap := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / n //nolint:gosec // heap sizes fit
			acc := float64(s.Bytes()) / n
			if r := heap / acc; r < 0.8 || r > 1.25 {
				t.Errorf("heap %.0f B per entry, accounted %.0f B: ratio %.2f, want 0.8 to 1.25", heap, acc, r)
			}
			runtime.KeepAlive(s)
		})
	}
}
