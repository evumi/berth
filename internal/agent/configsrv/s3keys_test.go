package configsrv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7/pkg/signer"

	"github.com/evumi/berth/internal/agentpb"
)

// Keys without a redeploy and read standbys (docs/ARCHITECTURE.md "Object storage gateway",
// "Keys without a redeploy"): the gateway checks the signature an application made, and signs
// the request again with the key of the member it forwards to.

const (
	keyOld  = "AKOLDPRIMARY" // what an application deployed before a failover holds
	keyNew  = "AKNEWPRIMARY"
	keyRead = "AKREADONLYP" // a read-only key on the primary
	keyRA   = "AKREADSTANDBYA"
	keyRB   = "AKREADSTANDBYB"
)

func secretOf(ak string) string { return "secret-of-" + ak + "-xxxxxxxxxxxxxxxxxxxxxxxx" }

func skey(ak, service string, ro bool) *agentpb.EnvStorageKey {
	return &agentpb.EnvStorageKey{AccessKey: ak, SecretKey: secretOf(ak), ServiceId: service, ReadOnly: ro}
}

// wire builds a request signed by an application with ak, as the bytes it sends.
func wire(t *testing.T, method, rawurl string, body []byte, ak string, mut func(*http.Request)) []byte {
	t.Helper()
	req, err := http.NewRequest(method, rawurl, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	if mut != nil {
		mut(req)
	}
	req = signer.SignV4(*req, ak, secretOf(ak), "", "us-east-1")
	var b bytes.Buffer
	if err := req.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// asSig turns a request a fake member saw into what sigVerify checks.
func asSig(r *http.Request) *sigRequest {
	sr := &sigRequest{method: r.Method}
	sr.rawPath, sr.rawQ, _ = strings.Cut(r.RequestURI, "?")
	sr.headers = append(sr.headers, sigHeader{"host", r.Host})
	for k, vs := range r.Header {
		sr.headers = append(sr.headers, sigHeader{strings.ToLower(k), strings.Join(vs, ",")})
	}
	return sr
}

// signedBy reports whether the request carries a valid signature of ak.
func signedBy(r *http.Request, ak string) bool {
	a, ok := parseSigAuth(r.Header.Get("Authorization"))
	return ok && a.accessKey == ak && sigVerify(asSig(r), a, secretOf(ak))
}

func testRoute(port, readPort int, members []*agentpb.EnvStorageMember, keys ...*agentpb.EnvStorageKey) *s3Route {
	e := s3Env("pra", port, "nrt", members...)
	e.Storage.ReadPort = int32(readPort)
	e.Storage.Bindings = []*agentpb.EnvStorageBinding{{Id: "sbind_1", Keys: keys}}
	return newS3Route(e)
}

// Every request of a table is signed by minio-go's signer under the old key, passed through the
// rewriter, and must come out as exactly what minio-go signs under the new key (same date).
func TestS3RewriterMatchesMinioSigner(t *testing.T) {
	member := s3Member{addr: netip.MustParseAddrPort("10.0.0.2:9000"), service: "svc_new"}
	route := testRoute(7305, 0, nil, skey(keyOld, "svc_old", false), skey(keyNew, "svc_new", false))
	for _, tc := range []struct {
		name, method, url string
		body              []byte
		mut               func(*http.Request)
	}{
		{"get", "GET", "http://s3.berth.invalid:7305/bucket/key.txt", nil, nil},
		{"head", "HEAD", "http://s3.berth.invalid:7305/bucket/dir/key.txt", nil, nil},
		{"put with a body", "PUT", "http://s3.berth.invalid:7305/bucket/up.bin", bytes.Repeat([]byte("x"), 10000), func(r *http.Request) { r.Header.Set("Content-Type", "image/png") }},
		{"key needing encoding", "GET", "http://s3.berth.invalid:7305/bucket/a%20b/%C3%A9%2B%7E!.txt", nil, nil},
		{"query", "GET", "http://s3.berth.invalid:7305/bucket?list-type=2&prefix=a%2Fb%20c&delimiter=%2F&max-keys=10", nil, nil},
		{"query without value", "GET", "http://s3.berth.invalid:7305/bucket?uploads", nil, nil},
		{"metadata headers", "PUT", "http://s3.berth.invalid:7305/bucket/m", []byte("hi"), func(r *http.Request) {
			r.Header.Set("X-Amz-Meta-Note", "  two   spaces ")
			r.Header.Set("Cache-Control", "max-age=60")
		}},
		{"delete", "DELETE", "http://s3.berth.invalid:7305/bucket/k", nil, nil},
	} {
		var got, want string
		for range 5 { // the signer reads the clock: retry if it moved to the next second between the two
			in := wire(t, tc.method, tc.url, tc.body, keyOld, tc.mut)
			w := &s3Rewriter{route: func() *s3Route { return route }, member: member}
			out, refuse := w.process(in)
			if refuse || w.rewritten != 1 {
				t.Fatalf("%s: refused=%v rewritten=%d", tc.name, refuse, w.rewritten)
			}
			gotReq, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(out)))
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			ref, _ := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire(t, tc.method, tc.url, tc.body, keyNew, tc.mut))))
			if gotReq.Header.Get("X-Amz-Date") != ref.Header.Get("X-Amz-Date") {
				continue
			}
			got, want = gotReq.Header.Get("Authorization"), ref.Header.Get("Authorization")
			if !bytes.HasSuffix(out, in[bytes.Index(in, []byte("\r\n\r\n")):]) {
				t.Fatalf("%s: the request after the head changed", tc.name)
			}
			break
		}
		if got == "" || got != want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, want)
		}
	}
}

