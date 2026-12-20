package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// panelEndpointsFile holds the panel addresses the panel pushed, relative to the data dir.
const panelEndpointsFile = "panel-endpoints.json"

// maxPanelEndpoints bounds the pushed list: every address is one dial in the rotation.
const maxPanelEndpoints = 8

// maxRetiredEndpoints bounds the retired list, like the panel's own cap.
const maxRetiredEndpoints = 16

// panelEndpoints is the dial order: the control plane's mesh address once this node joined
// the mesh, the pushed addresses, then agent.env's panel address.
type panelEndpoints struct {
	path      string
	panelAddr string

	mu     sync.Mutex
	pushed []string
	// meshControl is the control plane's own mesh address (host:port) the panel pushed, "" when
	// there is none (docs/CONTROL-PLANE-OVER-MESH.md).
	meshControl string
	// retired are addresses of a control plane that is gone for good. They are never dialed,
	// not even when they are the --panel flag's address.
	retired []string
	// current is the address of the stream in use ("" none); the panel cannot retire it.
	current string
	// emptyWarnedVer is the version whose "retiring would leave nothing to dial" warning was logged.
	emptyWarnedVer uint64
	log            *slog.Logger // nil: no logging
	// version changes with every set, so the reconnect loop restarts at the first address.
	version uint64
}

type panelEndpointsFileData struct {
	Addrs       []string `json:"addrs"`
	MeshControl string   `json:"mesh_control,omitempty"`
	Retired     []string `json:"retired,omitempty"` // absent in files written by older agents
}

func openPanelEndpoints(dataDir, panelAddr string) (*panelEndpoints, error) {
	p := &panelEndpoints{path: filepath.Join(dataDir, panelEndpointsFile), panelAddr: panelAddr}
	b, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read panel endpoints: %w", err)
	}
	var f panelEndpointsFileData
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse panel endpoints: %w", err)
	}
	addrs, err := validPanelEndpoints(f.Addrs)
	if err != nil {
		return nil, fmt.Errorf("panel endpoints file: %w", err)
	}
	if f.MeshControl != "" {
		if err := checkPanelEndpoint(f.MeshControl); err != nil {
			return nil, fmt.Errorf("panel endpoints file: mesh control: %w", err)
		}
	}
	retired, err := validRetiredEndpoints(f.Retired)
	if err != nil {
		return nil, fmt.Errorf("panel endpoints file: retired: %w", err)
	}
	p.pushed, p.meshControl, p.retired = addrs, f.MeshControl, retired
	return p, nil
}

// set is apply without retired addresses (they are cleared).
func (p *panelEndpoints) set(addrs []string, meshControl string) error {
	return p.apply(addrs, meshControl, nil)
}

// apply validates addrs, the mesh control address ("" none) and the retired addresses,
// persists them and makes them the next dial order. On error nothing changes. A retired entry
// that the same message lists as live, or that this agent's current stream runs on, is
// ignored: the panel's live list wins and a stream is never cut off by its own panel.
func (p *panelEndpoints) apply(addrs []string, meshControl string, retired []string) error {
	valid, err := validPanelEndpoints(addrs)
	if err != nil {
		return err
	}
	if meshControl != "" {
		if err := checkPanelEndpoint(meshControl); err != nil {
			return fmt.Errorf("mesh control: %w", err)
		}
	}
	ret, err := validRetiredEndpoints(retired)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ret = slices.DeleteFunc(ret, func(r string) bool {
		n := normPanelAddr(r)
		switch {
		case meshControl != "" && normPanelAddr(meshControl) == n,
			slices.ContainsFunc(valid, func(a string) bool { return normPanelAddr(a) == n }):
			p.logWarn("ignoring retired panel address that the same push lists as live", "addr", r)
			return true
		case p.current != "" && normPanelAddr(p.current) == n:
			p.logWarn("ignoring retired panel address this node is connected on", "addr", r)
			return true
		}
		return false
	})
	if slices.Equal(p.pushed, valid) && p.meshControl == meshControl && slices.Equal(p.retired, ret) {
		return nil // nothing to write; the dial order does not restart either
	}
	b, err := json.Marshal(panelEndpointsFileData{Addrs: valid, MeshControl: meshControl, Retired: ret})
	if err != nil {
		return err
	}
	if err := writePanelEndpoints(p.path, b); err != nil {
		return err
	}
	changed := !slices.Equal(p.retired, ret)
	p.pushed, p.meshControl, p.retired = valid, meshControl, ret
	p.version++
	if changed {
		p.logFlagRetiredLocked()
	}
	return nil
}

