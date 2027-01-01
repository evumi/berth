package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

type fakeSandboxFirewall struct {
	mu           sync.Mutex
	isolated     bool
	proxyPort    int
	proxyGW      netip.Addr
	proxies      []eastwest.BridgePort
	blockedIPs   map[string][]netip.Addr
	proxyEvents  []int
	proxyUpdates [][]eastwest.BridgePort
	blockErr     error
	events       []string
	onEvent      func(string)
}

func (f *fakeSandboxFirewall) SandboxIsolation() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isolated
}

func (f *fakeSandboxFirewall) SetSandboxProxy(_ context.Context, port int, gw netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.proxyPort = port
	f.proxyGW = gw
	f.proxyEvents = append(f.proxyEvents, port)
	return nil
}

func (f *fakeSandboxFirewall) SetSandboxProxies(_ context.Context, proxies []eastwest.BridgePort) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]eastwest.BridgePort(nil), proxies...)
	f.proxies = cp
	f.proxyUpdates = append(f.proxyUpdates, cp)
	if len(cp) == 0 {
		f.proxyPort = 0
		f.proxyGW = netip.Addr{}
		f.proxyEvents = append(f.proxyEvents, 0)
	} else {
		f.proxyPort = cp[0].Port
		f.proxyGW = cp[0].Addr
		f.proxyEvents = append(f.proxyEvents, cp[0].Port)
	}
	ev := fmt.Sprintf("set_proxies:%d", len(cp))
	f.events = append(f.events, ev)
	if f.onEvent != nil {
		f.onEvent(ev)
	}
	return nil
}

func (f *fakeSandboxFirewall) SetSandboxBlockedFwdIP(_ context.Context, sandboxID string, ip netip.Addr) error {
	return f.SetSandboxBlockedFwdIPs(context.Background(), sandboxID, []netip.Addr{ip})
}

func (f *fakeSandboxFirewall) SetSandboxBlockedFwdIPs(_ context.Context, sandboxID string, ips []netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blockErr != nil {
		return f.blockErr
	}
	if f.blockedIPs == nil {
		f.blockedIPs = map[string][]netip.Addr{}
	}
	f.blockedIPs[sandboxID] = append([]netip.Addr(nil), ips...)
	ev := "block:" + sandboxID
	f.events = append(f.events, ev)
	if f.onEvent != nil {
		f.onEvent(ev)
	}
	return nil
}

func (f *fakeSandboxFirewall) ClearSandboxBlockedFwdIP(_ context.Context, sandboxID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.blockedIPs, sandboxID)
	ev := "unblock:" + sandboxID
	f.events = append(f.events, ev)
	if f.onEvent != nil {
		f.onEvent(ev)
	}
	return nil
}

func (f *fakeSandboxFirewall) ClearSandboxBlockedIPsByAddr(_ context.Context, ips []netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, cur := range f.blockedIPs {
		var kept []netip.Addr
		for _, c := range cur {
			if !slices.Contains(ips, c) {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			delete(f.blockedIPs, id)
		} else {
			f.blockedIPs[id] = kept
		}
	}
	f.events = append(f.events, "clear_by_addr")
	return nil
}

type fakeSandboxRuntime struct {
	fakeRuntime
	mu             sync.Mutex
	gw             netip.Addr
	createErr      error
	restoreErr     error
	destroyErr     error
	reapErr        error
	lastProxy      *docker.SandboxProxyConfig
	sandboxes      map[string]*agentpb.RunningSandbox
	allowlistBoxes []docker.SandboxAllowlistContainer
	ips            map[string][]netip.Addr
	expiredReaped  []string
	execFn         func(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error
	statsFn        func(ctx context.Context) ([]*agentpb.SandboxStats, error)
	fileDelay      time.Duration
	fileDelayBySbx map[string]time.Duration
	fileInFlight   atomic.Int32
	fileMaxSeen    atomic.Int32
	snapDelay      time.Duration
	snapInFlight   atomic.Int32
	snapMaxSeen    atomic.Int32
	snapshotErr    error
	poolSynced     int
	reapedOrphans  int
	onEvent        func(string)
}

func newFakeSandboxRuntime() *fakeSandboxRuntime {
	return &fakeSandboxRuntime{
		gw:        netip.MustParseAddr("127.0.0.1"),
		sandboxes: map[string]*agentpb.RunningSandbox{},
		ips:       map[string][]netip.Addr{},
	}
}

func (f *fakeSandboxRuntime) CreateSandbox(ctx context.Context, req *agentpb.CreateSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.CreateSandboxResult, error) {
	f.mu.Lock()
	f.lastProxy = proxy
	if f.createErr != nil {
		err := f.createErr
		f.mu.Unlock()
		return nil, err
	}
	sbxID := req.GetSandboxId()
	cid := "cid-" + sbxID
	if existing, exists := f.sandboxes[sbxID]; exists {
		ips := append([]netip.Addr(nil), f.ips[sbxID]...)
		f.mu.Unlock()
		if hooks != nil && hooks.BeforeSnapshot != nil {
			if err := hooks.BeforeSnapshot(ctx, existing.GetContainerId(), ips); err != nil {
				return nil, err
			}
		}
		return &agentpb.CreateSandboxResult{ContainerId: existing.GetContainerId()}, nil
	}
	f.sandboxes[sbxID] = &agentpb.RunningSandbox{
		SandboxId:    sbxID,
		OrgId:        req.GetOrgId(),
		ContainerId:  cid,
		State:        "running",
		DeadlineUnix: req.GetHardDeadlineUnix(),
	}
	if req.GetNetworkMode() == "internet" || req.GetNetworkMode() == "allowlist" {
		if _, ok := f.ips[sbxID]; !ok {
			f.ips[sbxID] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}
	}
	ips := append([]netip.Addr(nil), f.ips[sbxID]...)
	restoreErr := f.restoreErr
	onEvent := f.onEvent
	f.mu.Unlock()

	rollback := func() {
		f.mu.Lock()
		delete(f.sandboxes, sbxID)
		delete(f.ips, sbxID)
		f.mu.Unlock()
		if onEvent != nil {
			onEvent("rollback_remove:" + sbxID)
		}
		if hooks != nil && hooks.OnRollback != nil {
			hooks.OnRollback(context.WithoutCancel(ctx))
		}
	}

	if hooks != nil && hooks.BeforeSnapshot != nil {
		if err := hooks.BeforeSnapshot(ctx, cid, ips); err != nil {
			rollback()
			return nil, err
		}
	}
	if req.GetSnapshotS3() != nil && req.GetSnapshotKey() != "" {
		if onEvent != nil {
			onEvent("restore:" + sbxID)
		}
		if restoreErr != nil {
			rollback()
			return nil, fmt.Errorf("restore sandbox snapshot: %w", restoreErr)
		}
	}
	return &agentpb.CreateSandboxResult{ContainerId: cid}, nil
}

func (f *fakeSandboxRuntime) DestroySandbox(_ context.Context, sandboxID, orgID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onEvent != nil {
		f.onEvent("destroy:" + sandboxID)
	}
	if f.destroyErr != nil {
		return f.destroyErr
	}
	if s, ok := f.sandboxes[sandboxID]; ok && s.GetOrgId() != "" && orgID != "" && s.GetOrgId() != orgID {
		return docker.ErrSandboxNotFound
	}
	delete(f.sandboxes, sandboxID)
	delete(f.ips, sandboxID)
	return nil
}

func (f *fakeSandboxRuntime) DestroyExpiredSandbox(_ context.Context, sandboxID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onEvent != nil {
		f.onEvent("reap:" + sandboxID)
	}
	if f.reapErr != nil {
		return f.reapErr
	}
	delete(f.sandboxes, sandboxID)
	delete(f.ips, sandboxID)
	f.expiredReaped = append(f.expiredReaped, sandboxID)
	return nil
}

func (f *fakeSandboxRuntime) ListSandboxes(_ context.Context) ([]*agentpb.RunningSandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*agentpb.RunningSandbox, 0, len(f.sandboxes))
	for _, s := range f.sandboxes {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeSandboxRuntime) ListAllowlistSandboxes(_ context.Context) ([]docker.SandboxAllowlistContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]docker.SandboxAllowlistContainer(nil), f.allowlistBoxes...), nil
}

func (f *fakeSandboxRuntime) SandboxExec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
	if f.execFn != nil {
		return f.execFn(ctx, req, emit)
	}
	emit(&agentpb.SandboxExecOutput{Stream: "stdout", Data: []byte("ok\n")})
	emit(&agentpb.SandboxExecOutput{Eof: true, ExitCode: 0})
	return nil
}

func (f *fakeSandboxRuntime) SandboxFileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	cur := f.fileInFlight.Add(1)
	for {
		prev := f.fileMaxSeen.Load()
		if cur <= prev || f.fileMaxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.fileInFlight.Add(-1)
	delay := f.fileDelay
	f.mu.Lock()
	if d, ok := f.fileDelayBySbx[req.GetSandboxId()]; ok {
		delay = d
	}
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &agentpb.SandboxFileResult{Data: []byte("secret-file:" + req.GetPath()), Size: int64(len(req.GetPath()))}, nil
}

