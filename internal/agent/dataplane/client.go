package dataplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vipdns"
)

// ErrDown: the dataplane does not answer right now. The configuration is kept and pushed in
// full when it is back.
var ErrDown = errors.New("dataplane: not connected")

// requestTimeout bounds one request (an apply opens listeners; an adopt moves many sockets).
const requestTimeout = 30 * time.Second

// ClientConfig wires a Client.
type ClientConfig struct {
	Socket string
	Log    *slog.Logger
	// Ensure starts the dataplane when it does not answer (Supervisor.Ensure); nil: never.
	Ensure func(ctx context.Context) error
	// OnConnect runs after every (re)connection, before the configuration is pushed (the agent
	// upgrades a stale dataplane there).
	OnConnect func(ctx context.Context, h Hello)
	// Done, when closed, stops every configuration change from going out (the agent is
	// shutting down: a reconcile that runs on a cancelled context must not empty the dataplane).
	// Changes are still recorded.
	Done <-chan struct{}
	// StatusEvery is how often a connected client refreshes the status, which is also how soon
	// it notices a dataplane that went away (default 1 s).
	StatusEvery time.Duration
}

// Client is the agent's side of the control channel. It keeps the configuration the agent
// applied, section by section, and pushes all of it again whenever it (re)connects, so a
// dataplane that restarted gets everything back and one that kept running finds nothing to
// change. It is safe for concurrent use.
type Client struct {
	cfg ClientConfig
	log *slog.Logger

	mu        sync.Mutex
	gen       uint64
	routes    *[]Route
	dns       *map[string]DNSNet
	ext       *[]Route
	pub       *[]Route
	local     *map[netip.AddrPort]netip.AddrPort
	hello     *Hello
	status    *Status
	lastErr   string
	downSince time.Time
	// caughtUp: the first Hello was seen. A client starts its generations at the wall clock,
	// which may have stepped back since the agent process that applied last started; this
	// process is the newest, so its first connection moves its generations past the
	// dataplane's (far enough that an older process still running can never overtake them).
	caughtUp bool

	io     sync.Mutex // one request at a time; also orders pushes by generation
	conn   *net.UnixConn
	nextID uint64

	kick chan struct{}

	retired atomic.Bool // Retire: Start stops and never starts the dataplane again
}

// Retire stops Start's loop for good: no reconnection and, above all, no Ensure, which would
// write and enable the dataplane's unit again right after a rollback removed it. Requests made
// directly (Release) still work.
func (c *Client) Retire() { c.retired.Store(true) }

// NewClient builds a Client; Start keeps it connected.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.StatusEvery <= 0 {
		cfg.StatusEvery = time.Second
	}
	return &Client{cfg: cfg, log: cfg.Log, gen: uint64(time.Now().UnixNano()), kick: make(chan struct{}, 1), downSince: time.Now()}
}

// Connect dials the dataplane and asks for its Hello, without pushing anything (start-up).
func (c *Client) Connect(ctx context.Context) (Hello, error) {
	c.io.Lock()
	defer c.io.Unlock()
	if err := c.dialLocked(ctx); err != nil {
		return Hello{}, err
	}
	h, err := c.helloLocked()
	if err != nil {
		c.dropLocked(err)
		return Hello{}, err
	}
	c.mu.Lock()
	if !c.caughtUp {
		c.caughtUp = true
		if h.Generation >= c.gen {
			c.gen = h.Generation + generationLead
		}
	}
	c.mu.Unlock()
	return h, nil
}

// generationLead is how far a new client's generations start past those the dataplane applied
// when its clock is behind them.
const generationLead = 1 << 40

// WaitReady connects within d, starting the dataplane (Ensure) when it does not answer. A
// dataplane that is not ready yet but still checking (Hello.Retrying) is asked again until it
// is ready or d is over; the caller then gets its last Hello, not ready.
func (c *Client) WaitReady(ctx context.Context, d time.Duration) (Hello, error) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	ensured := time.Time{}
	var last error
	for {
		h, err := c.Connect(ctx)
		if err == nil {
			if h.Ready || !h.Retrying || !sleepCtx(ctx, 200*time.Millisecond) {
				return h, nil
			}
			continue
		}
		last = err
		if c.cfg.Ensure != nil && time.Since(ensured) > 5*time.Second {
			ensured = time.Now()
			if err := c.cfg.Ensure(ctx); err != nil {
				last = err
				c.log.Warn("dataplane: could not be started", "err", err)
			}
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return Hello{}, fmt.Errorf("dataplane not reachable: %w", last)
		}
	}
}

