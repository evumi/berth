package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"
)

func TestPickLessBusy(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name   string
		weight []int
		active []int64
		down   int // index of an unhealthy backend, -1 for none
		want   []int
	}{
		{"idle backends take turns", []int{1, 1, 1}, []int64{0, 0, 0}, -1, []int{100, 100, 100}},
		{"a difference of one keeps the turns", []int{1, 1}, []int64{1, 0}, -1, []int{150, 150}},
		{"a busy backend passes its turn on", []int{1, 1}, []int64{2, 0}, -1, []int{0, 300}},
		{"all turns go to the least busy", []int{1, 1, 1}, []int64{9, 5, 1}, -1, []int{0, 0, 300}},
		{"weights of a canary hold under load", []int{90, 10}, []int64{50, 0}, -1, []int{270, 30}},
		{"equally idle backends share the turns", []int{1, 1, 1, 1}, []int64{9, 0, 0, 0}, -1, []int{0, 100, 100, 100}},
		{"never to an unhealthy one", []int{1, 1, 1}, []int64{9, 0, 1}, 1, []int{0, 0, 300}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bs := make([]*backend, len(tc.weight))
			for i, w := range tc.weight {
				bs[i] = &backend{weight: w, unhealthy: i == tc.down}
			}
			p := newPool(bs, "/")
			got := make(map[*backend]int)
			for i, n := range tc.active {
				bs[i].load.active.Store(n)
			}
			for range 300 {
				got[p.pick(now, nil)]++
			}
			for i, b := range bs {
				if got[b] != tc.want[i] {
					t.Errorf("backend %d got %d requests, want %d", i, got[b], tc.want[i])
				}
			}
		})
	}
}

// A backend that was busy gets its normal share afterwards, not the turns it missed.
func TestPickLessBusyNoCatchUp(t *testing.T) {
	a, b := &backend{weight: 1}, &backend{weight: 1}
	p := newPool([]*backend{a, b}, "/")
	a.load.active.Store(10)
	for range 100 {
		p.pick(time.Now(), nil)
	}
	a.load.active.Store(0)
	n := 0
	for range 10 {
		if p.pick(time.Now(), nil) == a {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("recovered backend got %d of 10 requests, want 5", n)
	}
}

// A replica that fails at once has the fewest open requests, but must not attract the traffic of
// the ones that work.
func TestFastFailingBackendAttractsNoTurns(t *testing.T) {
	now := time.Now()
	broken, ok := &backend{addr: "192.0.2.1:80", weight: 1}, &backend{addr: "192.0.2.2:80", weight: 1}
	p := newPool([]*backend{broken, ok}, "/")
	tr := &poolTransport{now: func() time.Time { return now }, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status := 200
		if r.URL.Host == broken.addr {
			status = 503
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})}
	ok.load.active.Store(50)
	count := func() (n int) {
		for range 100 {
			r, _ := http.NewRequest("GET", "http://app/", nil)
			resp, err := tr.RoundTrip(r.WithContext(context.WithValue(r.Context(), poolKey{}, p)))
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode == 503 {
				n++
			}
			_ = resp.Body.Close()
		}
		return n
	}
	// At most the first turn of the healthy one is passed on before the failure is known.
	if n := count(); n > 51 {
		t.Fatalf("broken backend got %d of 100 requests, want its own turns", n)
	}
	failed := now
	now = failed.Add(-time.Hour)
	if got := p.lessBusy(now, ok, func(*backend) bool { return true }); got != broken {
		t.Fatal("a clock that went back extends the pause")
	}
	now = failed.Add(failedPause)
	if got := p.lessBusy(now, ok, func(*backend) bool { return true }); got != broken {
		t.Fatal("a backend without recent failures takes no turns")
	}
}

func TestDroppedConnectionPausesBackend(t *testing.T) {
	now := time.Now()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"EOF", context.Background(), io.EOF, true},
		{"cut answer", context.Background(), io.ErrUnexpectedEOF, true},
		{"reset", context.Background(), &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"client left", canceled, io.EOF, false},
		{"reused connection ended", context.Background(), errors.New("http: server closed idle connection"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broken, ok := &backend{addr: "192.0.2.1:80", weight: 1}, &backend{addr: "192.0.2.2:80", weight: 1}
			p := newPool([]*backend{broken, ok}, "/")
			tr := &poolTransport{now: func() time.Time { return now }, base: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err })}
			r, _ := http.NewRequest("GET", "http://app/", nil)
			if _, err := tr.RoundTrip(r.WithContext(context.WithValue(tc.ctx, poolKey{}, p))); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			ok.load.active.Store(50)
			if paused := p.lessBusy(now, ok, func(*backend) bool { return true }) == ok; paused != tc.want {
				t.Fatalf("paused = %v, want %v", paused, tc.want)
			}
		})
	}
}

type rwc struct{ io.ReadWriteCloser }

func (rwc) Close() error      { return nil }
func (rwc) CloseWrite() error { return nil }

func TestActiveRequestsAreCounted(t *testing.T) {
	b := &backend{addr: "192.0.2.1:80", weight: 1}
	p := newPool([]*backend{b}, "/")
	send := func(resp *http.Response, err error) (*http.Response, error) {
		tr := &poolTransport{now: time.Now, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if n := b.load.active.Load(); n != 1 {
				t.Errorf("active while sending = %d", n)
			}
			return resp, err
		})}
		r, _ := http.NewRequest("GET", "http://app/", nil)
		return tr.RoundTrip(r.WithContext(context.WithValue(r.Context(), poolKey{}, p)))
	}
	if _, err := send(nil, io.ErrUnexpectedEOF); err == nil || b.load.active.Load() != 0 {
		t.Fatalf("after an error: active %d, err %v", b.load.active.Load(), err)
	}
	resp, err := send(&http.Response{StatusCode: 200, Body: http.NoBody}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The count follows the backend into the pool a deployment replaces this one with.
	next := newPool([]*backend{{addr: b.addr, weight: 1}}, "/other")
	next.inherit(p)
	if n := next.backends[0].load.active.Load(); n != 1 {
		t.Fatalf("inherited active = %d", n)
	}
	_ = resp.Body.Close()
	_ = resp.Body.Close()
	if n := next.backends[0].load.active.Load(); n != 0 {
		t.Fatalf("active after close = %d", n)
	}
	// Established streams are mostly idle: counting them would send all other requests to a
	// replica that has none yet.
	resp, err = send(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: http.NoBody}, nil)
	if err != nil || b.load.active.Load() != 0 {
		t.Fatalf("event stream: active %d, err %v", b.load.active.Load(), err)
	}
	_ = resp.Body.Close()
	resp, err = send(&http.Response{StatusCode: 101, Body: rwc{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// ReverseProxy writes to the body of an upgraded connection and half-closes it.
	if _, ok := resp.Body.(interface {
		io.ReadWriteCloser
		CloseWrite() error
	}); !ok {
		t.Fatal("an upgraded connection lost its writer or half-close")
	}
	_ = resp.Body.Close()
	if n := b.load.active.Load(); n != 0 {
		t.Fatalf("active after the connection = %d", n)
	}
}
