package main

// ---------- panel move: Headscale's container, through Docker (panelmove owner) ----------

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sort"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/panelmove"
)

// headscaleMoveLabel, on the container a move-in created, names the move.
const headscaleMoveLabel = "berth.panel-move"

var errNoHeadscale = errors.New("no such container")

// headscaleContainer is the container as a move sees it.
type headscaleContainer struct {
	Spec        panelmove.HeadscaleSpec
	Running     bool
	Unsupported []string
	MoveID      string // headscaleMoveLabel ("": not created by a move-in)
}

// headscaleDocker is Docker as moving Headscale needs it; tests replace it.
type headscaleDocker interface {
	// Inspect describes the container (errNoHeadscale: there is none by that name).
	Inspect(ctx context.Context, name string) (*headscaleContainer, error)
	// Stop stops it for good: its restart policy is cleared first, so neither Docker nor a
	// reboot starts a Headscale whose data moved.
	Stop(ctx context.Context, name string) error
	// Start gives it its restart policy back and starts it.
	Start(ctx context.Context, name, restart string, restartMax int) error
	SaveImage(ctx context.Context, imageID string, w io.Writer) error
	HasImage(ctx context.Context, imageID string) (bool, error)
	LoadImage(ctx context.Context, r io.Reader) error
	// TagImage names a loaded image, so node cleanup does not take it for a leftover.
	TagImage(ctx context.Context, imageID, ref string) error
	// Remove stops and removes a container (a move that is cancelled).
	Remove(ctx context.Context, name string) error
	// RemoveImageName takes a name TagImage gave away again. Docker deletes the image with
	// its last name unless a container or another name still uses it; a name that is not
	// there is no error.
	RemoveImageName(ctx context.Context, ref string) error
	// Create creates the container from the spec, labelled with the move.
	Create(ctx context.Context, name string, spec panelmove.HeadscaleSpec, moveID string) error
}

type mobyHeadscale struct{}

func (mobyHeadscale) client() (*client.Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	return cli, nil
}

// headscaleSpecOf reads how a container runs, and why a move could not run the same one
// elsewhere. Only what it can reproduce is accepted: host paths, published ports, tmpfs.
func headscaleSpecOf(c container.InspectResponse) (panelmove.HeadscaleSpec, []string) {
	var spec panelmove.HeadscaleSpec
	if c.Config == nil || c.HostConfig == nil {
		return spec, []string{"Docker did not report how the container is configured"}
	}
	var no []string
	cfg, host := c.Config, c.HostConfig
	spec = panelmove.HeadscaleSpec{Image: cfg.Image, ImageID: c.Image, Entrypoint: cfg.Entrypoint, Cmd: cfg.Cmd, Env: cfg.Env, User: cfg.User, WorkingDir: cfg.WorkingDir,
		Tmpfs: host.Tmpfs, ReadOnly: host.ReadonlyRootfs, Restart: string(host.RestartPolicy.Name), RestartMax: host.RestartPolicy.MaximumRetryCount,
		CapAdd: host.CapAdd, CapDrop: host.CapDrop}
	if spec.ImageID == "" {
		no = append(no, "Docker did not report the container's image")
	}
	switch mode := string(host.NetworkMode); mode {
	case "", "default", "bridge":
		spec.Network = "bridge"
	case "host":
		spec.Network = "host"
	default:
		no = append(no, "it is attached to the Docker network "+mode)
	}
	if host.Privileged {
		no = append(no, "it runs privileged")
	}
	if len(host.VolumesFrom) > 0 {
		no = append(no, "it takes volumes from another container")
	}
	for _, m := range c.Mounts {
		switch m.Type {
		case mount.TypeBind:
			spec.Mounts = append(spec.Mounts, panelmove.HeadscaleMount{Source: m.Source, Target: m.Destination, ReadOnly: !m.RW})
		case mount.TypeTmpfs:
			if _, ok := host.Tmpfs[m.Destination]; !ok {
				no = append(no, "its tmpfs mount at "+m.Destination+" is not a plain --tmpfs")
			}
		case mount.TypeVolume:
			no = append(no, "its data at "+m.Destination+" is in a Docker volume ("+m.Name+"), not a host directory")
		default:
			no = append(no, fmt.Sprintf("its mount at %s is of type %s", m.Destination, m.Type))
		}
	}
	sort.Slice(spec.Mounts, func(i, j int) bool { return spec.Mounts[i].Target < spec.Mounts[j].Target })
	for port, binds := range host.PortBindings {
		for _, b := range binds {
			p := panelmove.HeadscalePort{HostPort: b.HostPort, Container: port.String()}
			if b.HostIP.IsValid() {
				p.HostIP = b.HostIP.String()
			}
			spec.Ports = append(spec.Ports, p)
		}
	}
	sort.Slice(spec.Ports, func(i, j int) bool {
		return spec.Ports[i].Container+spec.Ports[i].HostPort < spec.Ports[j].Container+spec.Ports[j].HostPort
	})
	return spec, no
}