func (c *Client) dialLocked(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	nc, err := d.DialContext(ctx, "unix", c.cfg.Socket)
	if err != nil {
		return err
	}
	uc := nc.(*net.UnixConn)
	if err := peerOK(uc); err != nil {
		_ = uc.Close()
		return err
	}
	c.conn = uc
	return nil
}

func (c *Client) dropLocked(err error) {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.mu.Lock()
	if c.hello != nil {
		c.downSince = time.Now()
	}
	c.hello, c.status = nil, nil
	if err != nil {
		c.lastErr = err.Error()
	}
	c.mu.Unlock()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// roundTrip sends req and reads its answer. Called with io held and a connection.
func (c *Client) roundTripLocked(req Request, files []*os.File) (Response, error) {
	c.nextID++
	req.ID = c.nextID
	_ = c.conn.SetDeadline(time.Now().Add(requestTimeout))
	defer func() {
		if c.conn != nil {
			_ = c.conn.SetDeadline(time.Time{})
		}
	}()
	if err := writeFrame(c.conn, req); err != nil {
		return Response{}, err
	}
	if len(files) > 0 {
		if err := sendFiles(c.conn, files); err != nil {
			return Response{}, err
		}
	}
	var res Response
	if err := readFrame(c.conn, &res); err != nil {
		return Response{}, err
	}
	if res.ID != req.ID {
		return Response{}, fmt.Errorf("dataplane: answer %d to request %d", res.ID, req.ID)
	}
	return res, nil
}

func (c *Client) helloLocked() (Hello, error) {
	res, err := c.roundTripLocked(Request{Op: OpHello}, nil)
	if err != nil {
		return Hello{}, err
	}
	if res.Hello == nil {
		return Hello{}, errors.New("dataplane: no hello")
	}
	if res.Hello.Protocol < 1 {
		return Hello{}, fmt.Errorf("dataplane: protocol %d", res.Hello.Protocol)
	}
	c.mu.Lock()
	c.hello = res.Hello
	c.mu.Unlock()
	return *res.Hello, nil
}

// Start keeps the connection up until ctx ends: it reconnects (starting the dataplane when it
// does not answer), pushes the whole configuration after every connection, and refreshes the
// status.
func (c *Client) Start(ctx context.Context) {
	backoff := 100 * time.Millisecond
	ensured := time.Time{}
	fails := 0
	for ctx.Err() == nil && !c.retired.Load() {
		c.io.Lock()
		connected := c.conn != nil
		c.io.Unlock()
		if !connected {
			h, err := c.Connect(ctx)
			if err != nil {
				fails++
				// Not once the agent is stopping or the dataplane is being released: that would
				// start (or re-enable) a dataplane nobody is going to configure.
				if fails >= 3 && c.cfg.Ensure != nil && time.Since(ensured) > 5*time.Second && !c.stopping() && !c.retired.Load() {
					ensured = time.Now()
					if err := c.cfg.Ensure(ctx); err != nil {
						c.log.Warn("dataplane: could not be started", "err", err)
					}
				}
				if !sleepCtx(ctx, backoff) {
					return
				}
				backoff = min(2*backoff, 2*time.Second)
				continue
			}
			fails, backoff = 0, 100*time.Millisecond
			if c.cfg.OnConnect != nil {
				c.cfg.OnConnect(ctx, h)
				c.io.Lock()
				connected = c.conn != nil
				c.io.Unlock()
				if !connected {
					continue // upgraded: the next dataplane binary answers on a new connection
				}
			}
			if err := c.push(); err != nil {
				c.log.Warn("dataplane: configuration push", "err", err)
			} else {
				c.log.Info("dataplane: connected", "pid", h.PID, "version", h.Version)
			}
		}
		c.refreshStatus()
		select {
		case <-ctx.Done():
			return
		case <-c.kick:
		case <-time.After(c.cfg.StatusEvery):
		}
	}
}

func (c *Client) refreshStatus() {
	c.io.Lock()
	defer c.io.Unlock()
	if c.conn == nil {
		return
	}
	res, err := c.roundTripLocked(Request{Op: OpStatus}, nil)
	if err != nil {
		c.dropLocked(err)
		return
	}
	c.mu.Lock()
	c.status = res.Status
	if res.Status != nil {
		h := res.Status.Hello
		c.hello = &h
	}
	c.mu.Unlock()
}

// push sends every section the agent has applied.
func (c *Client) push() error {
	c.io.Lock()
	defer c.io.Unlock()
	if c.conn == nil || c.stopping() {
		return ErrDown
	}
	c.mu.Lock()
	a := &ApplyRequest{Generation: c.gen, Routes: c.routes, DNS: c.dns, External: c.ext, PublicTCP: c.pub, Local: c.local}
	c.mu.Unlock()
	if a.Routes == nil && a.DNS == nil && a.External == nil && a.PublicTCP == nil && a.Local == nil {
		return nil
	}
	return c.sendApplyLocked(a)
}

func (c *Client) sendApplyLocked(a *ApplyRequest) error {
	res, err := c.roundTripLocked(Request{Op: OpApply, Apply: a}, nil)
	if err != nil {
		c.dropLocked(err)
		return fmt.Errorf("%w: %v", ErrDown, err)
	}
	if res.Err != "" {
		return errors.New(res.Err)
	}
	return nil
}

// set records a section (under mu) and sends it at the generation current when it goes out.
func (c *Client) set(fill func(a *ApplyRequest)) error {
	c.mu.Lock()
	c.gen++
	tmp := &ApplyRequest{}
	fill(tmp)
	if tmp.Routes != nil {
		c.routes = tmp.Routes
	}
	if tmp.DNS != nil {
		c.dns = tmp.DNS
	}
	if tmp.External != nil {
		c.ext = tmp.External
	}
	if tmp.PublicTCP != nil {
		c.pub = tmp.PublicTCP
	}
	if tmp.Local != nil {
		c.local = tmp.Local
	}
	c.mu.Unlock()
	if c.stopping() {
		return ErrDown
	}
	c.io.Lock()
	defer c.io.Unlock()
	if c.conn == nil {
		return ErrDown
	}
	// Re-read under io: a later change of the same section may have been recorded meanwhile,
	// and this request must carry the newest generation that went out.
	c.mu.Lock()
	a := &ApplyRequest{Generation: c.gen}
	if tmp.Routes != nil {
		a.Routes = c.routes
	}
	if tmp.DNS != nil {
		a.DNS = c.dns
	}
	if tmp.External != nil {
		a.External = c.ext
	}
	if tmp.PublicTCP != nil {
		a.PublicTCP = c.pub
	}
	if tmp.Local != nil {
		a.Local = c.local
	}
	c.mu.Unlock()
	return c.sendApplyLocked(a)
}

func (c *Client) stopping() bool {
	if c.cfg.Done == nil {
		return false
	}
	select {
	case <-c.cfg.Done:
		return true
	default:
		return false
	}
}

// ApplyRoutes replaces the east-west routes (eastwest.RouteApplier).
func (c *Client) ApplyRoutes(specs []netfwd.RouteSpec) error {
	rs := make([]Route, 0, len(specs))
	for _, s := range specs {
		rs = append(rs, FromSpec(s))
	}
	return c.set(func(a *ApplyRequest) { a.Routes = &rs })
}

// ApplyExternal replaces the external TLS routes.
func (c *Client) ApplyExternal(specs []netfwd.RouteSpec) error {
	rs := make([]Route, 0, len(specs))
	for _, s := range specs {
		rs = append(rs, FromSpec(s))
	}
	return c.set(func(a *ApplyRequest) { a.External = &rs })
}

// ApplyPublicTCP replaces the L4 passthrough public TCP routes.
func (c *Client) ApplyPublicTCP(specs []netfwd.RouteSpec) error {
	rs := make([]Route, 0, len(specs))
	for _, s := range specs {
		rs = append(rs, FromSpec(s))
	}
	return c.set(func(a *ApplyRequest) { a.PublicTCP = &rs })
}

// ApplyDNS replaces the gateway DNS networks (eastwest.DNSApplier).
func (c *Client) ApplyDNS(nets map[string]vipdns.Network) error {
	n := fromNets(nets)
	return c.set(func(a *ApplyRequest) { a.DNS = &n })
}

// SetLocal replaces the local backend map (eastwest.LocalBackends' changes).
func (c *Client) SetLocal(m map[netip.AddrPort]netip.AddrPort) error {
	cp := make(map[netip.AddrPort]netip.AddrPort, len(m))
	maps.Copy(cp, m)
	return c.set(func(a *ApplyRequest) { a.Local = &cp })
}

// Routes adapts the client to an applier of east-west routes.
func (c *Client) Routes() RouteApplierFunc { return c.ApplyRoutes }

// External adapts the client to an applier of external TLS routes.
func (c *Client) External() RouteApplierFunc { return c.ApplyExternal }

// PublicTCP adapts the client to an applier of L4 passthrough public TCP routes.
func (c *Client) PublicTCP() RouteApplierFunc { return c.ApplyPublicTCP }

// DNS adapts the client to the DNS applier.
func (c *Client) DNS() DNSApplierFunc { return c.ApplyDNS }

// RouteApplierFunc is a func with RouteApplier's method.
type RouteApplierFunc func([]netfwd.RouteSpec) error

// Apply calls f.
func (f RouteApplierFunc) Apply(specs []netfwd.RouteSpec) error { return f(specs) }

// DNSApplierFunc is a func with DNSApplier's method.
type DNSApplierFunc func(map[string]vipdns.Network) error

// Apply calls f.
func (f DNSApplierFunc) Apply(nets map[string]vipdns.Network) error { return f(nets) }

// State is what the agent reports about the dataplane (Heartbeat).
type State struct {
	Up        bool
	Hello     Hello
	Status    *Status
	DownSince time.Time
	Err       string
}

// State returns the last known state without any I/O.
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := State{Up: c.hello != nil, DownSince: c.downSince, Err: c.lastErr}
	if c.hello != nil {
		st.Hello = *c.hello
		st.Err = ""
	}
	if c.status != nil {
		cp := *c.status
		st.Status = &cp
		if len(cp.Errors) > 0 {
			st.Err = joinLines(cp.Errors)
		}
	}
	return st
}

