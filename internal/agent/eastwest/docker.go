package eastwest

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
)

// Where the official HAProxy image reads its config (its CMD).
const (
	configDir  = "/usr/local/etc/haproxy"
	configName = "haproxy.cfg"
)

// DockerAPI implements Docker with the moby client.
//
// Proxy containers are system containers built from a pinned image the agent trusts. They get
// no bind mount at all (the config is copied in through the archive API, like the registry's
// files), no published port, no capabilities (binding low ports is allowed through the
// namespaced ip_unprivileged_port_start sysctl instead), no-new-privileges and small limits.
type DockerAPI struct {
	Client *client.Client
	// Engine is the engine behind Client (zero value: Docker); it decides the log driver.
	Engine engine.Kind
}

// ImagePresent also finds the pinned proxy image under another name or loaded without a repo
// digest (docker.FindPinnedImage), so a node that cannot reach the registry still runs proxies.
func (d DockerAPI) ImagePresent(ctx context.Context, image string) (bool, error) {
	if _, found, err := docker.FindPinnedImage(ctx, d.Client, image); err == nil && found {
		return true, nil
	}
	_, err := d.Client.ImageInspect(ctx, image)
	if err == nil {
		return true, nil
	}
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

func (d DockerAPI) PullImage(ctx context.Context, image string) error {
	resp, err := d.Client.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return err
	}
	defer resp.Close()
	return resp.Wait(ctx)
}

// BridgeOption is the network option that names a bridge network's Linux interface.
const BridgeOption = docker.BridgeNameOption

func (d DockerAPI) Networks(ctx context.Context) ([]NetInfo, error) {
	res, err := d.Client.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("driver", "bridge")})
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	var out []NetInfo
	for _, n := range res.Items {
		if n.Driver != "bridge" {
			continue
		}
		br := docker.NetworkBridge(d.Engine == engine.Podman, n.Name, n.ID, n.Options)
		isSandbox := n.Name == SandboxNetworkName || n.Labels[docker.LabelSandbox] != "" || strings.HasPrefix(br, SandboxBridgePrefix)
		if !isSandbox && !strings.HasPrefix(n.Name, "berth-") {
			continue
		}
		if isSandbox {
			// Sandbox networks are reported only so IPv6 firewall health checks cover bsx-* bridges;
			// they never receive tenant gateways or BERTH-ISO-* rules.
			out = append(out, NetInfo{Name: n.Name, Bridge: br, IPv6: n.EnableIPv6, Sandbox: true})
			continue
		}
		ni := NetInfo{Name: n.Name, Bridge: br, IPv6: n.EnableIPv6}
		// Environment networks (EnsureNetwork) serve project config on their gateway.
		if n.Labels["berth.managed"] == "1" && n.Labels["berth.buildkit"] == "" {
			for _, c := range n.IPAM.Config {
				if c.Gateway.IsValid() {
					ni.Gateways = append(ni.Gateways, c.Gateway)
				} else if c.Subnet.IsValid() && c.Subnet.Addr().Is4() {
					ni.Gateways = append(ni.Gateways, c.Subnet.Masked().Addr().Next())
				}
			}
		}
		out = append(out, ni)
	}
	return out, nil
}

func (d DockerAPI) ListProxies(ctx context.Context) ([]ProxyContainer, error) {
	res, err := d.Client.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", LabelSystem+"="+SystemProxy),
	})
	if err != nil {
		return nil, fmt.Errorf("list proxies: %w", err)
	}
	var out []ProxyContainer
	for _, c := range res.Items {
		pc := ProxyContainer{ID: c.ID, Labels: c.Labels, Running: c.State == container.StateRunning, IPs: map[string]netip.Addr{}}
		if len(c.Names) > 0 {
			pc.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		if c.NetworkSettings != nil {
			for name, ep := range c.NetworkSettings.Networks {
				if ep != nil && ep.IPAddress.IsValid() {
					pc.IPs[name] = ep.IPAddress
				}
			}
		}
		out = append(out, pc)
	}
	return out, nil
}

