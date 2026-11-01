package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// panelEndpoints is the dial order: the pushed addresses, then agent.env's panel address.
type panelEndpoints struct {
	path      string
	panelAddr string

	mu     sync.Mutex
	pushed []string
	// version changes with every set, so the reconnect loop restarts at the first address.
	version uint64
}

type panelEndpointsFileData struct {
	Addrs []string `json:"addrs"`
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
	p.pushed = addrs
	return p, nil
}

// set validates addrs, persists them and makes them the next dial order. On error nothing changes.
func (p *panelEndpoints) set(addrs []string) error {
	valid, err := validPanelEndpoints(addrs)
	if err != nil {
		return err
	}
	b, err := json.Marshal(panelEndpointsFileData{Addrs: valid})
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := writePanelEndpoints(p.path, b); err != nil {
		return err
	}
	p.pushed = valid
	p.version++
	return nil
}

// dialList returns the addresses to dial in order, and the version they belong to.
func (p *panelEndpoints) dialList() ([]string, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return panelDialList(p.pushed, p.panelAddr), p.version
}

// pushedList is what the panel last pushed (Hello reports it so the panel can tell whether
// this node is current).
func (p *panelEndpoints) pushedList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pushed)
}

func panelDialList(pushed []string, panelAddr string) []string {
	var out []string
	for _, a := range append(slices.Clone(pushed), panelAddr) {
		if !slices.Contains(out, a) {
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
func (p *panelConns) ready(ctx context.Context, addrs []string, from int, budget time.Duration) (int, error) {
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
	if conns[from].GetState() == connectivity.Ready {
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
	select {
	case i := <-got:
		return i, nil
	case <-ctx.Done():
		if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
			return 0, err
		}
		return 0, fmt.Errorf("%w within %v", errNoPanelReady, budget)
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