// Adopt passes a handover bundle (the files in order, nil where a descriptor did not arrive)
// to the dataplane, which takes it over. The caller still owns files (and closes them).
func (c *Client) Adopt(ctx context.Context, name string, files []*os.File, state []byte) error {
	c.io.Lock()
	defer c.io.Unlock()
	if err := c.dialLocked(ctx); err != nil {
		return err
	}
	a := &AdoptRequest{Name: name, State: state, Files: len(files), Present: make([]bool, len(files))}
	var send []*os.File
	for i, f := range files {
		if f != nil {
			a.Present[i] = true
			send = append(send, f)
		}
	}
	res, err := c.roundTripLocked(Request{Op: OpAdopt, Adopt: a}, send)
	if err != nil {
		c.dropLocked(err)
		return err
	}
	if res.Err != "" {
		return errors.New(res.Err)
	}
	return nil
}

// Upgrade asks the dataplane to re-execute its binary, handing every socket over, and waits
// (within d) for the new one to answer.
func (c *Client) Upgrade(ctx context.Context, d time.Duration) (Hello, error) {
	c.io.Lock()
	if err := c.dialLocked(ctx); err != nil {
		c.io.Unlock()
		return Hello{}, err
	}
	before, err := c.helloLocked()
	if err != nil {
		c.dropLocked(err)
		c.io.Unlock()
		return Hello{}, err
	}
	res, err := c.roundTripLocked(Request{Op: OpUpgrade}, nil)
	if err == nil && res.Err != "" {
		err = errors.New(res.Err)
	}
	c.dropLocked(nil)
	c.io.Unlock()
	if err != nil {
		return Hello{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		// The old process may still accept one more connection before it closes its socket:
		// only the new one (started after the request) counts.
		h, err := c.Connect(ctx)
		if err == nil && h.Started.Equal(before.Started) && h.PID == before.PID {
			c.Close()
			err = errors.New("the previous binary still answers")
		}
		if err == nil {
			return h, nil
		}
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return Hello{}, fmt.Errorf("dataplane did not come back after the upgrade: %w", err)
		}
	}
}