func (d DockerAPI) CreateProxy(ctx context.Context, s ProxySpec) (string, error) {
	if ref, found, err := docker.FindPinnedImage(ctx, d.Client, s.Image); err == nil && found {
		s.Image = ref // the key label keeps the pinned reference
	}
	mem := int64(128) << 20
	pids := int64(256)
	stop := 5
	res, err := d.Client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: s.Name,
		Config: &container.Config{
			Image:       s.Image,
			Labels:      s.Labels,
			StopTimeout: &stop,
		},
		HostConfig: &container.HostConfig{
			NetworkMode:   container.NetworkMode(s.Network),
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig: d.Engine.LogConfig(container.LogConfig{
				Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"},
			}),
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
			Sysctls:     map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
			Resources: container.Resources{
				Memory: mem, MemorySwap: mem, PidsLimit: &pids, NanoCPUs: 1_000_000_000,
			},
		},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			s.Network: {Aliases: append([]string(nil), s.Aliases...)},
		}},
	})
	if err != nil {
		return "", fmt.Errorf("create proxy: %w", err)
	}
	id := res.ID
	cleanup := func() {
		_, _ = d.Client.ContainerRemove(context.WithoutCancel(ctx), id, client.ContainerRemoveOptions{Force: true})
	}
	if err := d.CopyConfig(ctx, id, s.Config); err != nil {
		cleanup()
		return "", err
	}
	if err := d.Start(ctx, id); err != nil {
		cleanup()
		return "", err
	}
	return id, nil
}

func (d DockerAPI) CopyConfig(ctx context.Context, id string, cfg []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: configName, Mode: 0o644, Size: int64(len(cfg)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(cfg); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if _, err := d.Client.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: configDir, Content: &buf}); err != nil {
		return fmt.Errorf("copy proxy config: %w", err)
	}
	return nil
}

func (d DockerAPI) Reload(ctx context.Context, id string) error {
	if _, err := d.Client.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "USR2"}); err != nil {
		return fmt.Errorf("reload proxy: %w", err)
	}
	return nil
}

// Start starts the container and waits briefly for it to stay up: HAProxy exits at once on a
// config it cannot load.
func (d DockerAPI) Start(ctx context.Context, id string) error {
	if _, err := d.Client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start proxy: %w", err)
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		ins, err := d.Client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("inspect proxy: %w", err)
		}
		st := ins.Container.State
		if st != nil && !st.Running && !st.Restarting {
			return fmt.Errorf("proxy exited at start (exit code %d)", st.ExitCode)
		}
		if time.Now().After(deadline) {
			if st != nil && st.Running {
				return nil
			}
			return errors.New("proxy did not start")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (d DockerAPI) Rename(ctx context.Context, id, name string) error {
	if _, err := d.Client.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: name}); err != nil {
		return fmt.Errorf("rename proxy: %w", err)
	}
	return nil
}

func (d DockerAPI) Remove(ctx context.Context, id string) error {
	_, err := d.Client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove proxy: %w", err)
	}
	return nil
}

// BerthContainers lists containers labelled berth.managed=1 (instances, jobs, networks' system
// helpers) with their networks and published TCP ports.
func (d DockerAPI) BerthContainers(ctx context.Context) ([]BerthContainer, error) {
	res, err := d.Client.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", docker.LabelManaged+"=1"),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]BerthContainer, 0, len(res.Items))
	for _, c := range res.Items {
		bc := BerthContainer{
			ID: c.ID, Labels: c.Labels, IPs: map[string]netip.Addr{},
			// A restarting container is about to run again with the same resolver settings.
			Running: c.State == container.StateRunning || c.State == container.StateRestarting,
		}
		if c.NetworkSettings != nil {
			for name, ep := range c.NetworkSettings.Networks {
				bc.Networks = append(bc.Networks, name)
				if ep != nil && ep.IPAddress.IsValid() && ep.IPAddress.Unmap().Is4() {
					bc.IPs[name] = ep.IPAddress.Unmap()
				}
			}
			sort.Strings(bc.Networks)
		}
		for _, p := range c.Ports {
			if p.Type == "tcp" && p.PublicPort != 0 {
				bc.Ports = append(bc.Ports, PortBinding{HostIP: p.IP, HostPort: p.PublicPort, ContainerPort: p.PrivatePort})
			}
		}
		out = append(out, bc)
	}
	return out, nil
}
