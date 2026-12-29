package valkey

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// Labels and settings shared with the panel (internal/panel/capabilities).
const (
	LabelInstance = "berth.instance"
	LabelPlatform = "berth.platform"
	Platform      = "valkey"
	Port          = 6379
	PasswordEnv   = "REDIS_PASSWORD"
	// MaxCommands bounds one ValkeyExec pipeline.
	MaxCommands = 1024
	execTimeout = 30 * time.Second

	poolMaxIdlePerContainer = 4
	poolIdleTTL             = 30 * time.Second
)

// Inspector is the slice of the Docker client Runner needs.
type Inspector interface {
	ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error)
}

type pooledConn struct {
	conn     *Conn
	addr     string
	pwHash   [32]byte
	lastUsed time.Time
}

// Runner runs ValkeyExec against containers of the local Docker daemon,
// pooling authenticated idle connections per container to avoid TCP+AUTH
// overhead on repeated panel KV/Queue requests.
type Runner struct {
	Docker Inspector

	mu      sync.Mutex
	pool    map[string][]pooledConn
	sweeper *time.Timer // runs while pool holds connections
	closed  bool
	now     func() time.Time // optional clock override for tests
	idleTTL time.Duration    // optional poolIdleTTL override for tests
}

func (r *Runner) ttl() time.Duration {
	if r.idleTTL > 0 {
		return r.idleTTL
	}
	return poolIdleTTL
}

func (r *Runner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Close closes every idle pooled connection; connections in use are closed when they are done.
func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.sweeper != nil {
		r.sweeper.Stop()
	}
	for id, list := range r.pool {
		for _, p := range list {
			_ = p.conn.Close()
		}
		delete(r.pool, id)
	}
}

// sweep closes the connections nobody used for the TTL: a container that gets no more requests
// must not keep them open.
func (r *Runner) sweep() {
	now := r.clock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweeper = nil
	for id, list := range r.pool {
		list = slices.DeleteFunc(list, func(p pooledConn) bool {
			idle := now.Sub(p.lastUsed) > r.ttl()
			if idle {
				_ = p.conn.Close()
			}
			return idle
		})
		if len(list) == 0 {
			delete(r.pool, id)
		} else {
			r.pool[id] = list
		}
	}
	r.scheduleSweepLocked()
}

func (r *Runner) scheduleSweepLocked() {
	if r.sweeper == nil && !r.closed && len(r.pool) > 0 {
		r.sweeper = time.AfterFunc(r.ttl()/2, r.sweep)
	}
}

func (r *Runner) takeConn(containerID, addr string, pwHash [32]byte) *Conn {
	now := r.clock()
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.pool[containerID]
	for len(list) > 0 {
		last := list[len(list)-1]
		list = list[:len(list)-1]
		if now.Sub(last.lastUsed) > r.ttl() || last.addr != addr || last.pwHash != pwHash {
			_ = last.conn.Close()
			continue
		}
		if len(list) == 0 {
			delete(r.pool, containerID)
		} else {
			r.pool[containerID] = list
		}
		return last.conn
	}
	delete(r.pool, containerID)
	return nil
}

func (r *Runner) putConn(containerID, addr string, pwHash [32]byte, c *Conn) {
	now := r.clock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = c.Close()
		return
	}
	if r.pool == nil {
		r.pool = make(map[string][]pooledConn)
	}
	list := r.pool[containerID]
	kept := list[:0]
	for _, p := range list {
		if now.Sub(p.lastUsed) > r.ttl() || p.addr != addr || p.pwHash != pwHash {
			_ = p.conn.Close()
			continue
		}
		kept = append(kept, p)
	}
	var toClose *Conn
	if len(kept) >= poolMaxIdlePerContainer {
		toClose = c
	} else {
		kept = append(kept, pooledConn{conn: c, addr: addr, pwHash: pwHash, lastUsed: now})
	}
	r.pool[containerID] = kept
	r.scheduleSweepLocked()
	r.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// Target finds the platform Valkey container's backend binding and admin password. Only a