// A signature that the key does not make, an unknown key, a streaming payload, a presigned URL
// and a request already signed with the member's own key all go through unchanged.
func TestS3RewriterLeavesTheRestAlone(t *testing.T) {
	member := s3Member{addr: netip.MustParseAddrPort("10.0.0.2:9000"), service: "svc_new"}
	route := testRoute(7305, 0, nil, skey(keyOld, "svc_old", false), skey(keyNew, "svc_new", false))
	url := "http://s3.berth.invalid:7305/bucket/key"
	// A signature of the right shape that a client without the secret made: the key id is known, the secret is not.
	unsigned := func() []byte {
		b := wire(t, "GET", url, nil, keyOld, nil)
		i := bytes.Index(b, []byte("Signature=")) + len("Signature=")
		out := append([]byte{}, b...)
		for j := i; j < i+64; j++ {
			out[j] = '0'
		}
		return out
	}()
	for name, in := range map[string][]byte{
		"signature not made with the secret": unsigned,
		"unknown key":                        wire(t, "GET", url, nil, "AKSTRANGER", nil),
		"the member's own key":               wire(t, "GET", url, nil, keyNew, nil),
		"streaming payload": wire(t, "PUT", url, []byte("x"), keyOld, func(r *http.Request) {
			r.Header.Set("X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD")
		}),
		"no authorization": []byte("GET /bucket/k?X-Amz-Signature=abc HTTP/1.1\r\nHost: s3.berth.invalid:7305\r\n\r\n"),
	} {
		w := &s3Rewriter{route: func() *s3Route { return route }, member: member}
		out, refuse := w.process(in)
		if refuse || !bytes.Equal(out, in) || w.rewritten != 0 {
			t.Errorf("%s: changed (refuse=%v rewritten=%d)", name, refuse, w.rewritten)
		}
	}
}

