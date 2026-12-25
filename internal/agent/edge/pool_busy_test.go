package edge

import (
	"context"
	"io"
	"net/http"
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
				bs[i].active.Store(n)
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
	a.active.Store(10)
	for range 100 {
		p.pick(time.Now(), nil)
	}
	a.active.Store(0)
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

type rwc struct{ io.ReadWriteCloser }

func (rwc) Write(p []byte) (int, error) { return len(p), nil }
func (rwc) Close() error                { return nil }

func TestActiveRequestsAreCounted(t *testing.T) {
	b := &backend{addr: "192.0.2.1:80", weight: 1}
	p := newPool([]*backend{b}, "/")
	send := func(resp *http.Response, err error) (*http.Response, error) {
		tr := &poolTransport{now: time.Now, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if n := b.active.Load(); n != 1 {
				t.Errorf("active while sending = %d", n)
			}
			return resp, err
		})}
		r, _ := http.NewRequest("GET", "http://app/", nil)
		return tr.RoundTrip(r.WithContext(context.WithValue(r.Context(), poolKey{}, p)))
	}
	if _, err := send(nil, io.ErrUnexpectedEOF); err == nil || b.active.Load() != 0 {
		t.Fatalf("after an error: active %d, err %v", b.active.Load(), err)
	}
	resp, err := send(&http.Response{StatusCode: 200, Body: http.NoBody}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The count follows the backend into the pool a deployment replaces this one with.
	next := newPool([]*backend{{addr: b.addr, weight: 1}}, "/other")
	next.inherit(p)
	if n := next.backends[0].active.Load(); n != 1 {
		t.Fatalf("inherited active = %d", n)
	}
	_ = resp.Body.Close()
	_ = resp.Body.Close()
	if n := next.backends[0].active.Load(); n != 0 {
		t.Fatalf("active after close = %d", n)
	}
	// ReverseProxy writes to the body of an upgraded connection.
	resp, err = send(&http.Response{StatusCode: 101, Body: rwc{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.Body.(io.ReadWriteCloser); !ok {
		t.Fatal("an upgraded connection lost its writer")
	}
	_ = resp.Body.Close()
	if n := b.active.Load(); n != 0 {
		t.Fatalf("active after the connection = %d", n)
	}
}
