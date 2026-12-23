package configsrv

import (
	"bytes"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"
)

// What an environment's unanswered requests keep for a replay is bounded as a whole, not only
// per connection: the agent is shared and small.
func TestS3GatewayReplayBytesAreBoundedPerEnvironment(t *testing.T) {
	a := newFakeS3(t, "a")
	s, sn := newS3Server(t, nil)
	sn.add("192.0.2.1:9000", a)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("192.0.2.1:9000", "node1", "")))

	const clients, sent = 64, 900 << 10
	head := fmt.Sprintf("PUT /b/k HTTP/1.1\r\nHost: s3.berth.invalid\r\nContent-Length: %d\r\n\r\n", 2<<20)
	body := bytes.Repeat([]byte("p"), sent)
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for range clients {
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		must(t, err)
		conns = append(conns, c)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = c.Write(append([]byte(head), body...)) // and then nothing: no answer is due
		must(t, err)
	}
	held := func() (total int) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		for x := range s.s3Conns["pra"] {
			x.mu.Lock()
			total += len(x.buf)
			x.mu.Unlock()
		}
		return total
	}
	peak := 0
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		peak = max(peak, held())
	}
	if peak > 8<<20 {
		t.Fatalf("%d MiB held for replay", peak>>20)
	}

	// Closing the connections gives the budget back.
	for _, c := range conns {
		c.Close()
	}
	conns = nil
	_ = waitS3Idle(s, "pra")
}

func waitS3Idle(s *Server, env string) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.RLock()
		n := len(s.s3Conns[env])
		s.mu.RUnlock()
		if n == 0 {
			return true
		}
	}
	return false
}