// running container the agent manages with berth.platform=valkey qualifies, and only a binding
// to a specific host address (loopback or the mesh IP), never an external one.
func Target(c container.InspectResponse) (addr, password string, err error) {
	if c.Config == nil || c.Config.Labels[LabelInstance] == "" || c.Config.Labels[LabelPlatform] != Platform {
		return "", "", errors.New("the container is not a platform-managed Valkey")
	}
	if c.State == nil || !c.State.Running {
		return "", "", errors.New("the Valkey container is not running")
	}
	for _, e := range c.Config.Env {
		if v, ok := strings.CutPrefix(e, PasswordEnv+"="); ok {
			password = v
		}
	}
	if password == "" {
		return "", "", errors.New("the Valkey container has no admin password")
	}
	if c.NetworkSettings != nil {
		port, _ := network.PortFrom(Port, network.TCP)
		for _, b := range c.NetworkSettings.Ports[port] {
			if !b.HostIP.IsValid() || b.HostIP.IsUnspecified() {
				continue
			}
			hp, err := strconv.Atoi(b.HostPort)
			if err != nil || hp <= 0 || hp > 65535 {
				continue
			}
			return netip.AddrPortFrom(b.HostIP, uint16(hp)).String(), password, nil
		}
	}
	return "", "", errors.New("the Valkey container has no backend port binding")
}

// Exec runs the request's commands as one pipeline after AUTH as the default (admin) user.
func (r *Runner) Exec(ctx context.Context, req *agentpb.ValkeyExec) (*agentpb.ValkeyResult, error) {
	if len(req.GetCommands()) == 0 || len(req.GetCommands()) > MaxCommands {
		return nil, fmt.Errorf("valkey: between 1 and %d commands", MaxCommands)
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	ins, err := r.Docker.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("valkey container: %w", err)
	}
	addr, pw, err := Target(ins.Container)
	if err != nil {
		return nil, err
	}
	red := redact.New([]string{pw})
	res, err := r.execPooled(ctx, req.GetContainerId(), addr, pw, req.GetCommands())
	if err != nil {
		return nil, errors.New(red.String(err.Error()))
	}
	return res, nil
}

func (r *Runner) execPooled(ctx context.Context, containerID, addr, password string, cmds []*agentpb.ValkeyCommand) (*agentpb.ValkeyResult, error) {
	args := make([][][]byte, len(cmds))
	for i, cmd := range cmds {
		args[i] = cmd.GetArgs()
	}
	pwHash := sha256.Sum256([]byte(password))

	for {
		c := r.takeConn(containerID, addr, pwHash)
		if c == nil {
			break
		}
		c.Reset(ctx)
		// Commands must not be replayed once sent, so find out before sending whether the
		// server closed the connection (a restart, its idle timeout).
		if !c.quiet() {
			_ = c.Close()
			continue
		}
		replies, err := c.Pipeline(args)
		if err == nil {
			r.putConn(containerID, addr, pwHash, c)
			return &agentpb.ValkeyResult{Replies: replies}, nil
		}
		_ = c.Close()
		// Only retry on a fresh connection when nothing reached the server.
		if !errors.Is(err, ErrNotSent) {
			return nil, err
		}
	}

	c, err := Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("valkey: connect: %w", stripAddr(err))
	}
	if err := c.Auth("", password); err != nil {
		_ = c.Close()
		return nil, err
	}
	replies, err := c.Pipeline(args)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	r.putConn(containerID, addr, pwHash, c)
	return &agentpb.ValkeyResult{Replies: replies}, nil
}

// Run connects to addr, authenticates and runs cmds as one pipeline.
func Run(ctx context.Context, addr, user, password string, cmds []*agentpb.ValkeyCommand) (*agentpb.ValkeyResult, error) {
	return RunCounted(ctx, addr, user, password, cmds, 0)
}

// RunCounted is Run with elementCost bytes charged per reply element (see Conn.ElementCost).
func RunCounted(ctx context.Context, addr, user, password string, cmds []*agentpb.ValkeyCommand, elementCost int) (*agentpb.ValkeyResult, error) {
	c, err := Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("valkey: connect: %w", stripAddr(err))
	}
	defer c.Close()
	c.ElementCost = elementCost
	if err := c.Auth(user, password); err != nil {
		return nil, err
	}
	args := make([][][]byte, len(cmds))
	for i, cmd := range cmds {
		args[i] = cmd.GetArgs()
	}
	replies, err := c.Pipeline(args)
	if err != nil {
		return nil, err
	}
	return &agentpb.ValkeyResult{Replies: replies}, nil
}

// stripAddr keeps the reason of a dial error without the local address it names.
func stripAddr(err error) error {
	var op interface{ Unwrap() error }
	if errors.As(err, &op) {
		if inner := op.Unwrap(); inner != nil {
			return inner
		}
	}
	return err
}
