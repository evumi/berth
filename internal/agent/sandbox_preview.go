package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	defaultPreviewMaxConnsPerSandbox = 64
	defaultPreviewMaxTotalConns      = 512
	defaultPreviewIdleTimeout        = 2 * time.Minute
)

type previewKey struct {
	sandboxID     string
	containerPort int
}

type previewBinding struct {
	sandboxID   string
	orgID       string
	hostPort    int
	backendAddr string
	targetAddr  string
	ln          net.Listener

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
}

func (b *previewBinding) close() {
	b.connsMu.Lock()
	if b.closed {
		b.connsMu.Unlock()
		return
	}
	b.closed = true
	conns := make([]net.Conn, 0, len(b.conns))
	for c := range b.conns {
		conns = append(conns, c)
	}
	b.conns = nil
	b.connsMu.Unlock()

	_ = b.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (b *previewBinding) track(c net.Conn) bool {
	b.connsMu.Lock()
	defer b.connsMu.Unlock()
	if b.closed {
		return false
	}
	if b.conns == nil {
		b.conns = map[net.Conn]struct{}{}
	}
	b.conns[c] = struct{}{}
	return true
}

func (b *previewBinding) untrack(c net.Conn) {
	b.connsMu.Lock()
	delete(b.conns, c)
	b.connsMu.Unlock()
}

// sandboxPreviewForwarder manages on-demand P1a TCP listeners bound on the node's backend IP
// that forward to a running sandbox container's port on bsx-+. Zero goroutines run when no
// preview ports are exposed.
type sandboxPreviewForwarder struct {
	log                *slog.Logger
	backendIP          func() string
	maxConnsPerSandbox int
	maxTotalConns      int
	idleTimeout        time.Duration

	mu       sync.Mutex
	bindings map[previewKey]*previewBinding

	connMu       sync.Mutex
	sandboxConns map[string]int
	totalConns   int
}

func newSandboxPreviewForwarder(log *slog.Logger, backendIP func() string) *sandboxPreviewForwarder {
	if log == nil {
		log = slog.Default()
	}
	if backendIP == nil {
		backendIP = func() string { return "127.0.0.1" }
	}
	return &sandboxPreviewForwarder{
		log:                log,
		backendIP:          backendIP,
		maxConnsPerSandbox: defaultPreviewMaxConnsPerSandbox,
		maxTotalConns:      defaultPreviewMaxTotalConns,
		idleTimeout:        defaultPreviewIdleTimeout,
		bindings:           map[previewKey]*previewBinding{},
		sandboxConns:       map[string]int{},
	}
}

// ActivePreviews returns all live preview bindings for sandboxID, sorted by container_port (C4).
func (f *sandboxPreviewForwarder) ActivePreviews(sandboxID string) []*agentpb.RunningSandboxPreview {
	if f == nil || sandboxID == "" {
		return nil
	}
	f.mu.Lock()
	var out []*agentpb.RunningSandboxPreview
	for k, b := range f.bindings {
		if k.sandboxID != sandboxID {
			continue
		}
		out = append(out, &agentpb.RunningSandboxPreview{
			ContainerPort: int32(k.containerPort),
			HostPort:      int32(b.hostPort),
			BackendAddr:   b.backendAddr,
		})
	}
	f.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].GetContainerPort() < out[j].GetContainerPort() })
	return out
}

// Expose binds <backend_ip>:0 and forwards TCP traffic to containerIP:containerPort.
// Calling Expose again for the same (sandboxID, orgID, containerPort) is idempotent.
func (f *sandboxPreviewForwarder) Expose(sandboxID, orgID string, containerPort int, containerIP netip.Addr) (int, string, error) {
	if sandboxID == "" || orgID == "" {
		return 0, "", errors.New("sandbox_id and org_id are required")
	}
	if containerPort < 1 || containerPort > 65535 {
		return 0, "", fmt.Errorf("invalid container_port %d", containerPort)
	}
	if !containerIP.IsValid() {
		return 0, "", errors.New("sandbox has no container IP")
	}
	key := previewKey{sandboxID: sandboxID, containerPort: containerPort}

	f.mu.Lock()
	if cur, ok := f.bindings[key]; ok {
		if cur.orgID != orgID {
			f.mu.Unlock()
			return 0, "", errors.New("sandbox not found")
		}
		hp, addr := cur.hostPort, cur.backendAddr
		f.mu.Unlock()
		return hp, addr, nil
	}
	count := 0
	for k := range f.bindings {
		if k.sandboxID == sandboxID {
			count++
		}
	}
	if count >= core.MaxSandboxPreviewPorts {
		f.mu.Unlock()
		return 0, "", fmt.Errorf("sandbox already exposes the maximum of %d preview ports", core.MaxSandboxPreviewPorts)
	}
	f.mu.Unlock()

	bindIP := f.backendIP()
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return 0, "", fmt.Errorf("bind sandbox preview listener on %s: %w", bindIP, err)
	}
	hostPort := ln.Addr().(*net.TCPAddr).Port
	backendAddr := net.JoinHostPort(bindIP, strconv.Itoa(hostPort))
	targetAddr := net.JoinHostPort(containerIP.Unmap().String(), strconv.Itoa(containerPort))
	b := &previewBinding{
		sandboxID:   sandboxID,
		orgID:       orgID,
		hostPort:    hostPort,
		backendAddr: backendAddr,
		targetAddr:  targetAddr,
		ln:          ln,
	}

	f.mu.Lock()
	if cur, ok := f.bindings[key]; ok {
		f.mu.Unlock()
		_ = ln.Close()
		if cur.orgID != orgID {
			return 0, "", errors.New("sandbox not found")
		}
		return cur.hostPort, cur.backendAddr, nil
	}
	// Re-check limit under lock against concurrent expose calls.
	count = 0
	for k := range f.bindings {
		if k.sandboxID == sandboxID {
			count++
		}
	}
	if count >= core.MaxSandboxPreviewPorts {
		f.mu.Unlock()
		_ = ln.Close()
		return 0, "", fmt.Errorf("sandbox already exposes the maximum of %d preview ports", core.MaxSandboxPreviewPorts)
	}
	f.bindings[key] = b
	f.mu.Unlock()

	go f.serve(b)
	return hostPort, backendAddr, nil
}