func (f *fakeSandboxRuntime) SandboxContainerIPs(_ context.Context, sandboxID, _ string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ips, ok := f.ips[sandboxID]
	if !ok || len(ips) == 0 {
		return nil, docker.ErrSandboxIsolated
	}
	return append([]netip.Addr(nil), ips...), nil
}

func (f *fakeSandboxRuntime) SandboxContainerIP(ctx context.Context, sandboxID, orgID string) (netip.Addr, error) {
	ips, err := f.SandboxContainerIPs(ctx, sandboxID, orgID)
	if err != nil {
		return netip.Addr{}, err
	}
	return ips[0], nil
}

func (f *fakeSandboxRuntime) SandboxNetworkGateway(_ context.Context) (netip.Addr, error) {
	return f.gw, nil
}

func (f *fakeSandboxRuntime) EnsureSandboxNetwork(_ context.Context) (netip.Addr, error) {
	return f.gw, nil
}

func (f *fakeSandboxRuntime) EnsureSandboxNetworkFor(_ context.Context, _ string) (string, string, netip.Addr, error) {
	return docker.SandboxNetworkName, docker.SandboxBridgeName, f.gw, nil
}

func (f *fakeSandboxRuntime) ReapOrphanSandboxNetworks(_ context.Context) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reapedOrphans++
	return 0
}

func (f *fakeSandboxRuntime) SandboxSnapshot(ctx context.Context, _ *agentpb.SandboxSnapshotOp) (*agentpb.SandboxSnapshotResult, error) {
	cur := f.snapInFlight.Add(1)
	for {
		prev := f.snapMaxSeen.Load()
		if cur <= prev || f.snapMaxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.snapInFlight.Add(-1)
	if f.snapDelay > 0 {
		select {
		case <-time.After(f.snapDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	return &agentpb.SandboxSnapshotResult{SizeBytes: 1234, Sha256: "deadbeef"}, nil
}

func (f *fakeSandboxRuntime) SyncSandboxPool(_ context.Context, _ *agentpb.SandboxPoolSync) error {
	f.mu.Lock()
	f.poolSynced++
	f.mu.Unlock()
	return nil
}

func (f *fakeSandboxRuntime) SandboxStats(ctx context.Context) ([]*agentpb.SandboxStats, error) {
	if f.statsFn != nil {
		return f.statsFn(ctx)
	}
	return nil, nil
}

func (f *fakeSandboxRuntime) SandboxUsage(_ context.Context, _ *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	return &agentpb.SandboxUsageResult{
		CpuMilli: 12,
		MemoryMb: 34,
		Mounts: []*agentpb.SandboxMountUsage{
			{Path: "/home/user", Label: "workspace", Fstype: "tmpfs", ReadOnly: false, UsedBytes: 4096, LimitBytes: 256 << 20},
			{Path: "/tmp", Label: "tmp", Fstype: "tmpfs", ReadOnly: false, UsedBytes: 0, LimitBytes: 64 << 20},
			{Path: "/", Label: "rootfs", Fstype: "overlay", ReadOnly: true, UsedBytes: -1, LimitBytes: 0},
		},
	}, nil
}

func TestEgressDomainMatchingAndValidation(t *testing.T) {
	for _, good := range []string{"pypi.org", "registry.npmjs.org", "*.github.com", "a-1.example.co.uk"} {
		if err := validateEgressDomainPattern(good); err != nil {
			t.Fatalf("valid domain %q rejected: %v", good, err)
		}
	}
	for _, bad := range []string{"", "*", "*.", "*.com", "*.*.github.com", "1.2.3.4", "https://pypi.org", "pypi.org:443", "-bad.org", "bad-.org"} {
		if err := validateEgressDomainPattern(bad); err == nil {
			t.Fatalf("bad domain %q accepted", bad)
		}
	}
	pats := []string{"pypi.org", "*.github.com"}
	if !matchEgressDomain("PYPI.ORG.", pats) || !matchEgressDomain("api.github.com", pats) || !matchEgressDomain("a.b.github.com", pats) {
		t.Fatal("expected allowed domains to match")
	}
	for _, blocked := range []string{"evilpypi.org", "github.com", "evilgithub.com", "1.1.1.1", ""} {
		if matchEgressDomain(blocked, pats) {
			t.Fatalf("unexpected match for %q", blocked)
		}
	}
}

func TestSandboxEgressProxyLazyLifecycleAuthAndGuard(t *testing.T) {
	var events []int
	p := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: false}, func(_ context.Context, port int, _ netip.Addr) error {
		events = append(events, port)
		return nil
	})
	defer p.Close()

	if p.Running() {
		t.Fatal("proxy must not run before first allowlist sandbox")
	}

	ctx := context.Background()
	gw := netip.MustParseAddr("127.0.0.1")
	cfg1, err := p.Register(ctx, "sbx_1", []string{"localhost", "example.com"}, gw)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Running() || len(events) != 1 || events[0] <= 0 {
		t.Fatalf("proxy not started lazily: running=%v events=%v", p.Running(), events)
	}
	cfg2, err := p.Register(ctx, "sbx_2", []string{"pypi.org"}, gw)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("second sandbox should reuse running proxy listener: events=%v", events)
	}

	// Missing auth -> 407.
	proxyURL, err := url.Parse("http://" + p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	noAuthClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := noAuthClient.Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("no auth status = %d, want 407", resp.StatusCode)
	}

	// Valid auth, disallowed domain -> 403.
	authProxyURL, err := url.Parse(cfg2.URL)
	if err != nil {
		t.Fatal(err)
	}
	client2 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(authProxyURL)}}
	resp, err = client2.Get("http://evil.example/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed domain status = %d, want 403", resp.StatusCode)
	}

	// Valid auth, allowed domain resolving to loopback -> blocked by netguard (AllowLocal=false) -> 403!
	auth1URL, _ := url.Parse(cfg1.URL)
	client1 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(auth1URL)}}
	resp, err = client1.Get("http://localhost:1/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("loopback dial status = %d, want 403", resp.StatusCode)
	}

	// Azure WireServer 168.63.129.16 must be rejected by control hook.
	if err := p.control(ctx, "tcp", "168.63.129.16:80", nil); !errors.Is(err, netguard.ErrNotAllowed) {
		t.Fatalf("Azure WireServer err = %v, want ErrNotAllowed", err)
	}

	// Unregister first -> still running; unregister second -> stops completely and closes firewall port.
	p.Unregister(ctx, "sbx_1")
	if !p.Running() {
		t.Fatal("proxy stopped while sbx_2 still active")
	}
	p.Unregister(ctx, "sbx_2")
	if p.Running() || len(events) != 2 || events[1] != 0 {
		t.Fatalf("proxy did not stop when idle: running=%v events=%v", p.Running(), events)
	}
}

func TestSandboxEgressProxyConnectAndHTTPForward(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			http.Error(w, "leaked proxy auth", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "upstream-ok")
	}))
	defer upstream.Close()
	upURL, _ := url.Parse(upstream.URL)
	_, upPort, _ := net.SplitHostPort(upURL.Host)

	p := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: true}, nil)
	defer p.Close()
	cfg, err := p.Register(context.Background(), "sbx_ok", []string{"localhost"}, netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}

	// Plain HTTP forwarding (also verifies Proxy-Authorization is stripped).
	proxyURL, _ := url.Parse(cfg.URL)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := hc.Get("http://localhost:" + upPort + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "upstream-ok" {
		t.Fatalf("plain HTTP = %d %q", resp.StatusCode, body)
	}

	// CONNECT tunnel to allowed host.
	conn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	creds := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
	fmt.Fprintf(conn, "CONNECT localhost:%s HTTP/1.1\r\nHost: localhost:%s\r\nProxy-Authorization: Basic %s\r\n\r\n", upPort, upPort, creds)
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT status = %q err=%v", line, err)
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil || h == "\r\n" {
			break
		}
	}
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(br)
	if !strings.Contains(string(raw), "upstream-ok") {
		t.Fatalf("CONNECT tunneled response = %q", raw)
	}
}

