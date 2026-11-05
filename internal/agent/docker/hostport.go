package docker

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// A backend port Docker picks (HostPort "") is picked again on every restart, so a container
// that Docker restarts after a crash would move while the panel, its health checks and the
// routes keep the old address. The agent picks the port once instead and binds it explicitly;
// Docker then restarts the container on the same address.

// pickTries bounds the search for a port no other managed container has claimed.
const pickTries = 32

// portPicks serializes picks and remembers ports picked for containers not created yet.
type portPicks struct {
	mu      sync.Mutex
	pending map[uint16]bool
}

// pickLocked picks one free host port on backendIP that no managed container claimed, with
// r.ports.mu held. 0 means Docker picks: when backendIP is not an address of this host, or no
// port was found.
func (r *Runtime) pickLocked(claimed map[uint16]bool) (uint16, func()) {
	for range pickTries {
		p, err := freePort(r.backendIP)
		if err != nil {
			r.log.Warn("cannot pick a fixed backend port; Docker picks one (it may change when Docker restarts the container)", "err", err)
			return 0, func() {}
		}
		if claimed[p] || r.ports.pending[p] {
			continue
		}
		if r.ports.pending == nil {
			r.ports.pending = map[uint16]bool{}
		}
		r.ports.pending[p] = true
		return p, func() {
			r.ports.mu.Lock()
			delete(r.ports.pending, p)
			r.ports.mu.Unlock()
		}
	}
	r.log.Warn("no free fixed backend port found; Docker picks one")
	return 0, func() {}
}

// pickBackendPorts returns n distinct free host ports for a new instance (its backend port, then
// its extra ports; 0 for any Docker picks) and a release func to call once the container exists
// (its bindings then claim the ports).
func (r *Runtime) pickBackendPorts(ctx context.Context, n int) ([]uint16, func(), error) {
	r.ports.mu.Lock()
	defer r.ports.mu.Unlock()
	claimed, err := r.claimedPorts(ctx)
	if err != nil {
		return nil, func() {}, err
	}
	ports := make([]uint16, 0, n)
	var releases []func()
	for range n {
		p, rel := r.pickLocked(claimed)
		ports, releases = append(ports, p), append(releases, rel)
	}
	return ports, func() {
		for _, f := range releases {
			f()
		}
	}, nil
}

// freePort asks the kernel for a port that nothing listens on: it comes from the same
// ip_local_port_range Docker picks from, which the mesh policy opens to ingress nodes.
func freePort(ip netip.Addr) (uint16, error) {
	l, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String())
	if err != nil {
		return 0, err
	}
	defer l.Close()
	ap, err := netip.ParseAddrPort(l.Addr().String())
	if err != nil {
		return 0, err
	}
	return ap.Port(), nil
}

// claimedPorts are the host ports bound by managed containers, stopped ones included: a
// stopped or restarting container is not listening, but Docker binds its port again when it
// starts.
func (r *Runtime) claimedPorts(ctx context.Context) (map[uint16]bool, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: managedFilter()})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := map[uint16]bool{}
	for _, c := range res.Items {
		for _, p := range c.Ports {
			if p.PublicPort != 0 {
				out[p.PublicPort] = true
			}
		}
		if c.State == container.StateRunning {
			continue
		}
		ins, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil || ins.Container.HostConfig == nil {
			continue // removed meanwhile
		}
		for p := range boundPorts(ins.Container.HostConfig.PortBindings) {
			out[p] = true
		}
	}
	return out, nil
}

// boundPorts are the explicit host ports of a port map ("" lets Docker pick: none).
func boundPorts(m network.PortMap) map[uint16]bool {
	out := map[uint16]bool{}
	for _, bs := range m {
		for _, b := range bs {
			if n, err := strconv.ParseUint(b.HostPort, 10, 16); err == nil && n > 0 {
				out[uint16(n)] = true
			}
		}
	}
	return out
}

// pinBackendPort binds the backend port of opts (createOptions' backendIP binding) to
// hostPort. 0 leaves it to Docker.
func pinBackendPort(opts *client.ContainerCreateOptions, containerPort int32, hostPort uint16) {
	if hostPort == 0 || containerPort <= 0 || opts.HostConfig == nil {
		return
	}
	port, _ := network.PortFrom(uint16(containerPort), network.TCP)
	bs := opts.HostConfig.PortBindings[port]
	for i := range bs {
		if bs[i].HostPort == "" { // the backend binding; external ones are fixed already
			bs[i].HostPort = strconv.Itoa(int(hostPort))
		}
	}
}

// portTaken reports a start that failed because the picked port was taken in the meantime
// (by something outside the agent).
func portTaken(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "port is already allocated") || strings.Contains(s, "address already in use")
}