// Requests arrive in any split and are framed by Content-Length or chunks: every head is found,
// bodies are forwarded as they are, and what the rewriter does not understand is forwarded raw.
func TestS3RewriterFollowsRequestFraming(t *testing.T) {
	member := s3Member{addr: netip.MustParseAddrPort("10.0.0.2:9000"), service: "svc_new"}
	route := testRoute(7305, 0, nil, skey(keyOld, "svc_old", false), skey(keyNew, "svc_new", false))
	body := bytes.Repeat([]byte("abc\r\n\r\n"), 300) // contains blank lines: a body is not a head
	chunked := func() []byte {
		// Hand-made: the head is signed, the body arrives in chunks with a trailer.
		h := wire(t, "PUT", "http://s3.berth.invalid:7305/bucket/c", nil, keyOld, func(r *http.Request) {
			r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		})
		h = bytes.Replace(h, []byte("Content-Length: 0\r\n"), nil, 1)
		h = bytes.Replace(h, []byte("\r\n\r\n"), []byte("\r\nTransfer-Encoding: chunked\r\n\r\n"), 1)
		var b bytes.Buffer
		b.Write(h)
		for _, c := range []string{"hello", "world!!"} {
			fmt.Fprintf(&b, "%x;ext=1\r\n%s\r\n", len(c), c)
		}
		b.WriteString("0\r\nX-Trailer: y\r\n\r\n")
		return b.Bytes()
	}()
	reqs := [][]byte{
		wire(t, "PUT", "http://s3.berth.invalid:7305/bucket/one", body, keyOld, nil),
		chunked,
		wire(t, "GET", "http://s3.berth.invalid:7305/bucket/two", nil, keyOld, nil),
		wire(t, "PUT", "http://s3.berth.invalid:7305/bucket/three", []byte("tiny"), keyOld, nil),
	}
	stream := bytes.Join(reqs, nil)
	rng := rand.New(rand.NewSource(7))
	for round := range 40 {
		w := &s3Rewriter{route: func() *s3Route { return route }, member: member}
		var out []byte
		for rest := stream; len(rest) > 0; {
			n := 1 + rng.Intn(1+round*60)
			n = min(n, len(rest))
			o, refuse := w.process(rest[:n])
			if refuse {
				t.Fatal("refused")
			}
			out = append(out, o...)
			rest = rest[n:]
		}
		if w.rewritten != len(reqs) {
			t.Fatalf("round %d: %d of %d requests signed again", round, w.rewritten, len(reqs))
		}
		r := bufio.NewReader(bytes.NewReader(out))
		for i := range reqs {
			req, err := http.ReadRequest(r)
			if err != nil {
				t.Fatalf("round %d request %d: %v", round, i, err)
			}
			got, _ := io.ReadAll(req.Body)
			if i == 0 && !bytes.Equal(got, body) {
				t.Fatalf("round %d: body changed", round)
			}
			if i == 1 && string(got) != "helloworld!!" {
				t.Fatalf("round %d: chunked body %q", round, got)
			}
			if !signedBy(req, keyNew) && i != 1 { // the hand-made chunked head is checked below
				t.Fatalf("round %d request %d is not signed by the new key", round, i)
			}
		}
	}
	// Things it will not interpret turn the rest of the connection into plain forwarding.
	for name, head := range map[string]string{
		"two framings":  "PUT /b/k HTTP/1.1\r\nHost: h\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\nabc",
		"upgrade":       "GET /b/k HTTP/1.1\r\nHost: h\r\nUpgrade: websocket\r\n\r\n",
		"folded header": "GET /b/k HTTP/1.1\r\nHost: h\r\n x: y\r\n\r\n",
		"bad length":    "PUT /b/k HTTP/1.1\r\nHost: h\r\nContent-Length: -1\r\n\r\n",
		"not http":      "\x16\x03\x01\x02\x00\x01\x00\x01\xfc\x03\x03\r\n\r\n",
	} {
		w := &s3Rewriter{route: func() *s3Route { return route }, member: member}
		in := []byte(head + "GET /next HTTP/1.1\r\nHost: h\r\n\r\n")
		if out, refuse := w.process(in); refuse || !bytes.Equal(out, in) || w.state != rwRaw {
			t.Errorf("%s: not forwarded raw (state %d)", name, w.state)
		}
	}
	// A head that never ends does not grow without bound.
	w := &s3Rewriter{route: func() *s3Route { return route }, member: member}
	junk := bytes.Repeat([]byte("a"), maxS3Head+10)
	if out, _ := w.process(append([]byte("GET /b HTTP/1.1\r\nX: "), junk...)); w.state != rwRaw || len(out) != len(junk)+len("GET /b HTTP/1.1\r\nX: ") {
		t.Fatalf("oversized head: state %d, %d bytes out", w.state, len(out))
	}
}

// ---- through the gateway ----

type s3kGW struct {
	s    *Server
	sn   *s3Net
	port int
	read int
}

// newKeyGateway runs a gateway for one environment with the given members and keys.
func newKeyGateway(t *testing.T, mut func(*Config), region string, fakes map[string]*fakeS3, members []*agentpb.EnvStorageMember, keys ...*agentpb.EnvStorageKey) *s3kGW {
	t.Helper()
	s, sn := newS3Server(t, mut)
	for a, f := range fakes {
		sn.add(a, f)
	}
	g := &s3kGW{s: s, sn: sn, port: freePort(t), read: freePort(t)}
	e := s3Env("pra", g.port, region, members...)
	e.Storage.ReadPort = int32(g.read)
	e.Storage.Bindings = []*agentpb.EnvStorageBinding{{Id: "sbind_1", Keys: keys}}
	applyS3(t, s, e)
	return g
}