func TestSandboxPreviewForwarder(t *testing.T) {
	// Echo TCP backend simulating a sandbox server on bsx-egress.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backendLn.Close()
	go func() {
		for {
			c, err := backendLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	cPort := backendLn.Addr().(*net.TCPAddr).Port

	fwd := newSandboxPreviewForwarder(slog.New(slog.DiscardHandler), func() string { return "127.0.0.1" })
	defer fwd.Close()

	hp, addr, err := fwd.Expose("sbx_1", "org_a", cPort, netip.MustParseAddr("127.0.0.1"))
	if err != nil || hp <= 0 || addr == "" {
		t.Fatalf("Expose = %d %q %v", hp, addr, err)
	}
	// Idempotent repeat returns same port.
	hp2, addr2, err := fwd.Expose("sbx_1", "org_a", cPort, netip.MustParseAddr("127.0.0.1"))
	if err != nil || hp2 != hp || addr2 != addr {
		t.Fatalf("repeat Expose = %d %q %v", hp2, addr2, err)
	}
	// Cross-org expose on same sandbox refused.
	if _, _, err := fwd.Expose("sbx_1", "org_b", cPort, netip.MustParseAddr("127.0.0.1")); err == nil {
		t.Fatal("cross-org expose accepted")
	}

	// Verify live TCP forwarding.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "hello-preview")
	_ = c.(*net.TCPConn).CloseWrite()
	got, _ := io.ReadAll(c)
	c.Close()
	if string(got) != "hello-preview" {
		t.Fatalf("forwarded = %q", got)
	}

	// Max 2 preview ports per sandbox.
	if _, _, err := fwd.Expose("sbx_1", "org_a", cPort+1, netip.MustParseAddr("127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fwd.Expose("sbx_1", "org_a", cPort+2, netip.MustParseAddr("127.0.0.1")); err == nil {
		t.Fatal("third preview port should be rejected")
	}

	// Unexpose closes listener.
	if err := fwd.Unexpose("sbx_1", "org_a", cPort); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("listener still open after Unexpose")
	}
}

func TestSandboxManagerDispatcherWatchdogAndRedaction(t *testing.T) {
	rt := newFakeSandboxRuntime()
	fw := &fakeSandboxFirewall{isolated: false}

	var sentMu sync.Mutex
	var sent []*agentpb.AgentMessage
	sentCh := make(chan *agentpb.AgentMessage, 64)
	send := func(_ context.Context, m *agentpb.AgentMessage) bool {
		sentMu.Lock()
		sent = append(sent, m)
		sentMu.Unlock()
		sentCh <- m
		return true
	}

	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{AllowLocal: true}, send)
	defer mgr.Close()

	d := &dispatcher{
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		cache:     newResultCache(time.Minute),
		cmdSem:    make(chan struct{}, 4),
		logSem:    make(chan struct{}, 4),
		send:      send,
		streams:   map[string]context.CancelFunc{},
		sandboxes: mgr,
	}

	ctx := context.Background()

	// Fail-closed: internet sandbox refused when egress isolation is off.
	res := d.run(ctx, "req-1", &agentpb.PanelMessage{
		RequestId: "req-1",
		Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: &agentpb.CreateSandbox{
			SandboxId: "sbx_inet", OrgId: "org_a", Image: "alpine:3.21", NetworkMode: "internet",
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		}},
	})
	if res.GetOk() || !strings.Contains(res.GetError(), "egress isolation") {
		t.Fatalf("expected egress isolation refusal, got %+v", res)
	}

	// Isolated sandbox works even without egress isolation, and refuses ExposePort.
	res = d.run(ctx, "req-2", &agentpb.PanelMessage{
		RequestId: "req-2",
		Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: &agentpb.CreateSandbox{
			SandboxId: "sbx_iso", OrgId: "org_a", Image: "alpine:3.21", NetworkMode: "isolated",
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		}},
	})
	if !res.GetOk() || res.GetCreateSandbox().GetContainerId() != "cid-sbx_iso" {
		t.Fatalf("isolated create failed: %+v", res)
	}
	res = d.run(ctx, "req-exp-iso", &agentpb.PanelMessage{
		RequestId: "req-exp-iso",
		Cmd: &agentpb.PanelMessage_SandboxExposePort{SandboxExposePort: &agentpb.SandboxExposePort{
			SandboxId: "sbx_iso", OrgId: "org_a", Op: "expose", ContainerPort: 3000,
		}},
	})
	if res.GetOk() {
		t.Fatal("isolated sandbox must refuse ExposePort")
	}

	// Enable egress isolation -> allowlist sandbox starts proxy and blocks direct forward IP.
	fw.mu.Lock()
	fw.isolated = true
	fw.mu.Unlock()
	res = d.run(ctx, "req-3", &agentpb.PanelMessage{
		RequestId: "req-3",
		Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: &agentpb.CreateSandbox{
			SandboxId: "sbx_al", OrgId: "org_a", Image: "alpine:3.21", NetworkMode: "allowlist",
			EgressAllowlist:  []string{"pypi.org"},
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		}},
	})
	if !res.GetOk() || !mgr.proxy.Running() || rt.lastProxy == nil || rt.lastProxy.URL == "" {
		t.Fatalf("allowlist create failed: %+v running=%v", res, mgr.proxy.Running())
	}
	fw.mu.Lock()
	_, hasBlocked := fw.blockedIPs["sbx_al"]
	fw.mu.Unlock()
	if !hasBlocked {
		t.Fatal("allowlist sandbox IP not registered in firewall blocked-fwd map")
	}

	// Streaming SandboxExecStart & SandboxExecCancel.
	execStarted := make(chan struct{})
	rt.execFn = func(ectx context.Context, _ *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
		close(execStarted)
		<-ectx.Done()
		emit(&agentpb.SandboxExecOutput{Eof: true, ExitCode: -1, ErrorCode: "cancelled"})
		return nil
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{
		RequestId: "stream-99",
		Cmd: &agentpb.PanelMessage_SandboxExecStart{SandboxExecStart: &agentpb.SandboxExecStart{
			SandboxId: "sbx_al", OrgId: "org_a", Cmd: "sleep 60",
		}},
	})
	<-execStarted
	d.handle(ctx, ctx, &agentpb.PanelMessage{
		RequestId: "cancel-99",
		Cmd:       &agentpb.PanelMessage_SandboxExecCancel{SandboxExecCancel: &agentpb.SandboxExecCancel{StreamId: "stream-99"}},
	})
	select {
	case m := <-sentCh:
		out := m.GetSandboxExecOutput()
		if out == nil || out.GetStreamId() != "stream-99" || !out.GetEof() || out.GetErrorCode() != "cancelled" {
			t.Fatalf("unexpected cancel output: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled SandboxExecOutput")
	}

	// Destroy allowlist sandbox stops proxy and clears blocked-fwd IP.
	res = d.run(ctx, "req-dest", &agentpb.PanelMessage{
		RequestId: "req-dest",
		Cmd:       &agentpb.PanelMessage_DestroySandbox{DestroySandbox: &agentpb.DestroySandbox{SandboxId: "sbx_al", OrgId: "org_a"}},
	})
	if !res.GetOk() || mgr.proxy.Running() {
		t.Fatalf("destroy failed or proxy still running: %+v", res)
	}
	fw.mu.Lock()
	_, stillBlocked := fw.blockedIPs["sbx_al"]
	fw.mu.Unlock()
	if stillBlocked {
		t.Fatal("blocked-fwd IP not cleared on destroy")
	}

	// Per-sandbox cap (2) and node-wide file concurrency semaphore (8).
	rt.fileDelay = 40 * time.Millisecond
	var fwg sync.WaitGroup
	for i := range 16 {
		fwg.Add(1)
		sbxID := fmt.Sprintf("sbx_iso_%d", i%5)
		go func() {
			defer fwg.Done()
			_, _ = mgr.FileOp(ctx, &agentpb.SandboxFileOp{SandboxId: sbxID, OrgId: "org_a", Op: "read", Path: "/home/user/a"})
		}()
	}
	fwg.Wait()
	if maxSeen := rt.fileMaxSeen.Load(); maxSeen > sandboxFileConcurrency || maxSeen == 0 {
		t.Fatalf("file concurrency maxSeen = %d, want 1..%d", maxSeen, sandboxFileConcurrency)
	}
	rt.fileDelay = 0

	// Secret redaction & encryption key zeroing on failed CreateSandbox and SandboxSnapshotOp.
	encKey := []byte("0123456789abcdef0123456789abcdef")
	rt.createErr = errors.New("boom MY_SECRET_TOKEN s3secret999 regpass888")
	createMsg := &agentpb.CreateSandbox{
		SandboxId: "sbx_fail", OrgId: "org_a", Image: "alpine:3.21", NetworkMode: "isolated",
		HardDeadlineUnix:   time.Now().Add(time.Hour).Unix(),
		Env:                map[string]string{"TOK": "MY_SECRET_TOKEN"},
		RegistryAuth:       &agentpb.RegistryAuth{Username: "u", Password: "regpass888"},
		SnapshotS3:         &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "b", SecretKey: "s3secret999"},
		SnapshotEncryption: &agentpb.BackupEncryption{Key: encKey},
	}
	res = d.run(ctx, "req-fail", &agentpb.PanelMessage{RequestId: "req-fail", Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: createMsg}})
	if res.GetOk() || strings.Contains(res.GetError(), "MY_SECRET_TOKEN") ||
		strings.Contains(res.GetError(), "s3secret999") || strings.Contains(res.GetError(), "regpass888") {
		t.Fatalf("secrets leaked in CreateSandbox error: %q", res.GetError())
	}
	for _, b := range encKey {
		if b != 0 {
			t.Fatal("snapshot encryption key was not cleared")
		}
	}
	rt.createErr = nil

	// Pool sync dispatch.
	res = d.run(ctx, "req-pool", &agentpb.PanelMessage{
		RequestId: "req-pool",
		Cmd:       &agentpb.PanelMessage_SandboxPoolSync{SandboxPoolSync: &agentpb.SandboxPoolSync{PrepullImages: []string{"alpine:3.21"}}},
	})
	if !res.GetOk() || rt.poolSynced != 1 {
		t.Fatalf("pool sync = %+v synced=%d", res, rt.poolSynced)
	}

	// Local hard-deadline watchdog reaps expired sandboxes automatically.
	wdCtx, wdCancel := context.WithCancel(ctx)
	wdDone := make(chan struct{})
	go func() {
		defer close(wdDone)
		mgr.RunWatchdog(wdCtx)
	}()
	mgr.trackDeadline("sbx_exp", "cid-sbx_exp", time.Now().Add(-time.Second).Unix())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		reaped := len(rt.expiredReaped) > 0 && rt.expiredReaped[0] == "sbx_exp"
		rt.mu.Unlock()
		if reaped {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	wdCancel()
	<-wdDone
	rt.mu.Lock()
	reaped := append([]string(nil), rt.expiredReaped...)
	rt.mu.Unlock()
	if len(reaped) == 0 || reaped[0] != "sbx_exp" {
		t.Fatalf("watchdog did not reap expired sandbox: %v", reaped)
	}
}