// noteDialed records the address the current stream was dialed on.
func (p *panelEndpoints) noteDialed(addr string) {
	p.mu.Lock()
	p.current = addr
	p.mu.Unlock()
}

// logFlagRetired says once at startup that the --panel address was retired by the panel.
func (p *panelEndpoints) logFlagRetired() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logFlagRetiredLocked()
}

func (p *panelEndpoints) logFlagRetiredLocked() {
	if p.isRetired(p.panelAddr) {
		p.logWarn("the --panel address was retired by the panel and is no longer dialed; update the --panel argument of the agent's unit",
			"panel_flag", p.panelAddr)
	}
}

func (p *panelEndpoints) logWarn(msg string, args ...any) {
	if p.log != nil {
		p.log.Warn(msg, args...)
	}
}

func (p *panelEndpoints) isRetired(addr string) bool {
	if addr == "" {
		return false
	}
	n := normPanelAddr(addr)
	return slices.ContainsFunc(p.retired, func(r string) bool { return normPanelAddr(r) == n })
}

// withoutRetired drops retired addresses from list. When that would leave nothing it returns
// list unchanged: an agent with only a retired address still tries it rather than go silent.
func (p *panelEndpoints) withoutRetired(list []string) []string {
	if len(p.retired) == 0 {
		return list
	}
	out := slices.DeleteFunc(slices.Clone(list), p.isRetired)
	if len(out) == 0 {
		if p.emptyWarnedVer != p.version+1 {
			p.emptyWarnedVer = p.version + 1
			p.logWarn("every panel address is retired; keeping them so the node can still reconnect", "panels", list)
		}
		return list
	}
	return out
}

// dialList returns the addresses to dial in order, the index to prefer (-1 none) and the
// version they belong to. The mesh control address leads, and is preferred, only once this
// node is in the mesh (withMesh): before that it cannot be reached.
func (p *panelEndpoints) dialList(withMesh bool) ([]string, int, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if withMesh && p.meshControl != "" && !p.isRetired(p.meshControl) {
		list := p.withoutRetired(panelDialList(append([]string{p.meshControl}, p.pushed...), p.panelAddr))
		if list[0] == p.meshControl {
			return list, 0, p.version
		}
	}
	return p.withoutRetired(panelDialList(p.pushed, p.panelAddr)), -1, p.version
}

// meshAddr is the control plane's mesh address ("" none, or retired).
func (p *panelEndpoints) meshAddr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.isRetired(p.meshControl) {
		return ""
	}
	return p.meshControl
}

// retiredList is the retired addresses this node holds.
func (p *panelEndpoints) retiredList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.retired)
}

// probeList is addrs without retired addresses, for the outage diagnostic.
func (p *panelEndpoints) probeList(addrs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.withoutRetired(addrs)
}

// pushedList is what the panel last pushed (Hello reports it so the panel can tell whether
// this node is current).
func (p *panelEndpoints) pushedList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pushed)
}

// normPanelAddr compares addresses case-insensitively on the host.
func normPanelAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.ToLower(addr)
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}

// validRetiredEndpoints checks every address and drops repeats.
func validRetiredEndpoints(addrs []string) ([]string, error) {
	var out []string
	for _, a := range addrs {
		if err := checkPanelEndpoint(a); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o string) bool { return normPanelAddr(o) == normPanelAddr(a) }) {
			out = append(out, a)
		}
	}
	if len(out) > maxRetiredEndpoints {
		return nil, fmt.Errorf("at most %d retired panel endpoints, got %d", maxRetiredEndpoints, len(out))
	}
	return out, nil
}

func panelDialList(pushed []string, panelAddr string) []string {
	var out []string
	for _, a := range append(slices.Clone(pushed), panelAddr) {
		if !slices.ContainsFunc(out, func(o string) bool { return normPanelAddr(o) == normPanelAddr(a) }) {
			out = append(out, a)
		}
	}
	return out
}

// validPanelEndpoints checks every address and drops repeats, keeping the first of each.
func validPanelEndpoints(addrs []string) ([]string, error) {
	out := []string{}
	for _, a := range addrs {
		if err := checkPanelEndpoint(a); err != nil {
			return nil, err
		}
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) > maxPanelEndpoints {
		return nil, fmt.Errorf("at most %d panel endpoints, got %d", maxPanelEndpoints, len(out))
	}
	return out, nil
}