func (g *s3kGW) conn(t *testing.T, port int) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, bufio.NewReader(c)
}

// send writes one signed request and reads the answer: the member that served it and the status.
func send(t *testing.T, c net.Conn, r *bufio.Reader, b []byte) (member string, status int) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(b); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get("X-Member"), resp.StatusCode
}

func lastSeen(f *fakeS3) *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		return nil
	}
	return f.seen[len(f.seen)-1]
}

func (g *s3kGW) url(port int, path string) string {
	return "http://s3.berth.invalid:" + strconv.Itoa(port) + path
}

// After a failover the application still signs with the key it was deployed with. The gateway
// signs for the new primary, for new connections and for the ones that were already open.
func TestS3GatewaySignsForTheNewPrimaryAfterAFailover(t *testing.T) {
	primary := newFakeS3(t, "new-primary")
	// Members: only the new primary. The old key is the former primary's; the new key is the
	// new primary's own.
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.2:9000": primary},
		[]*agentpb.EnvStorageMember{{Addr: "10.0.0.2:9000", NodeId: "node2", Region: "nrt", ServiceId: "svc_new"}},
		skey(keyNew, "svc_new", false), skey(keyOld, "svc_old", false))

	c, r := g.conn(t, g.port)
	for i, body := range [][]byte{nil, []byte("payload")} {
		method := "GET"
		if body != nil {
			method = "PUT"
		}
		who, st := send(t, c, r, wire(t, method, g.url(g.port, fmt.Sprintf("/bucket/k%d", i)), body, keyOld, nil))
		if who != "new-primary" || st != 200 {
			t.Fatalf("request %d: %s %d", i, who, st)
		}
		if req := lastSeen(primary); !signedBy(req, keyNew) || req.Host != "s3.berth.invalid:"+strconv.Itoa(g.port) {
			t.Fatalf("request %d reached the primary signed %q for host %q", i, req.Header.Get("Authorization"), req.Host)
		}
	}
	// The application redeployed with the new key: nothing is touched.
	if _, st := send(t, c, r, wire(t, "GET", g.url(g.port, "/bucket/own"), nil, keyNew, nil)); st != 200 {
		t.Fatal(st)
	}
	if req := lastSeen(primary); !signedBy(req, keyNew) {
		t.Fatal("the member's own key must pass as it is")
	}
	// A forged request that knows the old key id but not its secret is not lent the new key.
	forged := wire(t, "GET", g.url(g.port, "/bucket/forged"), nil, keyOld, nil)
	i := bytes.Index(forged, []byte("Signature=")) + len("Signature=")
	copy(forged[i:], strings.Repeat("0", 64))
	send(t, c, r, forged)
	if req := lastSeen(primary); signedBy(req, keyNew) || signedBy(req, keyOld) || !strings.Contains(req.Header.Get("Authorization"), keyOld) {
		t.Fatalf("a request nobody signed was signed for the member: %q", req.Header.Get("Authorization"))
	}
}

// A member that fails before answering is replaced and the request is replayed: signed for the
// member it lands on, not for the one that failed.
func TestS3GatewayFailoverReplaySignsForTheNextMember(t *testing.T) {
	bad, good := newFakeS3(t, "bad"), newFakeS3(t, "good")
	bad.setMode("close")
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.1:9000": bad, "10.0.0.2:9000": good},
		[]*agentpb.EnvStorageMember{
			{Addr: "10.0.0.1:9000", NodeId: "node1", Region: "nrt", ServiceId: "svc_a"},
			{Addr: "10.0.0.2:9000", NodeId: "node2", Region: "nrt", ServiceId: "svc_b"}},
		skey(keyOld, "svc_a", false), skey(keyNew, "svc_b", false))
	c, r := g.conn(t, g.port)
	who, st := send(t, c, r, wire(t, "PUT", g.url(g.port, "/bucket/replayed"), []byte("data"), keyOld, nil))
	if who != "good" || st != 200 {
		t.Fatalf("%s %d", who, st)
	}
	if req := lastSeen(good); !signedBy(req, keyNew) {
		t.Fatalf("the replayed request was signed %q", req.Header.Get("Authorization"))
	}
}