func TestSandboxSnapshotRedactsAndFileOpNotCached(t *testing.T) {
	rt := newFakeSandboxRuntime()
	rt.snapshotErr = errors.New("s3 error with SECRET_S3_KEY_XYZ")
	send := func(_ context.Context, _ *agentpb.AgentMessage) bool { return true }
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, send)
	defer mgr.Close()

	d := &dispatcher{
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		cache:     newResultCache(time.Minute),
		cmdSem:    make(chan struct{}, 4),
		logSem:    make(chan struct{}, 4),
		send:      send,
		streams:   map[string]context.CancelFunc{},
		sandboxes: mgr,
	}

	// SandboxSnapshotOp redacts S3 secret key and zeroes encryption key bytes.
	encKey := []byte("abcdef0123456789abcdef0123456789")
	res := d.run(context.Background(), "snap-1", &agentpb.PanelMessage{
		RequestId: "snap-1",
		Cmd: &agentpb.PanelMessage_SandboxSnapshotOp{SandboxSnapshotOp: &agentpb.SandboxSnapshotOp{
			SandboxId:  "sbx_1",
			OrgId:      "org_a",
			SnapshotId: "sn_1",
			Target:     &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "b", SecretKey: "SECRET_S3_KEY_XYZ"},
			ObjectKey:  "org_a/sbx_1/sn_1.tar.gz.enc",
			Encryption: &agentpb.BackupEncryption{Key: encKey},
		}},
	})
	if res.GetOk() || strings.Contains(res.GetError(), "SECRET_S3_KEY_XYZ") {
		t.Fatalf("snapshot error leaked secret: %q", res.GetError())
	}
	for _, b := range encKey {
		if b != 0 {
			t.Fatal("snapshot encryption key was not cleared")
		}
	}

	// SandboxFileOp must not stay in the result cache.
	got := make(chan *agentpb.CommandResult, 1)
	d.send = func(_ context.Context, m *agentpb.AgentMessage) bool {
		if r := m.GetResult(); r != nil {
			got <- r
		}
		return true
	}
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{
		RequestId: "file-req-1",
		Cmd: &agentpb.PanelMessage_SandboxFileOp{SandboxFileOp: &agentpb.SandboxFileOp{
			SandboxId: "sbx_1", OrgId: "org_a", Op: "read", Path: "/home/user/secret.txt",
		}},
	})
	select {
	case r := <-got:
		if !r.GetOk() {
			t.Fatalf("file op failed: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for file op result")
	}
	d.cache.mu.Lock()
	_, cached := d.cache.m["file-req-1"]
	d.cache.mu.Unlock()
	if cached {
		t.Fatal("SandboxFileOp result must not be kept in dispatcher result cache")
	}
}

func TestSandboxHelloReportsCapabilitiesAndRunning(t *testing.T) {
	rt := newFakeSandboxRuntime()
	rt.sandboxes["sbx_live"] = &agentpb.RunningSandbox{
		SandboxId:    "sbx_live",
		OrgId:        "org_a",
		ContainerId:  "cid-sbx_live",
		State:        "running",
		DeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	fw := &fakeSandboxFirewall{isolated: true}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()

	dir := t.TempDir()
	ep, err := openPanelEndpoints(dir, "127.0.0.1:7001")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := openPanelEpoch(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{
		cfg:       Config{Version: "test", DataDir: dir, Logger: slog.New(slog.DiscardHandler)},
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		id:        &identityHolder{id: &Identity{NodeID: "node_test"}},
		mesh:      &meshNode{backend: "127.0.0.1"},
		endpoints: ep,
		epoch:     epoch,
		disp:      &dispatcher{sandboxes: mgr},
	}
	h, err := a.hello(context.Background(), "127.0.0.1:7001")
	if err != nil {
		t.Fatal(err)
	}
	if !h.GetSandboxes() || !h.GetSandboxEgressIsolation() {
		t.Fatalf("Hello sandboxes=%v egress=%v", h.GetSandboxes(), h.GetSandboxEgressIsolation())
	}
	if len(h.GetSandboxesRunning()) != 1 || h.GetSandboxesRunning()[0].GetSandboxId() != "sbx_live" {
		t.Fatalf("Hello sandboxes_running = %+v", h.GetSandboxesRunning())
	}
	if mgr.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1", mgr.ActiveCount())
	}
}

// ---------- Security Hardening Unit Tests (C3, C4, H4, H5, H7, M2) ----------

func TestSandboxEgressProxyRestartPersistenceAndFailClosed(t *testing.T) {
	// C3: State file is saved with 0600 permissions, survives Close(), restores exact port
	// & entries for surviving containers while pruning dead ones, and keeps surviving
	// allowlist IPs fail-closed even when state is missing/corrupt or port rebind fails.
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "sandbox-egress-proxy.json")

	var fwProxies [][]eastwest.BridgePort
	p1 := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: false}, nil)
	p1.stateFile = stateFile
	p1.onProxies = func(_ context.Context, proxies []eastwest.BridgePort) error {
		fwProxies = append(fwProxies, append([]eastwest.BridgePort(nil), proxies...))
		return nil
	}

	gw := netip.MustParseAddr("127.0.0.1")
	cfg1, err := p1.RegisterOnBridge(ctx, "sbx_alive", []string{"api.github.com"}, "bsx-egress", gw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p1.RegisterOnBridge(ctx, "sbx_dead", []string{"pypi.org"}, "bsx-egress", gw)
	if err != nil {
		t.Fatal(err)
	}
	origAddr := p1.Addr()
	if origAddr == "" {
		t.Fatal("expected running proxy address")
	}

	// Verify 0600 permissions on state file.
	st, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file mode = %o, want 0600", perm)
	}

	// Agent shutdown: Close() stops listener WITHOUT deleting stateFile so restart can restore.
	p1.Close()
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("Close() deleted state file: %v", err)
	}

	// Agent restart: restore ONLY sbx_alive (sbx_dead was removed while agent was down).
	p2 := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: false}, nil)
	p2.stateFile = stateFile
	defer p2.Close()
	if err := p2.Restore(ctx, map[string]bool{"sbx_alive": true}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if !p2.Running() || p2.Addr() != origAddr {
		t.Fatalf("Restore addr = %q, want original port %q", p2.Addr(), origAddr)
	}
	// Verify restored auth works for sbx_alive with original token, and rejects sbx_dead.
	reqOK := httptest.NewRequest(http.MethodGet, "http://api.github.com/", nil)
	reqOK.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cfg1.Username+":"+cfg1.Password)))
	if id, doms, ok := p2.authenticate(reqOK); !ok || id != "sbx_alive" || !slices.Equal(doms, []string{"api.github.com"}) {
		t.Fatalf("restored authenticate failed: ok=%v id=%q doms=%v", ok, id, doms)
	}
	p2.mu.Lock()
	_, deadRestored := p2.entries["sbx_dead"]
	p2.mu.Unlock()
	if deadRestored {
		t.Fatal("dead sandbox should not be restored")
	}

	// Missing/corrupt state file: sandboxManager.Restore MUST still seed ALL surviving allowlist
	// IPv4 + IPv6 addresses into firewall fail-closed!
	corruptFile := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptFile, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := newFakeSandboxRuntime()
	rt.allowlistBoxes = []docker.SandboxAllowlistContainer{{
		SandboxID: "sbx_surv",
		IPs:       []netip.Addr{netip.MustParseAddr("172.30.0.5"), netip.MustParseAddr("fd00:1234::5")},
		Bridge:    "bsx-egress",
		Domains:   []string{"pypi.org"},
	}}
	fw := &fakeSandboxFirewall{isolated: true}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()
	mgr.SetProxyStateFile(corruptFile)
	mgr.Restore(ctx)

	fw.mu.Lock()
	blocked := append([]netip.Addr(nil), fw.blockedIPs["sbx_surv"]...)
	fw.mu.Unlock()
	if !slices.Contains(blocked, netip.MustParseAddr("172.30.0.5")) || !slices.Contains(blocked, netip.MustParseAddr("fd00:1234::5")) {
		t.Fatalf("fail-closed startup did not block surviving IPv4+IPv6: %v", blocked)
	}
}

