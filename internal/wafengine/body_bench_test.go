package wafengine

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// benchBody is an ordinary event or form of about n bytes.
func benchBody(n int, form bool) (string, []byte) {
	words := strings.Fields("shirt blue large order customer street garden window paper river morning light simple number answer")
	r := rand.New(rand.NewSource(int64(n)))
	props := map[string]string{}
	for i := 0; ; i++ {
		var w []string
		for range 5 {
			w = append(w, words[r.Intn(len(words))])
		}
		props[fmt.Sprintf("field%d", i)] = strings.Join(w, " ")
		if form {
			v := url.Values{}
			for k, x := range props {
				v.Set(k, x)
			}
			if b := v.Encode(); len(b) >= n {
				return "application/x-www-form-urlencoded", []byte(b)
			}
			continue
		}
		b, _ := json.Marshal(map[string]any{"event": "pageview", "url": "https://shop.example.com/products/1", "props": props})
		if len(b) >= n {
			return "application/json", b
		}
	}
}

// BenchmarkInspectBody is the CPU one inspection of a body takes.
func BenchmarkInspectBody(b *testing.B) {
	plat := core.DefaultWAFPlatform()
	plat.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	p := *core.EffectiveWAF(plat, s, core.EnvProduction, nil)
	e := New("test", 1)
	defer e.Close()
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		b.Fatal(err, failed)
	}
	for _, c := range []struct {
		n    int
		form bool
	}{{0, false}, {300, false}, {1000, false}, {3000, false}, {8000, false}, {3000, true}} {
		name := fmt.Sprintf("json=%d", c.n)
		if c.form {
			name = fmt.Sprintf("form=%d", c.n)
		}
		ct, body := benchBody(c.n, c.form)
		if c.n == 0 {
			ct, body = "", nil
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				h := http.Header{"User-Agent": {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"}, "Accept": {"*/*"}}
				if ct != "" {
					h.Set("Content-Type", ct)
				}
				h.Set("Content-Length", fmt.Sprint(len(body)))
				v, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID, Method: "POST", URI: "/hook", Protocol: "HTTP/1.1", Host: "shop.example", ClientIP: "203.0.113.7", Headers: h, Body: body})
				if err != nil || v.Action != "allow" {
					b.Fatal(v, err)
				}
			}
		})
	}
}