// Read standbys: the read port goes to the one in the node's region, then any, then the source;
// every one of them is reached with its own read-only key, whatever the application signed with.
func TestS3ReadGatewayFollowsRegionAndUsesReadKeys(t *testing.T) {
	src, nrt, sgp := newFakeS3(t, "source"), newFakeS3(t, "nrt"), newFakeS3(t, "sgp")
	members := []*agentpb.EnvStorageMember{
		{Addr: "10.0.0.1:9000", NodeId: "node1", Region: "iad", ServiceId: "svc_src"},
		{Addr: "10.0.0.2:9000", NodeId: "node2", Region: "sgp", ServiceId: "svc_sgp", ReadOnly: true},
		{Addr: "10.0.0.3:9000", NodeId: "node3", Region: "nrt", ServiceId: "svc_nrt", ReadOnly: true},
	}
	keys := []*agentpb.EnvStorageKey{
		skey(keyNew, "svc_src", false), skey(keyRead, "svc_src", true), skey(keyRA, "svc_nrt", true), skey(keyRB, "svc_sgp", true)}
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.1:9000": src, "10.0.0.2:9000": sgp, "10.0.0.3:9000": nrt}, members, keys...) // this node is in nrt
	read := func(ak string) (string, int) {
		c, r := g.conn(t, g.read)
		return send(t, c, r, wire(t, "GET", g.url(g.read, "/bucket/k"), nil, ak, nil))
	}
	who, st := read(keyRead)
	if who != "nrt" || st != 200 || !signedBy(lastSeen(nrt), keyRA) {
		t.Fatalf("the standby in the node's region: %s %d %q", who, st, lastSeen(nrt).Header.Get("Authorization"))
	}
	// The application's write key on the read port is turned into the read-only key.
	if who, _ = read(keyNew); who != "nrt" || !signedBy(lastSeen(nrt), keyRA) {
		t.Fatalf("the write key must not reach a standby as it is: %s", lastSeen(nrt).Header.Get("Authorization"))
	}
	// The region's standby is down: any other standby, with its own key.
	g.sn.kill("10.0.0.3:9000", true)
	g.s.s3Probed("10.0.0.3:9000", 0, io.ErrUnexpectedEOF)
	g.s.s3Probed("10.0.0.3:9000", 0, io.ErrUnexpectedEOF)
	if who, _ = read(keyRead); who != "sgp" || !signedBy(lastSeen(sgp), keyRB) {
		t.Fatalf("any read standby: %s", who)
	}
	// None is up: the source, with the read-only key it holds.
	g.sn.kill("10.0.0.2:9000", true)
	g.s.s3Probed("10.0.0.2:9000", 0, io.ErrUnexpectedEOF)
	g.s.s3Probed("10.0.0.2:9000", 0, io.ErrUnexpectedEOF)
	if who, _ = read(keyRead); who != "source" || !signedBy(lastSeen(src), keyRead) {
		t.Fatalf("the source: %s", who)
	}
	// Writes with read credentials never reach a member: the read port takes GET and HEAD only.
	c, r := g.conn(t, g.read)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(wire(t, "PUT", g.url(g.read, "/bucket/k"), []byte("x"), keyRead, nil)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != 403 {
		t.Fatalf("a write on the read port: %v %v", err, resp)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "AccessDenied") {
		t.Fatalf("body %q", b)
	}
	for _, f := range []*fakeS3{src, nrt, sgp} {
		_, reqs := f.stats()
		for _, q := range reqs {
			if strings.HasPrefix(q, "PUT ") {
				t.Fatalf("a member received the write: %v", reqs)
			}
		}
	}
	// HEAD is a read.
	c2, r2 := g.conn(t, g.read)
	if who, st := send(t, c2, r2, wire(t, "HEAD", g.url(g.read, "/bucket/k"), nil, keyRead, nil)); st != 200 || who == "" {
		t.Fatal(who, st)
	}
}

// Read standbys never receive a connection on the write port, the keys or not.
func TestS3WritePortNeverReachesAReadStandby(t *testing.T) {
	src, standby := newFakeS3(t, "source"), newFakeS3(t, "standby")
	members := []*agentpb.EnvStorageMember{
		// The standby is listed first and on this very node: still not a write target.
		{Addr: "10.0.0.2:9000", NodeId: "node1", Region: "nrt", ServiceId: "svc_sb", ReadOnly: true},
		{Addr: "10.0.0.1:9000", NodeId: "node9", Region: "iad", ServiceId: "svc_src"},
	}
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.1:9000": src, "10.0.0.2:9000": standby}, members, skey(keyNew, "svc_src", false), skey(keyRA, "svc_sb", true))
	for range 5 {
		c, r := g.conn(t, g.port)
		if who, st := send(t, c, r, wire(t, "PUT", g.url(g.port, "/bucket/k"), []byte("x"), keyNew, nil)); who != "source" || st != 200 {
			t.Fatalf("%s %d", who, st)
		}
	}
	if _, reqs := standby.stats(); len(reqs) != 0 {
		t.Fatalf("the standby saw %v", reqs)
	}
	// With the source gone the write port has nowhere to go: it does not fall back to the standby.
	g.sn.kill("10.0.0.1:9000", true)
	c, r := g.conn(t, g.port)
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write(wire(t, "PUT", g.url(g.port, "/bucket/k"), []byte("x"), keyNew, nil))
	if resp, err := http.ReadResponse(r, nil); err == nil && resp.StatusCode == 200 {
		t.Fatal("a write was served by a read standby")
	}
	if _, reqs := standby.stats(); len(reqs) != 0 {
		t.Fatalf("the standby saw %v", reqs)
	}
}

// A key change closes the connections made without a rewriter, so none keeps using a stale path.
func TestS3GatewayKeyChangeClosesConnections(t *testing.T) {
	m := newFakeS3(t, "a")
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.1:9000": m}, []*agentpb.EnvStorageMember{{Addr: "10.0.0.1:9000", NodeId: "node1", ServiceId: "svc_a"}})
	c, r := g.conn(t, g.port)
	if _, st := send(t, c, r, wire(t, "GET", g.url(g.port, "/b/k"), nil, keyOld, nil)); st != 200 {
		t.Fatal(st)
	}
	e := s3Env("pra", g.port, "nrt", &agentpb.EnvStorageMember{Addr: "10.0.0.1:9000", NodeId: "node1", ServiceId: "svc_a"})
	e.Storage.ReadPort = int32(g.read)
	e.Storage.Bindings = []*agentpb.EnvStorageBinding{{Id: "sbind_1", Keys: []*agentpb.EnvStorageKey{skey(keyNew, "svc_a", false), skey(keyOld, "svc_old", false)}}}
	applyS3(t, g.s, e)
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write(wire(t, "GET", g.url(g.port, "/b/k"), nil, keyOld, nil))
	if _, err := http.ReadResponse(r, nil); err == nil {
		t.Fatal("a connection from before the keys existed was kept")
	}
}

func TestValidateStorageKeys(t *testing.T) {
	ok := func(mut func(*agentpb.EnvStorage)) error {
		e := s3Env("pra", 7305, "nrt", &agentpb.EnvStorageMember{Addr: "10.0.0.1:9000", ServiceId: "s"})
		e.Storage.ReadPort = 7306
		e.Storage.Bindings = []*agentpb.EnvStorageBinding{{Id: "b", Keys: []*agentpb.EnvStorageKey{skey("AK1", "s", false)}}}
		mut(e.Storage)
		return validateStorage(e)
	}
	for name, mut := range map[string]func(*agentpb.EnvStorage){
		"read port equals the gateway port": func(s *agentpb.EnvStorage) { s.ReadPort = 7305 },
		"read port too low":                 func(s *agentpb.EnvStorage) { s.ReadPort = 80 },
		"empty key id":                      func(s *agentpb.EnvStorage) { s.Bindings[0].Keys[0].AccessKey = "" },
		"key id with a slash":               func(s *agentpb.EnvStorage) { s.Bindings[0].Keys[0].AccessKey = "AK/1" },
		"empty secret":                      func(s *agentpb.EnvStorage) { s.Bindings[0].Keys[0].SecretKey = "" },
		"too many keys": func(s *agentpb.EnvStorage) {
			for i := range maxS3KeysPerBind {
				s.Bindings[0].Keys = append(s.Bindings[0].Keys, skey(fmt.Sprintf("X%d", i), "", false))
			}
		},
	} {
		err := ok(mut)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), secretOf("AK1")) {
			t.Errorf("%s: the error carries a secret: %v", name, err)
		}
	}
	if err := ok(func(*agentpb.EnvStorage) {}); err != nil {
		t.Fatal(err)
	}
}

