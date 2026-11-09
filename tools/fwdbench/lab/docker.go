// Package lab builds throwaway Docker topologies for the forwarder's regression tests and the
// fwdbench benchmark: labelled (berth.test=1), uniquely named (berth-fwdtest-*) networks and
// containers that Close removes again. It talks to Docker through the moby client API only.
package lab

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Labels marks everything a lab creates.
var Labels = map[string]string{"berth.test": "1"}

// Lab tracks what it created so Close can remove exactly that.
type Lab struct {
	Cli    *client.Client
	Prefix string // berth-fwdtest-<kind>-<random>
	Short  string // the random part, for bridge names

	mu         sync.Mutex
	containers []string
	networks   []string
}

// New connects to the local Docker daemon. kind names the user of the lab (reg, bench).
func New(ctx context.Context, kind string) (*Lab, error) {
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		cli.Close()
		return nil, err
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	short := hex.EncodeToString(b)
	return &Lab{Cli: cli, Prefix: "berth-fwdtest-" + kind + "-" + short, Short: short}, nil
}

// Close removes every container, then every network this lab created.
func (l *Lab) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	l.mu.Lock()
	cs, ns := l.containers, l.networks
	l.containers, l.networks = nil, nil
	l.mu.Unlock()
	for i := len(cs) - 1; i >= 0; i-- {
		_, _ = l.Cli.ContainerRemove(ctx, cs[i], client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	for i := len(ns) - 1; i >= 0; i-- {
		_, _ = l.Cli.NetworkRemove(ctx, ns[i], client.NetworkRemoveOptions{})
	}
	l.Cli.Close()
}

// Pull pulls image unless it is present.
func (l *Lab) Pull(ctx context.Context, image string) error {
	if _, err := l.Cli.ImageInspect(ctx, image); err == nil {
		return nil
	}
	resp, err := l.Cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer resp.Close()
	return resp.Wait(ctx)
}

// Net is a user-defined bridge network.
type Net struct {
	Name    string
	ID      string
	Bridge  string // the host interface (named, so a listener can bind to it)
	Gateway netip.Addr
	Subnet  netip.Prefix
}

// Network creates a bridge network "<prefix>-<suffix>" whose host interface is "bft<short><suffix[:3]>".
func (l *Lab) Network(ctx context.Context, suffix string) (Net, error) {
	name := l.Prefix + "-" + suffix
	br := "bft" + l.Short + suffix
	if len(br) > 15 {
		br = br[:15]
	}
	res, err := l.Cli.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver: "bridge", Labels: Labels,
		Options: map[string]string{"com.docker.network.bridge.name": br},
	})
	if err != nil {
		return Net{}, fmt.Errorf("network %s: %w", name, err)
	}
	l.mu.Lock()
	l.networks = append(l.networks, res.ID)
	l.mu.Unlock()
	ins, err := l.Cli.NetworkInspect(ctx, res.ID, client.NetworkInspectOptions{})
	if err != nil {
		return Net{}, err
	}
	for _, c := range ins.Network.IPAM.Config {
		if c.Subnet.Addr().Is4() {
			return Net{Name: name, ID: res.ID, Bridge: br, Gateway: c.Gateway, Subnet: c.Subnet}, nil
		}
	}
	return Net{}, fmt.Errorf("network %s: no IPv4 subnet", name)
}

// Spec describes a container.
type Spec struct {
	Name    string // suffix; the container is "<prefix>-<name>"
	Image   string
	Cmd     []string
	Env     []string
	Net     Net
	Aliases []string
	// Publish publishes this container port on Net's gateway address (a random host port):
	// what a Berth node does with an instance on its mesh address.
	Publish uint16
	// NanoCPUs and Memory are cgroup limits (0: none).
	NanoCPUs int64
	Memory   int64
	// Files are copied into the container before it starts (path -> content).
	Files map[string][]byte
	// Sysctls are namespaced sysctls (client containers reuse TIME_WAIT ports).
	Sysctls map[string]string
}

// Ctr is a started container.
type Ctr struct {
	ID, Name string
	IP       netip.Addr // on Spec.Net
	HostPort uint16     // published port on Spec.Net's gateway, when Publish was set
	Net      Net
}

// Addr is the container's address on its network.
func (c *Ctr) Addr(port uint16) netip.AddrPort { return netip.AddrPortFrom(c.IP, port) }

// Published is the published port on its network's gateway.
func (c *Ctr) Published() netip.AddrPort { return netip.AddrPortFrom(c.Net.Gateway, c.HostPort) }