// Unexpose closes the listener and active connections for one sandbox port. Idempotent.
// Both sandboxID and orgID are required so empty orgID can never bypass tenant isolation (M2).
func (f *sandboxPreviewForwarder) Unexpose(sandboxID, orgID string, containerPort int) error {
	if sandboxID == "" || orgID == "" {
		return errors.New("sandbox_id and org_id are required")
	}
	key := previewKey{sandboxID: sandboxID, containerPort: containerPort}
	f.mu.Lock()
	b, ok := f.bindings[key]
	if ok && b.orgID != orgID {
		f.mu.Unlock()
		return errors.New("sandbox not found")
	}
	if ok {
		delete(f.bindings, key)
	}
	f.mu.Unlock()
	if ok {
		b.close()
	}
	return nil
}

// UnexposeAll closes every preview port listener belonging to sandboxID.
func (f *sandboxPreviewForwarder) UnexposeAll(sandboxID string) {
	f.mu.Lock()
	var victim []*previewBinding
	for k, b := range f.bindings {
		if k.sandboxID == sandboxID {
			victim = append(victim, b)
			delete(f.bindings, k)
		}
	}
	f.mu.Unlock()
	for _, b := range victim {
		b.close()
	}
}

// Close closes every preview listener and active connection on agent shutdown.
func (f *sandboxPreviewForwarder) Close() {
	f.mu.Lock()
	victim := make([]*previewBinding, 0, len(f.bindings))
	for k, b := range f.bindings {
		victim = append(victim, b)
		delete(f.bindings, k)
	}
	f.mu.Unlock()
	for _, b := range victim {
		b.close()
	}
}

func (f *sandboxPreviewForwarder) acquireConnSlot(sandboxID string) bool {
	maxPer := f.maxConnsPerSandbox
	if maxPer <= 0 {
		maxPer = defaultPreviewMaxConnsPerSandbox
	}
	maxTot := f.maxTotalConns
	if maxTot <= 0 {
		maxTot = defaultPreviewMaxTotalConns
	}
	f.connMu.Lock()
	defer f.connMu.Unlock()
	if f.sandboxConns == nil {
		f.sandboxConns = map[string]int{}
	}
	if f.sandboxConns[sandboxID] >= maxPer || f.totalConns >= maxTot {
		return false
	}
	f.sandboxConns[sandboxID]++
	f.totalConns++
	return true
}

func (f *sandboxPreviewForwarder) releaseConnSlot(sandboxID string) {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	if f.sandboxConns[sandboxID] > 0 {
		f.sandboxConns[sandboxID]--
		if f.sandboxConns[sandboxID] == 0 {
			delete(f.sandboxConns, sandboxID)
		}
	}
	if f.totalConns > 0 {
		f.totalConns--
	}
}

func (f *sandboxPreviewForwarder) serve(b *previewBinding) {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		if !f.acquireConnSlot(b.sandboxID) {
			_ = c.Close()
			continue
		}
		if !b.track(c) {
			f.releaseConnSlot(b.sandboxID)
			_ = c.Close()
			return
		}
		go func(src net.Conn) {
			defer f.releaseConnSlot(b.sandboxID)
			defer b.untrack(src)
			dst, err := dialer.Dial("tcp", b.targetAddr)
			if err != nil {
				_ = src.Close()
				return
			}
			if !b.track(dst) {
				_ = dst.Close()
				_ = src.Close()
				return
			}
			defer b.untrack(dst)
			timeout := f.idleTimeout
			if timeout <= 0 {
				timeout = defaultPreviewIdleTimeout
			}
			bridgeTCPIdle(src, src, dst, timeout)
		}(c)
	}
}