// Released is a bundle the dataplane handed back.
type Released struct {
	Name  string
	Files []*os.File
	State []byte
}

// Release asks the dataplane to hand its east-west sockets back (a rollback to an agent that
// forwards in-process). The dataplane then serves nothing; the caller stops it.
func (c *Client) Release(ctx context.Context) ([]Released, error) {
	c.io.Lock()
	defer c.io.Unlock()
	if err := c.dialLocked(ctx); err != nil {
		return nil, err
	}
	res, err := c.roundTripLocked(Request{Op: OpRelease}, nil)
	if err != nil {
		c.dropLocked(err)
		return nil, err
	}
	if res.Err != "" {
		return nil, errors.New(res.Err)
	}
	total := 0
	for _, a := range res.Release {
		for _, p := range a.Present {
			if p {
				total++
			}
		}
	}
	got, err := recvFiles(c.conn, total, "dataplane-release")
	if err != nil {
		c.dropLocked(err)
		return nil, err
	}
	var out []Released
	k := 0
	for _, a := range res.Release {
		files := make([]*os.File, a.Files)
		for i, p := range a.Present {
			if p && k < len(got) {
				files[i] = got[k]
				k++
			}
		}
		out = append(out, Released{Name: a.Name, Files: files, State: a.State})
	}
	return out, nil
}

// Close drops the connection (the dataplane keeps running and keeps its configuration).
func (c *Client) Close() {
	c.io.Lock()
	defer c.io.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}