func checkPanelEndpoint(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("panel endpoint %q: %w", addr, err)
	}
	if host == "" || strings.ContainsFunc(host, unicode.IsSpace) {
		return fmt.Errorf("panel endpoint %q: invalid host", addr)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("panel endpoint %q: port must be 1..65535", addr)
	}
	return nil
}

// writePanelEndpoints replaces path atomically with mode 0600, like Identity.Save.
func writePanelEndpoints(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".panel-endpoints-*.json")
	if err != nil {
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write panel endpoints: %w", err)
	}
	return nil
}

// nextPanelAddr is the index to dial after a session that lasted for lasted. A session that stayed
// up over a minute keeps its address; a shorter one moves on, wrapping around the list.
func nextPanelAddr(n, cur int, lasted time.Duration) int {
	if lasted > time.Minute {
		return cur
	}
	return (cur + 1) % n
}

// panelConns keeps one lazily created connection per panel address, so a session on one
// address never shares a connection with a dial to another.
type panelConns struct {
	dial func(addr string) []grpc.DialOption

	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
	cur   *grpc.ClientConn
}

// use returns the connection for addr and makes it the one renewals run over.
func (p *panelConns) use(addr string) (*grpc.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, err := p.get(addr)
	if err != nil {
		return nil, err
	}
	p.cur = c
	return c, nil
}

// conn returns the connection for addr without making it the current one (a takeover
// dials the mesh address first and promotes it only once the panel adopted the stream).
func (p *panelConns) conn(addr string) (*grpc.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.get(addr)
}

func (p *panelConns) get(addr string) (*grpc.ClientConn, error) {
	c, ok := p.conns[addr]
	if !ok {
		var err error
		c, err = grpc.NewClient(addr, p.dial(addr)...)
		if err != nil {
			return nil, fmt.Errorf("dial panel %s: %w", addr, err)
		}
		p.conns[addr] = c
	}
	return c, nil
}

// errNoPanelReady: no panel address finished a TLS handshake within the dial budget.
var errNoPanelReady = errors.New("no panel address ready")

// ready returns the index of a panel address whose connection is READY: addrs[from] when it
// already is, else the first to get there within budget. A connection that failed before sits
// in gRPC's reconnect backoff (up to two minutes) and fails every call with its old error even
// once the panel is back, so every address is taken out of backoff and dialed at once: a dead
// address never holds up a live one. Only the address returned carries a stream.
//
// prefer (-1 none) is the mesh control address: when it is already READY it is taken, and
// when another address gets there first the preferred one has grace more to finish its
// handshake, so a public entrance that answers faster does not win over the private path.
func (p *panelConns) ready(ctx context.Context, addrs []string, from int, budget time.Duration, prefer int, grace time.Duration) (int, error) {
	conns := make([]*grpc.ClientConn, len(addrs))
	p.mu.Lock()
	for i, addr := range addrs {
		c, err := p.get(addr)
		if err != nil {
			p.mu.Unlock()
			return 0, err
		}
		conns[i] = c
	}
	p.mu.Unlock()
	if prefer >= 0 && conns[prefer].GetState() == connectivity.Ready {
		return prefer, nil
	}
	if conns[from].GetState() == connectivity.Ready && prefer < 0 {
		return from, nil
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	got := make(chan int, len(conns))
	for i, c := range conns {
		c.ResetConnectBackoff()
		c.Connect()
		go func() {
			for s := c.GetState(); s != connectivity.Ready; s = c.GetState() {
				if s == connectivity.Shutdown || !c.WaitForStateChange(ctx, s) {
					return
				}
			}
			got <- i
		}()
	}
	fallback := -1
	var graceC <-chan time.Time
	for {
		select {
		case i := <-got:
			if prefer < 0 || i == prefer {
				return i, nil
			}
			if fallback < 0 {
				fallback = i
				t := time.NewTimer(grace)
				defer t.Stop()
				graceC = t.C
			}
		case <-graceC:
			return fallback, nil
		case <-ctx.Done():
			if fallback >= 0 {
				return fallback, nil
			}
			if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
				return 0, err
			}
			return 0, fmt.Errorf("%w within %v", errNoPanelReady, budget)
		}
	}
}

// current is the connection of the address used last. It is nil until the first use.
func (p *panelConns) current() grpc.ClientConnInterface {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

// retain closes the connections to addresses no longer in addrs, so a dropped address stops
// reconnecting in the background. The current connection stays until the next use replaces it.
func (p *panelConns) retain(addrs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, c := range p.conns {
		if c != p.cur && !slices.Contains(addrs, addr) {
			c.Close()
			delete(p.conns, addr)
		}
	}
}

func (p *panelConns) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
}
