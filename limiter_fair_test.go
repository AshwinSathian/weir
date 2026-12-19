package weir_test

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AshwinSathian/weir"
)

// FR-LIM-3, T-11, CON-3: four cache-busting floods against a slow origin
// held every origin slot and all 8192 queue places at the defaults, and a
// request for a fifth path was shed at once. It must now wait its turn and
// be served when the first flooded fetch ends.
func TestFourFloodsDoNotStarveAFifthPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := weir.OriginFunc(func(ctx context.Context, r *weir.Request) (*weir.Response, error) {
			if r.Path != "/legit" {
				select {
				case <-time.After(3 * time.Second):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return &weir.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"max-age=60"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		e := newEngine(t, cacheCfg)
		defer closeEngine(t, e)
		ctx, cancel := context.WithCancel(t.Context())
		for _, p := range []string{"/a", "/b", "/c", "/d"} {
			for i := range 2100 {
				r := getReq(p)
				r.RawQuery = "cb=" + strconv.Itoa(i)
				serveAsync(ctx, e, r, o)
			}
		}
		synctest.Wait()
		start := time.Now()
		resp, err := e.Serve(t.Context(), getReq("/legit"), o)
		if err != nil {
			t.Fatalf("fifth path: %v after %v", err, time.Since(start))
		}
		resp.Body.Close()
		cancel()
		synctest.Wait()
	})
}
