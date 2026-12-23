package edge

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// latencySamples returns the slowest recorded bucket bound and the sample count of the
// fixture's service.
func latencySamples(f *fixture) (slowestMS int32, n uint64) {
	m, _, _, bounds := f.edge.LatencySnapshot()
	for _, s := range m {
		for i, c := range s.LatencyBuckets {
			if c > 0 {
				slowestMS = max(slowestMS, bounds[i])
			}
		}
		n += s.SampleCount
	}
	return slowestMS, n
}

// A WebSocket or an event stream lives as long as the visitor stays: its latency is the time
// to the app's answer, or the P95 autoscaling signal would read the connection's lifetime.
func TestStreamLatencyIsTimeToResponse(t *testing.T) {
	const lifetime = 20 * time.Second
	for _, tc := range []struct {
		name, path, extra string
	}{
		{"websocket", "/ws", "Upgrade: websocket\r\nConnection: Upgrade\r\n"},
		{"event stream", "/sse", "Connection: close\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ws" {
					conn, brw, err := http.NewResponseController(w).Hijack()
					if err != nil {
						return
					}
					defer conn.Close()
					_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
					_ = brw.Flush()
					<-release
					return
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, "data: one\n\n")
				_ = http.NewResponseController(w).Flush()
				<-release
			})
			f := newFixture(t, app, func(h *agentpb.EdgeHost) { h.Protected, h.Toolbar = false, false })
			conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", tc.path, host, tc.extra)
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp
			f.advance(lifetime)
			close(release)
			_, _ = io.Copy(io.Discard, br)
			conn.Close()
			deadline := time.Now().Add(3 * time.Second)
			for {
				m, _, _, _ := f.edge.LatencySnapshot()
				if len(m) == 1 && m[0].CurrentInFlight == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request never finished")
				}
				time.Sleep(10 * time.Millisecond)
			}
			slowest, n := latencySamples(f)
			// The window is 30 s, so a sample taken at the response is still in it.
			if n != 1 || slowest > 1 {
				t.Fatalf("samples = %d, slowest bucket = %d ms; want one sample in the 1 ms bucket", n, slowest)
			}
		})
	}
}