func TestSandboxHelloReportsLivePreviewsAndEmptyAfterRestart(t *testing.T) {
	// C4: Hello.SandboxesRunning includes live preview bindings and omits them after restart.
	rt := newFakeSandboxRuntime()
	rt.sandboxes["sbx_web"] = &agentpb.RunningSandbox{
		SandboxId:    "sbx_web",
		OrgId:        "org_a",
		ContainerId:  "cid-sbx_web",
		State:        "running",
		DeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	rt.ips["sbx_web"] = []netip.Addr{netip.MustParseAddr("172.30.0.10")}
	fw := &fakeSandboxFirewall{isolated: true}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{}, nil)
	defer mgr.Close()

	// Expose two ports out of order; ActivePreviews must return them sorted by container_port.
	r1, err := mgr.ExposePort(context.Background(), &agentpb.SandboxExposePort{
		SandboxId: "sbx_web", OrgId: "org_a", Op: "expose", ContainerPort: 8080,
	})
	if err != nil || r1.GetHostPort() <= 0 {
		t.Fatalf("Expose 8080: %+v, %v", r1, err)
	}
	r2, err := mgr.ExposePort(context.Background(), &agentpb.SandboxExposePort{
		SandboxId: "sbx_web", OrgId: "org_a", Op: "expose", ContainerPort: 3000,
	})
	if err != nil || r2.GetHostPort() <= 0 {
		t.Fatalf("Expose 3000: %+v, %v", r2, err)
	}

	dir := t.TempDir()
	ep, _ := openPanelEndpoints(dir, "127.0.0.1:7001")
	epoch, _ := openPanelEpoch(dir)
	a := &agent{
		cfg:       Config{Version: "test", DataDir: dir, Logger: slog.New(slog.DiscardHandler)},
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		id:        &identityHolder{id: &Identity{NodeID: "node_test"}},
		mesh:      &meshNode{backend: "127.0.0.1"},
		endpoints: ep,
		epoch:     epoch,
		disp:      &dispatcher{sandboxes: mgr},
	}
	h, err := a.hello(context.Background(), "127.0.0.1:7001")
	if err != nil {
		t.Fatal(err)
	}
	if len(h.GetSandboxesRunning()) != 1 {
		t.Fatalf("running = %+v", h.GetSandboxesRunning())
	}
	previews := h.GetSandboxesRunning()[0].GetPreviews()
	if len(previews) != 2 ||
		previews[0].GetContainerPort() != 3000 || previews[0].GetHostPort() != r2.GetHostPort() || previews[0].GetBackendAddr() != r2.GetBackendAddr() ||
		previews[1].GetContainerPort() != 8080 || previews[1].GetHostPort() != r1.GetHostPort() || previews[1].GetBackendAddr() != r1.GetBackendAddr() {
		t.Fatalf("Hello previews = %+v", previews)
	}

	// Simulate restart: new sandboxManager has no preview listeners, so Hello reports empty previews.
	mgrAfterRestart := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{}, nil)
	defer mgrAfterRestart.Close()
	a.disp.sandboxes = mgrAfterRestart
	h2, err := a.hello(context.Background(), "127.0.0.1:7001")
	if err != nil {
		t.Fatal(err)
	}
	if len(h2.GetSandboxesRunning()) != 1 || len(h2.GetSandboxesRunning()[0].GetPreviews()) != 0 {
		t.Fatalf("after restart expected empty previews, got %+v", h2.GetSandboxesRunning())
	}
}