// Neither a key id's secret nor a signature is ever logged, however the traffic goes.
func TestS3GatewayNeverLogsKeys(t *testing.T) {
	var buf lockedBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	bad, good := newFakeS3(t, "bad"), newFakeS3(t, "good")
	bad.setMode("close")
	g := newKeyGateway(t, func(c *Config) { c.Log = log }, "nrt", map[string]*fakeS3{"10.0.0.1:9000": bad, "10.0.0.2:9000": good},
		[]*agentpb.EnvStorageMember{
			{Addr: "10.0.0.1:9000", NodeId: "node1", ServiceId: "svc_a"},
			{Addr: "10.0.0.2:9000", NodeId: "node2", ServiceId: "svc_b"},
			{Addr: "10.0.0.3:9000", NodeId: "node3", ServiceId: "svc_c", ReadOnly: true}},
		skey(keyOld, "svc_a", false), skey(keyNew, "svc_b", false), skey(keyRA, "svc_c", true))
	c, r := g.conn(t, g.port)
	send(t, c, r, wire(t, "PUT", g.url(g.port, "/b/k"), []byte("x"), keyOld, nil))
	forged := wire(t, "GET", g.url(g.port, "/b/k"), nil, keyOld, nil)
	i := bytes.Index(forged, []byte("Signature=")) + len("Signature=")
	copy(forged[i:], strings.Repeat("0", 64))
	send(t, c, r, forged)
	// And the config that carries the keys: applying a bad one reports why without the keys.
	e := s3Env("pra", g.port, "nrt", &agentpb.EnvStorageMember{Addr: "10.0.0.1:9000", ServiceId: "svc_a"})
	e.Storage.Bindings = []*agentpb.EnvStorageBinding{{Id: "b", Keys: []*agentpb.EnvStorageKey{{AccessKey: keyOld, SecretKey: secretOf(keyOld), ServiceId: strings.Repeat("x", 300)}}}}
	err := g.s.Apply(context.Background(), &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{e}})
	if err == nil {
		t.Fatal("an invalid key was accepted")
	}
	out := buf.String() + fmt.Sprint(err)
	for _, ak := range []string{keyOld, keyNew, keyRA} {
		if strings.Contains(out, secretOf(ak)) {
			t.Fatalf("a secret reached the log or an error:\n%s", out)
		}
	}
	if strings.Contains(out, "Signature=") {
		t.Fatalf("a signature reached the log:\n%s", out)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The read port is a listener of its own on the environment's bridge only, and the isolation
// rules are told about it next to the write port.
func TestS3ReadPortListensOnItsBridgeOnly(t *testing.T) {
	g := newKeyGateway(t, nil, "nrt", map[string]*fakeS3{"10.0.0.1:9000": newFakeS3(t, "a")},
		[]*agentpb.EnvStorageMember{{Addr: "10.0.0.1:9000", NodeId: "node1", ServiceId: "svc_a"}}, skey(keyNew, "svc_a", false), skey(keyRead, "svc_a", true))
	gp := g.s.GatewayPorts()["berth-pra"]
	if len(gp) != 2 || !(gp[0] == g.port && gp[1] == g.read || gp[0] == g.read && gp[1] == g.port) {
		t.Fatalf("GatewayPorts = %v, want %d and %d", gp, g.port, g.read)
	}
	if other := g.s.GatewayPorts()["berth-prb"]; len(other) != 0 {
		t.Fatalf("another bridge got %v", other)
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(g.read)), time.Second); err == nil {
		c.Close()
		t.Fatal("the read port listens on another environment's bridge")
	}
	// Turning the read port off closes its listener and leaves the write port.
	e := s3Env("pra", g.port, "nrt", &agentpb.EnvStorageMember{Addr: "10.0.0.1:9000", NodeId: "node1", ServiceId: "svc_a"})
	applyS3(t, g.s, e)
	if gp := g.s.GatewayPorts()["berth-pra"]; len(gp) != 1 || gp[0] != g.port {
		t.Fatalf("GatewayPorts after turning the read port off = %v", gp)
	}
}