func (m mobyHeadscale) Inspect(ctx context.Context, name string) (*headscaleContainer, error) {
	cli, err := m.client()
	if err != nil {
		return nil, err
	}
	defer cli.Close()
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, errNoHeadscale
	}
	if err != nil {
		return nil, err
	}
	c := ins.Container
	out := &headscaleContainer{Running: c.State != nil && c.State.Running}
	out.Spec, out.Unsupported = headscaleSpecOf(c)
	if c.Config != nil {
		out.MoveID = c.Config.Labels[headscaleMoveLabel]
	}
	return out, nil
}

func (m mobyHeadscale) Stop(ctx context.Context, name string) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	if _, err := cli.ContainerUpdate(ctx, name, client.ContainerUpdateOptions{RestartPolicy: &container.RestartPolicy{Name: container.RestartPolicyDisabled}}); err != nil {
		return fmt.Errorf("clear the restart policy: %w", err)
	}
	timeout := 30
	if _, err := cli.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		return err
	}
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if ins.Container.State != nil && ins.Container.State.Running {
		return errors.New("the container is still running after the stop")
	}
	return nil
}

func (m mobyHeadscale) Start(ctx context.Context, name, restart string, restartMax int) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	if restart != "" {
		policy := container.RestartPolicy{Name: container.RestartPolicyMode(restart)}
		if policy.Name == container.RestartPolicyOnFailure {
			policy.MaximumRetryCount = restartMax
		}
		if _, err := cli.ContainerUpdate(ctx, name, client.ContainerUpdateOptions{RestartPolicy: &policy}); err != nil {
			return fmt.Errorf("restore the restart policy: %w", err)
		}
	}
	_, err = cli.ContainerStart(ctx, name, client.ContainerStartOptions{})
	return err
}

func (m mobyHeadscale) SaveImage(ctx context.Context, imageID string, w io.Writer) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	rc, err := cli.ImageSave(ctx, []string{imageID})
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, rc)
	return err
}

func (m mobyHeadscale) HasImage(ctx context.Context, imageID string) (bool, error) {
	cli, err := m.client()
	if err != nil {
		return false, err
	}
	defer cli.Close()
	_, err = cli.ImageInspect(ctx, imageID)
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (m mobyHeadscale) LoadImage(ctx context.Context, r io.Reader) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	res, err := cli.ImageLoad(ctx, r, client.ImageLoadWithQuiet(true))
	if err != nil {
		return err
	}
	defer res.Close()
	// The load is done when Docker's answer ends.
	_, err = io.Copy(io.Discard, res)
	return err
}

// headscaleCreateOptions is the container a spec asks for.
func headscaleCreateOptions(name string, spec panelmove.HeadscaleSpec, moveID string) (client.ContainerCreateOptions, error) {
	cfg := &container.Config{Image: spec.ImageID, Entrypoint: spec.Entrypoint, Cmd: spec.Cmd, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir,
		Labels: map[string]string{headscaleMoveLabel: moveID}, ExposedPorts: network.PortSet{}}
	host := &container.HostConfig{ReadonlyRootfs: spec.ReadOnly, Tmpfs: spec.Tmpfs, CapAdd: spec.CapAdd, CapDrop: spec.CapDrop,
		NetworkMode: container.NetworkMode(spec.Network), PortBindings: network.PortMap{},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyMode(spec.Restart)}}
	if host.RestartPolicy.Name == container.RestartPolicyOnFailure {
		host.RestartPolicy.MaximumRetryCount = spec.RestartMax
	}
	for _, m := range spec.Mounts {
		bind := m.Source + ":" + m.Target
		if m.ReadOnly {
			bind += ":ro"
		}
		if !slices.Contains(host.Binds, bind) {
			host.Binds = append(host.Binds, bind)
		}
	}
	for _, p := range spec.Ports {
		port, err := network.ParsePort(p.Container)
		if err != nil {
			return client.ContainerCreateOptions{}, fmt.Errorf("port %q: %w", p.Container, err)
		}
		b := network.PortBinding{HostPort: p.HostPort}
		if p.HostIP != "" {
			if b.HostIP, err = netip.ParseAddr(p.HostIP); err != nil {
				return client.ContainerCreateOptions{}, fmt.Errorf("port %q: %w", p.Container, err)
			}
		}
		cfg.ExposedPorts[port] = struct{}{}
		host.PortBindings[port] = append(host.PortBindings[port], b)
	}
	return client.ContainerCreateOptions{Name: name, Config: cfg, HostConfig: host}, nil
}

func (m mobyHeadscale) Create(ctx context.Context, name string, spec panelmove.HeadscaleSpec, moveID string) error {
	opts, err := headscaleCreateOptions(name, spec, moveID)
	if err != nil {
		return err
	}
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.ContainerCreate(ctx, opts)
	return err
}

func (m mobyHeadscale) TagImage(ctx context.Context, imageID, ref string) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.ImageTag(ctx, client.ImageTagOptions{Source: imageID, Target: ref})
	return err
}

func (m mobyHeadscale) Remove(ctx context.Context, name string) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	if _, err := cli.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func (m mobyHeadscale) RemoveImageName(ctx context.Context, ref string) error {
	cli, err := m.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	// Not forced, children not pruned: only the name, and the image if nothing else holds it.
	if _, err := cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
		return err
	}
	return nil
}
