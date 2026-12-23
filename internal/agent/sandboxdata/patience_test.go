package sandboxdata

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/sandboxtoken"
)

// streamBackend reports how each transfer ended.
type streamBackend struct {
	*fakeBackend
	finish time.Duration // work left in the sandbox after the last byte of an upload
	ended  chan error
}

func (b *streamBackend) StreamWriteFile(ctx context.Context, _, _, _ string, _ int, _ bool, _ int64, src io.Reader) (int64, error) {
	n, err := io.Copy(io.Discard, src)
	if err != nil {
		err = fmt.Errorf("invalid gzip stream: %v", err) // the cause is lost, as in the archive path
	}
	if err == nil && b.finish > 0 {
		select {
		case <-time.After(b.finish):
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	b.ended <- err
	return n, err
}

func (b *streamBackend) StreamReadFile(_ context.Context, _, _, _ string, _ bool, _ int64, dst io.Writer) (int64, error) {
	var n int64
	chunk := make([]byte, 1<<20)
	for range 256 {
		w, err := dst.Write(chunk)
		if n += int64(w); err != nil {
			b.ended <- err
			return n, err
		}
	}
	b.ended <- nil
	return n, nil
}

// A stalled client used to hold a transfer slot of the node until its token expired.
func TestTransfersDoNotWaitForeverForTheirClient(t *testing.T) {
	oldPatience, oldRate := transferPatience, transferMinRate
	transferPatience, transferMinRate = 150*time.Millisecond, 1<<20
	t.Cleanup(func() { transferPatience, transferMinRate = oldPatience, oldRate })

	kr, err := sandboxtoken.NewEphemeralKeyRing()
	if err != nil {
		t.Fatal(err)
	}
	b := &streamBackend{fakeBackend: &fakeBackend{files: map[string][]byte{}}, ended: make(chan error, 1)}
	srv := New("nod_1", b, nil)
	srv.SyncAuth(kr.PublicKeys(), nil, nil)
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	now := time.Now()
	tok, err := sandboxtoken.Sign(kr.Signer(), sandboxtoken.Claims{Org: "org_a", Sandbox: "sbx_1", Node: "nod_1", Epoch: 1, JTI: "bst_1",
		Capabilities: []string{sandboxtoken.CapFilesRead, sandboxtoken.CapFilesWrite}, IAT: now.Unix(), Exp: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T, method string, length int) net.Conn {
		c, err := net.Dial("tcp", hs.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprintf(c, "%s /v1/n/nod_1/sandboxes/sbx_1/files/stream?path=/home/user/x HTTP/1.1\r\nHost: n\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", method, tok, length)
		return c
	}
	ended := func(t *testing.T) error {
		select {
		case err := <-b.ended:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("the transfer still holds its slot")
			return nil
		}
	}

	t.Run("an upload that stops", func(t *testing.T) {
		c := open(t, "PUT", 1000)
		fmt.Fprint(c, "only the start")
		if err := ended(t); err == nil {
			t.Fatal("a cut upload must not look complete")
		}
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || res.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("answer %v, %v", res, err)
		}
	})
	t.Run("a slow upload that keeps its pace", func(t *testing.T) {
		c := open(t, "PUT", 8*256<<10)
		for range 8 { // 400 ms in all: longer than the patience for an idle client
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(c, strings.Repeat("x", 256<<10))
		}
		if err := ended(t); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the sandbox may take longer than the client", func(t *testing.T) {
		b.finish = 3 * transferPatience
		defer func() { b.finish = 0 }()
		c := open(t, "PUT", 4)
		fmt.Fprint(c, "done")
		if err := ended(t); err != nil {
			t.Fatalf("cut while the sandbox finished the write: %v", err)
		}
		if res, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("answer %v, %v", res, err)
		}
	})
	t.Run("a download nobody reads", func(t *testing.T) {
		open(t, "GET", 0)
		if err := ended(t); err == nil {
			t.Fatal("256 MiB went to a client that reads nothing")
		}
	})
}

// queueBackend holds every upload until open is closed, as when all transfer slots are taken.
type queueBackend struct {
	*fakeBackend
	waiting chan struct{}
	open    chan struct{}
}

func (b *queueBackend) StreamWriteFile(context.Context, string, string, string, int, bool, int64, io.Reader) (int64, error) {
	b.waiting <- struct{}{}
	<-b.open
	return 0, nil
}

func TestWaitingTransfersLeaveRoomForOthers(t *testing.T) {
	kr, err := sandboxtoken.NewEphemeralKeyRing()
	if err != nil {
		t.Fatal(err)
	}
	b := &queueBackend{fakeBackend: &fakeBackend{files: map[string][]byte{}}, waiting: make(chan struct{}, 2*maxTransfers), open: make(chan struct{})}
	srv := New("nod_1", b, nil)
	srv.SyncAuth(kr.PublicKeys(), nil, nil)
	h := srv.Handler()
	call := func(org, method, path string) *httptest.ResponseRecorder {
		now := time.Now()
		tok, err := sandboxtoken.Sign(kr.Signer(), sandboxtoken.Claims{Org: org, Sandbox: "sbx_" + org, Node: "nod_1", Epoch: 1, JTI: "bst_" + org,
			Capabilities: []string{sandboxtoken.CapFilesWrite, sandboxtoken.CapExec}, IAT: now.Unix(), Exp: now.Add(time.Hour).Unix()})
		if err != nil {
			t.Error(err)
		}
		req := httptest.NewRequest(method, "/v1/n/nod_1/sandboxes/sbx_"+org+path, strings.NewReader(`{"cmd":"true"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var uploads sync.WaitGroup
	upload := func(org string) {
		uploads.Go(func() {
			if rec := call(org, "PUT", "/files/stream?path=/home/user/x"); rec.Code != http.StatusOK {
				t.Errorf("upload of %s: %d %s", org, rec.Code, rec.Body)
			}
		})
		select {
		case <-b.waiting:
		case <-time.After(5 * time.Second):
			t.Fatalf("an upload of %s was turned away", org)
		}
	}
	refused := func(org string) {
		t.Helper()
		code := make(chan int, 1)
		go func() { code <- call(org, "PUT", "/files/stream?path=/home/user/x").Code }()
		select {
		case c := <-code:
			if c != http.StatusTooManyRequests {
				t.Errorf("one more upload of %s: %d", org, c)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("one more upload of %s was let in", org)
		}
	}
	for range maxOrgTransfers {
		upload("a")
	}
	refused("a")
	for range maxTransfers - maxOrgTransfers {
		upload("b")
	}
	refused("c")
	for _, org := range []string{"a", "c"} {
		if rec := call(org, "POST", "/exec"); rec.Code != http.StatusOK {
			t.Fatalf("exec of %s behind waiting uploads: %d %s", org, rec.Code, rec.Body)
		}
	}
	close(b.open)
	uploads.Wait()
	if srv.transfers != 0 || len(srv.orgTransfers) != 0 {
		t.Fatalf("still counted: %d, %v", srv.transfers, srv.orgTransfers)
	}
}

// Regression test: a fast multi-hundred-MiB burst must never grant hours of stall tolerance.
func TestFastBurstDoesNotGrantHoursOfStallTolerance(t *testing.T) {
	t.Run("unit bucket caps deadline at transferPatience after 512MiB and 1GiB bursts", func(t *testing.T) {
		var p patience
		for _, burst := range []int{512 << 20, 1 << 30} {
			p.add(time.Now(), burst)
			rem := time.Until(p.deadline())
			if rem > transferPatience {
				t.Fatalf("after %d byte burst: remaining patience = %s, want <= %s", burst, rem, transferPatience)
			}
			if p.used != 0 {
				t.Fatalf("after %d byte burst: used = %s, want 0", burst, p.used)
			}
		}
		// Partial stall consumes bucket; another burst refills to 0 (not negative).
		p.add(time.Now().Add(-20*time.Second), 0)
		if p.used < 19*time.Second {
			t.Fatalf("expected ~20s used after stall, got %s", p.used)
		}
		p.add(time.Now(), 512<<20)
		if p.used != 0 || time.Until(p.deadline()) > transferPatience {
			t.Fatalf("refill exceeded cap: used=%s rem=%s", p.used, time.Until(p.deadline()))
		}
	})

	t.Run("upload stalling after fast burst times out within transferPatience", func(t *testing.T) {
		oldPatience, oldRate := transferPatience, transferMinRate
		transferPatience, transferMinRate = 150*time.Millisecond, 64<<10 // 4 MiB burst would earn 64s if uncapped
		t.Cleanup(func() { transferPatience, transferMinRate = oldPatience, oldRate })

		kr, err := sandboxtoken.NewEphemeralKeyRing()
		if err != nil {
			t.Fatal(err)
		}
		b := &streamBackend{fakeBackend: &fakeBackend{files: map[string][]byte{}}, ended: make(chan error, 1)}
		srv := New("nod_1", b, nil)
		srv.SyncAuth(kr.PublicKeys(), nil, nil)
		hs := httptest.NewServer(srv.Handler())
		defer hs.Close()

		now := time.Now()
		tok, err := sandboxtoken.Sign(kr.Signer(), sandboxtoken.Claims{
			Org: "org_a", Sandbox: "sbx_1", Node: "nod_1", Epoch: 1, JTI: "bst_burst",
			Capabilities: []string{sandboxtoken.CapFilesWrite}, IAT: now.Unix(), Exp: now.Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		const burstSize = 4 << 20
		c, err := net.Dial("tcp", hs.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprintf(c, "PUT /v1/n/nod_1/sandboxes/sbx_1/files/stream?path=/home/user/x HTTP/1.1\r\nHost: n\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", tok, burstSize+1000)
		if _, err := c.Write(make([]byte, burstSize)); err != nil {
			t.Fatal(err)
		}
		// Now stall before sending the final 1000 bytes: must abort promptly (~150ms), NOT 64s.
		stallStart := time.Now()
		select {
		case err := <-b.ended:
			if err == nil {
				t.Fatal("stalled upload after burst must fail")
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("upload stalled %s after burst without timing out (patience cap broken)", time.Since(stallStart))
		}
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || res.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("answer = (%v, %v), want 408 Request Timeout", res, err)
		}
	})
}
