package weir_test

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
)

// modelOrigin numbers every origin call. The body of a 2xx is the call's
// number, so a served body names the exact origin response it came from.
type modelOrigin struct {
	rng   *rand.Rand
	seq   int
	priv  map[int]bool // calls whose response was private or no-store
	down  bool         // answer GETs with 503
	trace []string
}

var modelCC = []string{
	"max-age=60",
	"max-age=5, stale-if-error=300",
	"max-age=5, stale-while-revalidate=30",
	"private, max-age=60",
	"no-store",
	"max-age=0, must-revalidate",
}

func (o *modelOrigin) fetch(_ context.Context, r *weir.Request) (*weir.Response, error) {
	o.seq++
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	}
	if o.down {
		return &weir.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
	}
	cc := modelCC[o.rng.IntN(len(modelCC))]
	if strings.HasPrefix(cc, "private") || cc == "no-store" {
		o.priv[o.seq] = true
	}
	h := http.Header{"Cache-Control": {cc}, "Etag": {`"` + strconv.Itoa(o.seq) + `"`}}
	return &weir.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(strconv.Itoa(o.seq)))}, nil
}

// TestModelPurgeAndPrivacy drives random sequences of GET, POST, hard
// purges, origin outages and clock steps against one engine and checks two
// properties after every request, against a model that only records which
// origin call produced what:
//
//   - FR-PRG-3, FR-PRG-7, T-10: once a hard purge of a URL has returned, no
//     response from an origin call made before it is served for that URL,
//     fresh or stale.
//   - FR-STO-3, FR-STO-6, T-8: a response the origin marked private or
//     no-store reaches only the request whose fetch produced it.
//
// Each run is one seed; a failure prints the seed and the operations that
// led to it.
func TestModelPurgeAndPrivacy(t *testing.T) {
	const seeds, ops = 40, 250
	paths := []string{"/a", "/b", "/c"}
	for seed := range uint64(seeds) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, 0x5eed))
				o := &modelOrigin{rng: rand.New(rand.NewPCG(seed, 1)), priv: map[int]bool{}}
				e := newEngine(t, cacheCfg)
				defer closeEngine(t, e)
				purgedAt := map[string]int{} // path -> last origin call number before its latest hard purge
				fail := func(format string, args ...any) {
					t.Helper()
					t.Fatalf("seed %d: "+format+"\nops:\n%s", append([]any{seed}, append(args, strings.Join(o.trace, "\n"))...)...)
				}
				for range ops {
					p := paths[rng.IntN(len(paths))]
					switch op := rng.IntN(10); {
					case op < 5:
						o.trace = append(o.trace, "GET "+p)
						before := o.seq
						resp, err := e.Serve(t.Context(), getReq(p), weir.OriginFunc(o.fetch))
						if err != nil {
							continue // an origin error or shed: nothing was served
						}
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						synctest.Wait() // let any refresh finish before the next step
						if resp.StatusCode != http.StatusOK || len(b) == 0 {
							continue
						}
						got, err := strconv.Atoi(string(b))
						if err != nil {
							fail("GET %s: body %q is not an origin call number", p, b)
						}
						own := got > before // produced by a fetch made for this request
						if got <= purgedAt[p] {
							fail("GET %s served call %d, made before the hard purge after call %d (%+v)", p, got, purgedAt[p], resp.Cache)
						}
						if o.priv[got] && !own {
							fail("GET %s served private call %d to another request (%+v)", p, got, resp.Cache)
						}
					case op < 6:
						o.trace = append(o.trace, "POST "+p)
						req := getReq(p)
						req.Method = http.MethodPost
						if resp, err := e.Serve(t.Context(), req, weir.OriginFunc(o.fetch)); err == nil {
							resp.Body.Close()
						}
						synctest.Wait()
					case op < 7:
						o.trace = append(o.trace, "PURGE "+p)
						if err := e.Purge(t.Context(), weir.Purge{Mode: weir.PurgeHard, URLs: []string{"https://example.com" + p}}); err != nil {
							fail("Purge %s: %v", p, err)
						}
						purgedAt[p] = o.seq
					case op < 8:
						o.down = !o.down
						o.trace = append(o.trace, fmt.Sprintf("origin down=%v", o.down))
					default:
						d := time.Duration(rng.IntN(90)) * time.Second
						o.trace = append(o.trace, "sleep "+d.String())
						time.Sleep(d)
					}
				}
			})
		})
	}
}