func TestSandboxLifecycleOrderingOrgIsolationAndIPReuse(t *testing.T) {
	// H4: Verify Destroy org-mismatch leaves firewall/proxy/previews untouched,
	// container removal runs BEFORE unblocking IP / unregistering proxy,
	// removal failure keeps IP blocked fail-closed, and internet creation clears reused IPs.
	ctx := context.Background()
	rt := newFakeSandboxRuntime()
	fw := &fakeSandboxFirewall{isolated: true}
	var order []string
	var orderMu sync.Mutex
	record := func(ev string) {
		orderMu.Lock()
		order = append(order, ev)
		orderMu.Unlock()
	}
	rt.onEvent = record
	fw.onEvent = record

	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{AllowLocal: true}, nil)
	defer mgr.Close()

	reusedIP := netip.MustParseAddr("172.30.0.42")
	rt.ips["sbx_al"] = []netip.Addr{reusedIP}
	_, err := mgr.Create(ctx, &agentpb.CreateSandbox{
		SandboxId: "sbx_al", OrgId: "org_owner", Image: "alpine:3.21", NetworkMode: "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ExposePort(ctx, &agentpb.SandboxExposePort{
		SandboxId: "sbx_al", OrgId: "org_owner", Op: "expose", ContainerPort: 5000,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Wrong org Destroy MUST fail and leave blocked IP, proxy, preview, and deadline intact!
	if err := mgr.Destroy(ctx, &agentpb.DestroySandbox{SandboxId: "sbx_al", OrgId: "org_attacker"}); !errors.Is(err, docker.ErrSandboxNotFound) {
		t.Fatalf("wrong-org Destroy err = %v, want ErrSandboxNotFound", err)
	}
	fw.mu.Lock()
	_, stillBlocked := fw.blockedIPs["sbx_al"]
	fw.mu.Unlock()
	if !stillBlocked || !mgr.proxy.Running() || len(mgr.preview.ActivePreviews("sbx_al")) != 1 {
		t.Fatalf("wrong-org Destroy mutated state: blocked=%v proxy=%v previews=%d",
			stillBlocked, mgr.proxy.Running(), len(mgr.preview.ActivePreviews("sbx_al")))
	}

	// 2. Engine removal error during Destroy MUST keep blocked IP and proxy intact (fail-closed)!
	rt.destroyErr = errors.New("docker daemon busy")
	if err := mgr.Destroy(ctx, &agentpb.DestroySandbox{SandboxId: "sbx_al", OrgId: "org_owner"}); err == nil {
		t.Fatal("expected Destroy error when engine fails")
	}
	fw.mu.Lock()
	_, stillBlocked = fw.blockedIPs["sbx_al"]
	fw.mu.Unlock()
	if !stillBlocked || !mgr.proxy.Running() {
		t.Fatalf("failed Destroy unblocked firewall/proxy prematurely: blocked=%v proxy=%v", stillBlocked, mgr.proxy.Running())
	}
	rt.destroyErr = nil

	// 2b. Once the container is gone its address can be reused, so a leftover volume must not keep
	// the network state; the error still reaches the panel, which repeats the removal.
	rt.ips["sbx_left"] = []netip.Addr{netip.MustParseAddr("172.30.0.43")}
	if _, err := mgr.Create(ctx, &agentpb.CreateSandbox{
		SandboxId: "sbx_left", OrgId: "org_owner", Image: "alpine:3.21", NetworkMode: "allowlist",
		EgressAllowlist: []string{"pypi.org"}, HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	rt.destroyErr = fmt.Errorf("%w: volume is in use", docker.ErrSandboxVolumeLeft)
	if err := mgr.Destroy(ctx, &agentpb.DestroySandbox{SandboxId: "sbx_left", OrgId: "org_owner"}); !errors.Is(err, docker.ErrSandboxVolumeLeft) {
		t.Fatalf("Destroy with a leftover volume = %v", err)
	}
	fw.mu.Lock()
	_, stillBlocked = fw.blockedIPs["sbx_left"]
	fw.mu.Unlock()
	if stillBlocked {
		t.Fatal("blocked IP kept although the container is gone")
	}
	rt.destroyErr = nil

	// 3. Successful Destroy removes container FIRST, then clears blocked IP and unregisters proxy.
	orderMu.Lock()
	order = nil
	orderMu.Unlock()
	if err := mgr.Destroy(ctx, &agentpb.DestroySandbox{SandboxId: "sbx_al", OrgId: "org_owner"}); err != nil {
		t.Fatalf("owner Destroy err = %v", err)
	}
	orderMu.Lock()
	evOrder := append([]string(nil), order...)
	orderMu.Unlock()
	destroyIdx := slices.Index(evOrder, "destroy:sbx_al")
	unblockIdx := slices.Index(evOrder, "unblock:sbx_al")
	proxyStopIdx := slices.Index(evOrder, "set_proxies:0")
	if destroyIdx < 0 || unblockIdx < 0 || proxyStopIdx < 0 || !(destroyIdx < unblockIdx && destroyIdx < proxyStopIdx) {
		t.Fatalf("Destroy teardown order wrong (container MUST be removed before unblock/proxy stop): %v", evOrder)
	}
	fw.mu.Lock()
	_, stillBlocked = fw.blockedIPs["sbx_al"]
	fw.mu.Unlock()
	if stillBlocked || mgr.proxy.Running() || len(mgr.preview.ActivePreviews("sbx_al")) != 0 {
		t.Fatalf("destroy cleanup incomplete: blocked=%v proxy=%v previews=%d",
			stillBlocked, mgr.proxy.Running(), len(mgr.preview.ActivePreviews("sbx_al")))
	}

	// 4. Stale blocked IP reused by a new internet sandbox is cleared on Create (no blackhole!).
	_ = fw.SetSandboxBlockedFwdIPs(ctx, "sbx_stale", []netip.Addr{reusedIP})
	rt.ips["sbx_inet"] = []netip.Addr{reusedIP}
	if _, err := mgr.Create(ctx, &agentpb.CreateSandbox{
		SandboxId: "sbx_inet", OrgId: "org_owner", Image: "alpine:3.21", NetworkMode: "internet",
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("internet create err = %v", err)
	}
	fw.mu.Lock()
	_, staleStillBlocked := fw.blockedIPs["sbx_stale"]
	fw.mu.Unlock()
	if staleStillBlocked {
		t.Fatal("stale blocked IP entry was not cleared when reused by internet sandbox")
	}

	// 5. Watchdog reapExpired failure leaves blocked IP intact until container removal succeeds.
	rt.ips["sbx_exp_al"] = []netip.Addr{netip.MustParseAddr("172.30.0.99")}
	_ = fw.SetSandboxBlockedFwdIPs(ctx, "sbx_exp_al", []netip.Addr{netip.MustParseAddr("172.30.0.99")})
	rt.reapErr = errors.New("engine error")
	mgr.trackDeadline("sbx_exp_al", "cid-sbx_exp_al", time.Now().Add(-time.Second).Unix())
	mgr.reapExpired(ctx)
	fw.mu.Lock()
	_, expStillBlocked := fw.blockedIPs["sbx_exp_al"]
	fw.mu.Unlock()
	if !expStillBlocked {
		t.Fatal("failed reapExpired unblocked allowlist IP while container still exists")
	}
	rt.reapErr = nil
	mgr.wdMu.Lock()
	dl := mgr.deadlines["sbx_exp_al"]
	dl.retryAt = time.Time{}
	mgr.deadlines["sbx_exp_al"] = dl
	mgr.wdMu.Unlock()
	mgr.reapExpired(ctx)
	fw.mu.Lock()
	_, expStillBlocked = fw.blockedIPs["sbx_exp_al"]
	fw.mu.Unlock()
	if expStillBlocked {
		t.Fatal("successful reapExpired did not clear blocked IP")
	}
}

func TestSandboxPerSandboxFileOpCapPreventsCrossTenantStarvation(t *testing.T) {
	// H5: One stalled sandbox can occupy at most 2 of the 8 node-wide file/snapshot slots,
	// so another tenant's sandbox completes immediately without starvation.
	ctx := context.Background()
	rt := newFakeSandboxRuntime()
	rt.fileDelayBySbx = map[string]time.Duration{
		"sbx_noisy": 120 * time.Millisecond,
		"sbx_fast":  0,
	}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mgr.FileOp(ctx, &agentpb.SandboxFileOp{SandboxId: "sbx_noisy", OrgId: "org_noisy", Op: "read", Path: "/home/user/a"})
		}()
	}
	// Let noisy tenant saturate its per-sandbox cap (2).
	time.Sleep(25 * time.Millisecond)
	if inFlight := rt.fileInFlight.Load(); inFlight > sandboxPerSandboxFileOps {
		t.Fatalf("noisy sandbox exceeded per-sandbox cap: inFlight=%d cap=%d", inFlight, sandboxPerSandboxFileOps)
	}

	// Second tenant MUST finish immediately while noisy tenant's ops are still sleeping.
	start := time.Now()
	if _, err := mgr.FileOp(ctx, &agentpb.SandboxFileOp{SandboxId: "sbx_fast", OrgId: "org_other", Op: "read", Path: "/home/user/b"}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 60*time.Millisecond {
		t.Fatalf("other tenant was starved by noisy sandbox: took %v", elapsed)
	}
	wg.Wait()
}

func TestSandboxEgressProxyHardeningH7(t *testing.T) {
	// H7: Domain Fronting rejection, NAT64/6to4/WireServer/IPv4-mapped denial,
	// CONNECT tunnel per-sandbox/global caps, forced close on Unregister, idle timeout,
	// and concurrent Register/Unregister serialization without stale port-0 updates.
	ctx := context.Background()

	// 1. Dial deny check across IPv4-mapped, IPv4-compatible, NAT64 (well-known & local), 6to4, WireServer.
	p := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: false}, nil)
	defer p.Close()
	denied := []string{
		"168.63.129.16:80",
		"[::ffff:168.63.129.16]:80",
		"[::168.63.129.16]:80",
		"[64:ff9b::a83f:8110]:80",
		"[64:ff9b:1::a83f:8110]:80",
		"[2002:a83f:8110::1]:80",
		"[64:ff9b::a00:1]:443",
		"[64:ff9b:1::c0a8:101]:443",
		"[64:ff9b::7f00:1]:443",
		"[2002:a9fe:a9fe::1]:80",
		"169.254.169.254:80",
		"10.0.0.1:443",
		"100.64.0.1:443",
	}
	for _, addr := range denied {
		if err := p.control(ctx, "tcp", addr, nil); !errors.Is(err, netguard.ErrNotAllowed) {
			t.Errorf("control(%q) = %v, want ErrNotAllowed", addr, err)
		}
	}
	if err := p.control(ctx, "tcp", "140.82.112.3:443", nil); err != nil {
		t.Errorf("control(public IP) refused: %v", err)
	}

	// 2. Domain Fronting: HTTP request with URL host in allowlist but mismatched Host header -> 403!
	p.mu.Lock()
	p.entries["sbx_df"] = allowlistEntry{token: "tok123", domains: []string{"allowed.example"}}
	p.mu.Unlock()
	creds := "Basic " + base64.StdEncoding.EncodeToString([]byte("sbx_df:tok123"))

	reqFront := httptest.NewRequest(http.MethodGet, "http://allowed.example/path", nil)
	reqFront.Host = "evil.example"
	reqFront.Header.Set("Proxy-Authorization", creds)
	rec := httptest.NewRecorder()
	p.serveHTTP(rec, reqFront)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("domain fronting status = %d, want 403", rec.Code)
	}

	// Non-matching Host port with matching hostname is allowed to proceed (fails only if upstream unreachable).
	if got := requestHostOnly("Allowed.Example:8080"); got != "allowed.example" {
		t.Fatalf("requestHostOnly = %q", got)
	}

	// 3. CONNECT tunnel tracking: per-sandbox cap, total cap, and forced close on Unregister!
	p.maxPerSandbox = 2
	p.maxTotal = 3
	p.mu.Lock()
	p.entries["sbx_t1"] = allowlistEntry{token: "t1", domains: []string{"a.example"}}
	p.entries["sbx_t2"] = allowlistEntry{token: "t2", domains: []string{"a.example"}}
	p.mu.Unlock()

	if !p.reserveTunnel("sbx_t1") || !p.reserveTunnel("sbx_t1") {
		t.Fatal("first two tunnels for sbx_t1 should succeed")
	}
	if p.reserveTunnel("sbx_t1") {
		t.Fatal("third tunnel for sbx_t1 exceeded per-sandbox cap of 2")
	}
	if !p.reserveTunnel("sbx_t2") {
		t.Fatal("first tunnel for sbx_t2 should succeed within total cap 3")
	}
	if p.reserveTunnel("sbx_t2") {
		t.Fatal("fourth total tunnel exceeded global cap of 3")
	}

	c1a, c1b := net.Pipe()
	u1a, u1b := net.Pipe()
	defer c1b.Close()
	defer u1b.Close()
	pair := &tunnelPair{client: c1a, up: u1a}
	if !p.attachTunnel("sbx_t1", pair) {
		t.Fatal("attachTunnel failed")
	}
	// Unregister MUST forcibly close both ends of every active CONNECT tunnel!
	p.Unregister(ctx, "sbx_t1")
	_ = c1b.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 8)
	if _, err := c1b.Read(buf); err == nil {
		t.Fatal("active CONNECT client pipe was not closed on Unregister")
	}
	_ = u1b.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := u1b.Read(buf); err == nil {
		t.Fatal("active CONNECT upstream pipe was not closed on Unregister")
	}

	// 4. Idle timeout closes silent tunnel pipes cleanly.
	ia1, ia2 := net.Pipe()
	ib1, ib2 := net.Pipe()
	defer ia2.Close()
	defer ib2.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		bridgeTCPIdle(ia1, ia1, ib1, 40*time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bridgeTCPIdle did not terminate idle connection within timeout")
	}

	// 5. Concurrent Register / Unregister serialization never emits stale port 0 while active.
	var fwMu sync.Mutex
	var lastProxies []eastwest.BridgePort
	pRace := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: true}, nil)
	defer pRace.Close()
	pRace.onProxies = func(_ context.Context, proxies []eastwest.BridgePort) error {
		fwMu.Lock()
		lastProxies = append([]eastwest.BridgePort(nil), proxies...)
		fwMu.Unlock()
		return nil
	}
	gw := netip.MustParseAddr("127.0.0.1")
	if _, err := pRace.Register(ctx, "sbx_keep", []string{"pypi.org"}, gw); err != nil {
		t.Fatal(err)
	}
	var rwg sync.WaitGroup
	for i := range 10 {
		rwg.Add(1)
		id := fmt.Sprintf("sbx_churn_%d", i)
		go func() {
			defer rwg.Done()
			if _, err := pRace.Register(ctx, id, []string{"pypi.org"}, gw); err == nil {
				pRace.Unregister(ctx, id)
			}
		}()
	}
	rwg.Wait()
	fwMu.Lock()
	activePorts := len(lastProxies)
	fwMu.Unlock()
	if !pRace.Running() || activePorts != 1 {
		t.Fatalf("after concurrent churn while sbx_keep active: running=%v lastProxies=%v", pRace.Running(), lastProxies)
	}
}