// Run creates and starts a container.
func (l *Lab) Run(ctx context.Context, s Spec) (*Ctr, error) {
	name := l.Prefix + "-" + s.Name
	cfg := &container.Config{Image: s.Image, Cmd: s.Cmd, Env: s.Env, Labels: Labels}
	hc := &container.HostConfig{
		NetworkMode: container.NetworkMode(s.Net.Name),
		Resources:   container.Resources{NanoCPUs: s.NanoCPUs},
		Sysctls:     s.Sysctls,
	}
	if s.Memory > 0 {
		hc.Memory, hc.MemorySwap = s.Memory, s.Memory
	}
	if s.Publish != 0 {
		p, _ := network.PortFrom(s.Publish, network.TCP)
		cfg.ExposedPorts = network.PortSet{p: {}}
		hc.PortBindings = network.PortMap{p: {{HostIP: s.Net.Gateway, HostPort: ""}}}
	}
	res, err := l.Cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name, Config: cfg, HostConfig: hc,
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			s.Net.Name: {Aliases: s.Aliases},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", name, err)
	}
	l.mu.Lock()
	l.containers = append(l.containers, res.ID)
	l.mu.Unlock()
	for p, data := range s.Files {
		if err := l.copyFile(ctx, res.ID, p, data); err != nil {
			return nil, err
		}
	}
	if _, err := l.Cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	ins, err := l.Cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	c := &Ctr{ID: res.ID, Name: name, Net: s.Net}
	if ep := ins.Container.NetworkSettings.Networks[s.Net.Name]; ep != nil {
		c.IP = ep.IPAddress
	}
	if s.Publish != 0 {
		p, _ := network.PortFrom(s.Publish, network.TCP)
		for _, b := range ins.Container.NetworkSettings.Ports[p] {
			if n, err := strconv.Atoi(b.HostPort); err == nil {
				c.HostPort = uint16(n)
			}
		}
		if c.HostPort == 0 {
			return nil, fmt.Errorf("%s: port %d not published", name, s.Publish)
		}
	}
	return c, nil
}

func (l *Lab) copyFile(ctx context.Context, id, path string, data []byte) error {
	dir, base := "/", path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		dir, base = path[:i+1], path[i+1:]
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mode := int64(0o644)
	if len(data) > 4 && string(data[1:4]) == "ELF" {
		mode = 0o755
	}
	// Extract at / with the parent directories, which need not exist in the image.
	name := strings.TrimPrefix(dir, "/")
	if name != "" {
		parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
		for i := range parts {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: strings.Join(parts[:i+1], "/") + "/", Mode: 0o755}); err != nil {
				return err
			}
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: name + base, Mode: mode, Size: int64(len(data))}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := l.Cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: "/", Content: &buf})
	if err != nil {
		return fmt.Errorf("copy %s: %w", path, err)
	}
	return nil
}

// Exec runs argv in a container and returns its combined output and exit code.
func (l *Lab) Exec(ctx context.Context, id string, env []string, argv ...string) (string, int, error) {
	ex, err := l.Cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return "", -1, err
	}
	att, err := l.Cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", -1, err
	}
	defer att.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	for {
		ins, err := l.Cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		if err != nil {
			return out.String(), -1, err
		}
		if !ins.Running {
			return out.String(), ins.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return out.String(), -1, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Disconnect cuts a container off a network: its interface disappears without the container's
// sockets sending a FIN or RST, so peers see a vanished host.
func (l *Lab) Disconnect(ctx context.Context, n Net, id string) error {
	_, err := l.Cli.NetworkDisconnect(ctx, n.ID, client.NetworkDisconnectOptions{Container: id, Force: true})
	return err
}

// Remove force-removes one container now.
func (l *Lab) Remove(ctx context.Context, id string) error {
	_, err := l.Cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	return err
}

// Stats is one sample of a container's cgroup counters.
type Stats struct {
	MemBytes uint64 // usage minus inactive file pages (what `docker stats` shows)
	CPUNanos uint64 // cumulative CPU time
}

// Stats samples a container once.
func (l *Lab) Stats(ctx context.Context, id string) (Stats, error) {
	res, err := l.Cli.ContainerStats(ctx, id, client.ContainerStatsOptions{Stream: false})
	if err != nil {
		return Stats{}, err
	}
	defer res.Body.Close()
	var s container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
		return Stats{}, err
	}
	mem := s.MemoryStats.Usage
	if v, ok := s.MemoryStats.Stats["inactive_file"]; ok && v < mem {
		mem -= v
	}
	return Stats{MemBytes: mem, CPUNanos: s.CPUStats.CPUUsage.TotalUsage}, nil
}

// WaitFor polls f every 50 ms until it returns nil or ctx/timeout ends.
func WaitFor(ctx context.Context, timeout time.Duration, f func() error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	for {
		if err = f(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}
