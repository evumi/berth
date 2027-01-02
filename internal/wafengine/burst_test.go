package wafengine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// trackerBody is what an analytics tracker posts: a small JSON document as text/plain.
func trackerBody(n int) []byte {
	s := `{"n":"pageview","u":"https://shop.example.com/products/blue-shirt?utm_source=news&utm_medium=mail","d":"shop.example.com","r":"https://www.example.org/","p":{"plan":"free","title":"Blue shirt, size M"`
	for i := 0; len(s) < n-4; i++ {
		s += fmt.Sprintf(`,"k%d":"value number %d of this event"`, i, i)
	}
	return []byte(s + "}}")
}

// TestBurstReport measures the engine behind its socket the way the edge calls it, with the
// edge's own admission and budget. It only reports; run it on a small node:
//
//	BERTH_WAF_BURST=1 GOMAXPROCS=1 GOMEMLIMIT=256MiB ./wafengine.test -test.run BurstReport -test.v
func TestBurstReport(t *testing.T) {
	if os.Getenv("BERTH_WAF_BURST") == "" {
		t.Skip("set BERTH_WAF_BURST=1")
	}
	cpus := runtime.GOMAXPROCS(0)
	slots := wafwire.Concurrency(cpus)
	if n, err := strconv.Atoi(os.Getenv("BERTH_WAF_SLOTS")); err == nil {
		slots = n
	}
	mime := "text/plain;charset=UTF-8"
	if m := os.Getenv("BERTH_WAF_MIME"); m != "" {
		mime = m
	}
	e := New("test", slots)
	p := *core.EffectiveWAF(func() core.WAFPlatform { x := core.DefaultWAFPlatform(); x.Enabled = true; return x }(), func() core.WAFSettings { x := core.DefaultWAFSettings(); x.Production.Enabled = true; return x }(), core.EnvProduction, nil)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) > 0 {
		t.Fatal(failed, err)
	}
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "w"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.Handler()}
	go srv.Serve(ln)
	defer srv.Close()
	c := wafwire.NewClient(ln.Addr().String())
	admit := make(chan struct{}, slots)
	t.Logf("cpus %d, slots %d", cpus, slots)
	for _, size := range []int{300, 1000, 3000} {
		for _, burst := range []int{1, 2, 4, 8, 16} {
			body := trackerBody(size)
			budget := 50*time.Millisecond + time.Duration((len(body)+1023)/1024)*20*time.Millisecond
			var mu sync.Mutex
			var took []time.Duration
			waitTO, runTO, busy, other := 0, 0, 0, 0
			for range 400 / burst / 4 {
				var wg sync.WaitGroup
				for range burst {
					wg.Go(func() {
						ctx, cancel := context.WithTimeout(context.Background(), budget)
						defer cancel()
						start := time.Now()
						select {
						case admit <- struct{}{}:
						case <-ctx.Done():
							mu.Lock()
							waitTO++
							mu.Unlock()
							return
						}
						defer func() { <-admit }()
						var v wafwire.Verdict
						err := c.Call(ctx, "/inspect", wafwire.Request{ProfileID: p.ID, RequestID: "r", Method: "POST", URI: "/api/event", Protocol: "HTTP/1.1", Host: "shop.example.com", ClientIP: "203.0.113.9",
							Headers: http.Header{"Content-Type": {mime}, "User-Agent": {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"}, "Accept": {"*/*"}, "Origin": {"https://shop.example.com"}}, Body: body}, &v)
						mu.Lock()
						defer mu.Unlock()
						var se *wafwire.StatusError
						switch {
						case err == nil:
							took = append(took, time.Since(start))
						case ctx.Err() != nil:
							runTO++
						case errors.As(err, &se):
							busy++
						default:
							other++
						}
					})
				}
				wg.Wait()
				time.Sleep(time.Duration(20+rand.IntN(60)) * time.Millisecond)
			}
			slices.Sort(took)
			q := func(f float64) string {
				if len(took) == 0 {
					return "-"
				}
				return took[min(int(f*float64(len(took))), len(took)-1)].Round(100 * time.Microsecond).String()
			}
			t.Logf("%s", strings.Join([]string{fmt.Sprintf("body %4d burst %2d budget %v", len(body), burst, budget), "ok " + fmt.Sprint(len(took)), "p50 " + q(.5), "p95 " + q(.95), "max " + q(1), fmt.Sprintf("timeouts: waiting %d running %d; busy %d other %d", waitTO, runTO, busy, other)}, "  "))
		}
	}
}