func TestSandboxPreviewForwarderHardeningM2(t *testing.T) {
	// M2: Unexpose rejects empty orgID; connection caps enforce per-sandbox and global limits;
	// idle preview connections are closed after idleTimeout.
	fwd := newSandboxPreviewForwarder(slog.New(slog.DiscardHandler), func() string { return "127.0.0.1" })
	defer fwd.Close()
	fwd.maxConnsPerSandbox = 2
	fwd.maxTotalConns = 3
	fwd.idleTimeout = 40 * time.Millisecond

	if _, _, err := fwd.Expose("sbx_1", "org_a", 3000, netip.MustParseAddr("172.30.0.5")); err != nil {
		t.Fatal(err)
	}
	// Empty orgID MUST be rejected (cannot bypass tenant ownership check).
	if err := fwd.Unexpose("sbx_1", "", 3000); err == nil {
		t.Fatal("Unexpose accepted empty orgID")
	}
	// Wrong orgID MUST be rejected and binding must stay active.
	if err := fwd.Unexpose("sbx_1", "org_b", 3000); err == nil {
		t.Fatal("Unexpose accepted wrong orgID")
	}
	if len(fwd.ActivePreviews("sbx_1")) != 1 {
		t.Fatal("binding disappeared after rejected Unexpose")
	}

	// Per-sandbox and global connection slot caps.
	if !fwd.acquireConnSlot("sbx_1") || !fwd.acquireConnSlot("sbx_1") {
		t.Fatal("first two preview conn slots should succeed")
	}
	if fwd.acquireConnSlot("sbx_1") {
		t.Fatal("third slot exceeded per-sandbox cap of 2")
	}
	if !fwd.acquireConnSlot("sbx_2") {
		t.Fatal("first slot for sbx_2 should succeed within total cap 3")
	}
	if fwd.acquireConnSlot("sbx_2") {
		t.Fatal("fourth total slot exceeded global cap of 3")
	}
	fwd.releaseConnSlot("sbx_1")
	if !fwd.acquireConnSlot("sbx_2") {
		t.Fatal("slot should be available after release")
	}
	fwd.releaseConnSlot("sbx_1")
	fwd.releaseConnSlot("sbx_2")
	fwd.releaseConnSlot("sbx_2")

	// Owner Unexpose succeeds.
	if err := fwd.Unexpose("sbx_1", "org_a", 3000); err != nil {
		t.Fatalf("owner Unexpose failed: %v", err)
	}
	if len(fwd.ActivePreviews("sbx_1")) != 0 {
		t.Fatal("binding remained after owner Unexpose")
	}
}

func TestListenSandboxProxy(t *testing.T) {
	ln, err := listenSandboxProxy(netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil {
		t.Fatalf("listenSandboxProxy loopback failed: %v", err)
	}
	_ = ln.Close()

	if runtime.GOOS == "linux" {
		// On Linux (Podman netavark creates bridge IPs lazily on container start), IP_FREEBIND
		// must allow binding a non-local bridge gateway IP before the interface exists.
		ln2, err := listenSandboxProxy(netip.MustParseAddr("198.18.254.1"), 0)
		if err != nil {
			t.Fatalf("listenSandboxProxy non-local IP_FREEBIND failed: %v", err)
		}
		defer ln2.Close()
		addr, ok := ln2.Addr().(*net.TCPAddr)
		if !ok || addr.Port <= 0 || addr.IP.String() != "198.18.254.1" {
			t.Fatalf("unexpected bound address: %v", ln2.Addr())
		}
	}
}

func TestSandboxCreateFirewallBeforeSnapshotAndRollback(t *testing.T) {
	ctx := context.Background()
	rt := newFakeSandboxRuntime()
	fw := &fakeSandboxFirewall{isolated: true}

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	rt.onEvent = record
	fw.onEvent = record

	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{AllowLocal: true}, nil)
	defer mgr.Close()

	// 1. Success path: SetSandboxBlockedFwdIPs MUST run BEFORE snapshot restore!
	_, err := mgr.Create(ctx, &agentpb.CreateSandbox{
		SandboxId:        "sbx_snap_ok",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		NetworkMode:      "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		SnapshotS3:       &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "b"},
		SnapshotKey:      "org_a/snap_1.tar.gz",
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	evCopy := append([]string(nil), events...)
	mu.Unlock()
	blockIdx := slices.Index(evCopy, "block:sbx_snap_ok")
	restoreIdx := slices.Index(evCopy, "restore:sbx_snap_ok")
	if blockIdx < 0 || restoreIdx < 0 || blockIdx >= restoreIdx {
		t.Fatalf("expected firewall block BEFORE snapshot restore, got events=%v", evCopy)
	}

	// 2. Restore failure rollback: container MUST be removed FIRST, then firewall unblocked & proxy unregistered.
	mu.Lock()
	events = nil
	mu.Unlock()
	rt.restoreErr = errors.New("corrupt snapshot")
	_, err = mgr.Create(ctx, &agentpb.CreateSandbox{
		SandboxId:        "sbx_snap_fail",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		NetworkMode:      "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		SnapshotS3:       &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "b"},
		SnapshotKey:      "org_a/snap_bad.tar.gz",
	})
	if err == nil || !strings.Contains(err.Error(), "corrupt snapshot") {
		t.Fatalf("expected restore error, got %v", err)
	}
	mu.Lock()
	failEvents := append([]string(nil), events...)
	mu.Unlock()
	bIdx := slices.Index(failEvents, "block:sbx_snap_fail")
	rIdx := slices.Index(failEvents, "restore:sbx_snap_fail")
	rmIdx := slices.Index(failEvents, "rollback_remove:sbx_snap_fail")
	ubIdx := slices.Index(failEvents, "unblock:sbx_snap_fail")
	if bIdx < 0 || rIdx < 0 || rmIdx < 0 || ubIdx < 0 || !(bIdx < rIdx && rIdx < rmIdx && rmIdx < ubIdx) {
		t.Fatalf("rollback event ordering wrong: %v", failEvents)
	}
	fw.mu.Lock()
	_, stillBlocked := fw.blockedIPs["sbx_snap_fail"]
	fw.mu.Unlock()
	if stillBlocked {
		t.Fatal("failed sandbox remained blocked after rollback removed container")
	}
}

func TestSandboxProxyRegisterIdempotentPreservesToken(t *testing.T) {
	ctx := context.Background()
	gw := netip.MustParseAddr("127.0.0.1")

	p := newSandboxEgressProxy(slog.New(slog.DiscardHandler), netguard.Policy{AllowLocal: false}, nil)
	defer p.Close()

	cfg1, err := p.RegisterOnBridge(ctx, "sbx_idem", []string{"pypi.org"}, "bsx-egress", gw)
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent retry on the same bridge/gateway MUST preserve the token (and still update domains).
	cfg2, err := p.RegisterOnBridge(ctx, "sbx_idem", []string{"pypi.org", "api.github.com"}, "bsx-egress", gw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Password != cfg1.Password || cfg2.URL != cfg1.URL {
		t.Fatalf("idempotent RegisterOnBridge rotated token: first=%q second=%q", cfg1.Password, cfg2.Password)
	}
	// Verify original credentials authenticate and see updated allowlist.
	req := httptest.NewRequest(http.MethodGet, "http://api.github.com/", nil)
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cfg1.Username+":"+cfg1.Password)))
	if id, doms, ok := p.authenticate(req); !ok || id != "sbx_idem" || !slices.Contains(doms, "api.github.com") {
		t.Fatalf("authenticate after idempotent retry failed: ok=%v id=%q doms=%v", ok, id, doms)
	}

	// After Unregister, a fresh RegisterOnBridge generates a new token.
	p.Unregister(ctx, "sbx_idem")
	cfg3, err := p.RegisterOnBridge(ctx, "sbx_idem", []string{"pypi.org"}, "bsx-egress", gw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg3.Password == cfg1.Password {
		t.Fatal("re-registration after Unregister reused old token")
	}

	// End-to-end via sandboxManager.Create idempotent retry.
	rt := newFakeSandboxRuntime()
	fw := &fakeSandboxFirewall{isolated: true}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, fw, nil, func() string { return "127.0.0.1" }, netguard.Policy{AllowLocal: true}, nil)
	defer mgr.Close()
	createReq := &agentpb.CreateSandbox{
		SandboxId:        "sbx_retry",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		NetworkMode:      "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	if _, err := mgr.Create(ctx, createReq); err != nil {
		t.Fatal(err)
	}
	firstTok := rt.lastProxy.Password
	if _, err := mgr.Create(ctx, createReq); err != nil {
		t.Fatal(err)
	}
	if rt.lastProxy.Password != firstTok {
		t.Fatalf("idempotent Create rotated proxy token: first=%q second=%q", firstTok, rt.lastProxy.Password)
	}
}

