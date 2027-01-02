package edge

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/wafwire"
)

// The ingress sends requests of many visitors and sites over one connection. An upload that runs
// out of time must end its connection: kept, it answered every later request as if its client had
// left, which fail-closed refuses.
func TestSlowUploadDoesNotSpoilItsConnection(t *testing.T) {
	t.Parallel()
	edge, host, _ := wafHost(t, &scriptedWAF{inspect: func(context.Context) (wafwire.Verdict, error) {
		return wafwire.Verdict{Action: "allow"}, nil
	}}, "closed")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if edge.inspectWAF(w, r, host, "r") {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(bodyReceiveTimeout + 5*time.Second))
	answers := bufio.NewReader(c)
	get := func() (*http.Response, error) {
		fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
		return http.ReadResponse(answers, nil)
	}
	if resp, err := get(); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("before: %v %v", resp, err)
	}
	fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10\r\n\r\n01234")
	time.Sleep(bodyReceiveTimeout + 300*time.Millisecond)
	fmt.Fprint(c, "56789")
	resp, err := http.ReadResponse(answers, nil)
	if err != nil || resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("the slow upload: %v %v", resp, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if next, err := get(); err == nil {
		t.Fatalf("the connection was kept and answered %d", next.StatusCode)
	}
	if !resp.Close {
		t.Fatal("the answer does not say that the connection ends")
	}
}