func TestSandboxUsageBoundedBySessionContext(t *testing.T) {
	rt := newFakeSandboxRuntime()
	rt.snapDelay = 5 * time.Second // occupies per-sandbox op slots during snapshot
	results := make(chan *agentpb.CommandResult, 8)
	send := func(_ context.Context, m *agentpb.AgentMessage) bool {
		if r := m.GetResult(); r != nil {
			results <- r
		}
		return true
	}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, send)
	defer mgr.Close()

	d := &dispatcher{
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		cache:     newResultCache(time.Minute),
		cmdSem:    make(chan struct{}, 4),
		logSem:    make(chan struct{}, 4),
		send:      send,
		streams:   map[string]context.CancelFunc{},
		sandboxes: mgr,
	}

	// Occupy both per-sandbox slots (sandboxPerSandboxFileOps = 2) with long snapshots.
	snapCtx, snapCancel := context.WithCancel(context.Background())
	defer snapCancel()
	for i := range sandboxPerSandboxFileOps {
		go func(idx int) {
			_, _ = mgr.Snapshot(snapCtx, &agentpb.SandboxSnapshotOp{
				SandboxId: "sbx_busy", OrgId: "org_a", SnapshotId: fmt.Sprintf("sn_%d", idx),
			})
		}(i)
	}
	deadline := time.Now().Add(time.Second)
	for rt.snapInFlight.Load() < sandboxPerSandboxFileOps && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rt.snapInFlight.Load() < sandboxPerSandboxFileOps {
		t.Fatalf("expected %d snapshots in flight, got %d", sandboxPerSandboxFileOps, rt.snapInFlight.Load())
	}

	// Dispatch PanelMessage_SandboxUsage with a cancellable sessCtx while agentCtx stays alive.
	agentCtx := context.Background()
	sessCtx, sessCancel := context.WithCancel(context.Background())
	d.handle(agentCtx, sessCtx, &agentpb.PanelMessage{
		RequestId: "usage-blocked-1",
		Cmd: &agentpb.PanelMessage_SandboxUsage{SandboxUsage: &agentpb.SandboxUsage{
			SandboxId: "sbx_busy", OrgId: "org_a",
		}},
	})
	time.Sleep(25 * time.Millisecond)
	// Cancelling sessCtx MUST unblock SandboxUsage immediately without waiting for the 5s snapshot!
	start := time.Now()
	sessCancel()
	select {
	case res := <-results:
		if res.GetRequestId() != "usage-blocked-1" || res.GetOk() {
			t.Fatalf("unexpected usage result on sessCtx cancel: %+v", res)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("SandboxUsage took %v to cancel after sessCtx closed", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("PanelMessage_SandboxUsage remained stuck behind snapshot after sessCtx cancellation")
	}
}

func TestHeartbeatLoopBoundsSlowSandboxStats(t *testing.T) {
	rt := newFakeSandboxRuntime()
	var sawDeadline atomic.Bool
	rt.statsFn = func(ctx context.Context) ([]*agentpb.SandboxStats, error) {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= 5*time.Second {
			sawDeadline.Store(true)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()
	mgr.trackDeadline("sbx_slow", "cid-sbx_slow", time.Now().Add(time.Hour).Unix())

	a := &agent{
		cfg:  Config{HeartbeatInterval: 100 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)},
		log:  slog.New(slog.DiscardHandler),
		rt:   rt,
		node: &nodeMetrics{},
		mesh: &meshNode{backend: "127.0.0.1"},
		disp: &dispatcher{sandboxes: mgr},
	}
	sess := &session{beats: make(chan *agentpb.AgentMessage, 4), out: make(chan *agentpb.AgentMessage, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.heartbeatLoop(ctx, sess)
	}()

	select {
	case msg := <-sess.beats:
		if msg.GetHeartbeat() == nil {
			t.Fatalf("expected heartbeat message, got %+v", msg)
		}
		if !sawDeadline.Load() {
			t.Fatal("SandboxStats was called without a bounded deadline in heartbeatLoop")
		}
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("heartbeatLoop stalled behind slow SandboxStats")
	}
	cancel()
	<-done
}

func TestCreateSandboxDispatchRedactsNonPublicEnvSecrets(t *testing.T) {
	rt := newFakeSandboxRuntime()
	rt.createErr = errors.New("boom port=sk_live_port_sec prev=https://u:prevpass@host pr=ghp_pr_sec berth=berth_sec np=np_sec")
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()
	d := &dispatcher{
		log:       slog.New(slog.DiscardHandler),
		rt:        rt,
		cache:     newResultCache(time.Minute),
		cmdSem:    make(chan struct{}, 4),
		logSem:    make(chan struct{}, 4),
		streams:   map[string]context.CancelFunc{},
		sandboxes: mgr,
	}
	res := d.run(context.Background(), "req-red", &agentpb.PanelMessage{
		RequestId: "req-red",
		Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: &agentpb.CreateSandbox{
			SandboxId:        "sbx_red",
			OrgId:            "org_a",
			Image:            "alpine:3.21",
			NetworkMode:      "isolated",
			HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
			Env: map[string]string{
				"PORT":        "sk_live_port_sec",
				"PREVIEW_URL": "https://u:prevpass@host",
				"PR_NUMBER":   "ghp_pr_sec",
				"BERTH":       "berth_sec",
				"NO_PROXY":    "np_sec",
			},
		}},
	})
	if res.GetOk() {
		t.Fatal("expected error result")
	}
	for _, leaked := range []string{"sk_live_port_sec", "prevpass", "ghp_pr_sec", "berth_sec", "np_sec"} {
		if strings.Contains(res.GetError(), leaked) {
			t.Fatalf("CreateSandbox error leaked %q: %q", leaked, res.GetError())
		}
	}
}

func TestSandboxWatchdogExemptsPausedAcrossSeedAndSync(t *testing.T) {
	rt := newFakeSandboxRuntime()
	mgr := newSandboxManager(slog.New(slog.DiscardHandler), rt, nil, nil, nil, netguard.Policy{}, nil)
	defer mgr.Close()

	past := time.Now().Add(-time.Hour).Unix()
	pausedList := []*agentpb.RunningSandbox{
		{
			SandboxId:    "sbx_paused1",
			OrgId:        "org_a",
			ContainerId:  "cid_paused1",
			State:        "paused",
			DeadlineUnix: past,
		},
	}

	// Both startup seeding and Hello sync must skip paused sandboxes so the watchdog never
	// reaps retained checkpoint containers across reconnects or restarts (Codex #7).
	mgr.seedDeadlines(pausedList)
	if got := mgr.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after seedDeadlines(paused) = %d, want 0", got)
	}
	mgr.syncDeadlines(pausedList, time.Now())
	if got := mgr.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after syncDeadlines(paused) = %d, want 0", got)
	}
	mgr.reapExpired(context.Background())
	rt.mu.Lock()
	reaped := append([]string(nil), rt.expiredReaped...)
	rt.mu.Unlock()
	if len(reaped) != 0 {
		t.Fatalf("paused sandbox was reaped by watchdog: %v", reaped)
	}
}
