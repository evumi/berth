package headscale

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// ErrNoContainer: there is no container by that name.
var ErrNoContainer = errors.New("no such container")

// Image is a local image: its id and the defaults a container inherits from it.
type Image struct {
	ID         string
	Env        []string
	Labels     map[string]string
	Entrypoint []string
	Cmd        []string
	User       string
	WorkingDir string
	Ports      []string // "8080/tcp"
}

// Docker is the engine as the operations need it; tests replace it. ref is a container's name
// or id.
type Docker interface {
	Inspect(ctx context.Context, ref string) (*container.InspectResponse, error) // ErrNoContainer
	Create(ctx context.Context, opts client.ContainerCreateOptions) (id string, err error)
	Start(ctx context.Context, ref string) error
	// Stop stops it and fails unless it is stopped afterwards.
	Stop(ctx context.Context, ref string) error
	SetRestart(ctx context.Context, ref string, p container.RestartPolicy) error
	Rename(ctx context.Context, ref, name string) error
	// Remove stops and removes it; one that is gone is no error.
	Remove(ctx context.Context, ref string) error
	Wait(ctx context.Context, ref string) (exit int, err error)
	Logs(ctx context.Context, ref string) string // the last lines, for an error
	Exec(ctx context.Context, ref string, argv []string) (stdout []byte, stderr string, exit int, err error)
	// Image is the local image (nil, nil: there is none by that reference or id).
	Image(ctx context.Context, ref string) (*Image, error)
	Pull(ctx context.Context, ref string) error
	RootDir(ctx context.Context) (string, error)
}

const (
	// callLimit bounds one request: a daemon that accepts connections and never answers would
	// otherwise keep Headscale stopped for ever, with nobody going back.
	callLimit   = time.Minute
	stopSeconds = 30
)

// Moby is the machine's Docker.
type Moby struct {
	Limit time.Duration // of one request; default callLimit
}

// do runs one request. extra is what the request may take by itself; negative: only ctx ends it.
func (m Moby) do(ctx context.Context, extra time.Duration, f func(context.Context, *client.Client) error) error {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer cli.Close()
	if extra >= 0 {
		limit := m.Limit
		if limit <= 0 {
			limit = callLimit
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit+extra)
		defer cancel()
	}
	return f(ctx, cli)
}

func (m Moby) Inspect(ctx context.Context, ref string) (out *container.InspectResponse, err error) {
	err = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		ins, err := cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			return ErrNoContainer
		}
		if err == nil {
			out = &ins.Container
		}
		return err
	})
	return out, err
}

func (m Moby) Create(ctx context.Context, opts client.ContainerCreateOptions) (id string, err error) {
	err = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		res, err := cli.ContainerCreate(ctx, opts)
		id = res.ID
		return err
	})
	return id, err
}

func (m Moby) Start(ctx context.Context, ref string) error {
	return m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		_, err := cli.ContainerStart(ctx, ref, client.ContainerStartOptions{})
		return err
	})
}

func (m Moby) Stop(ctx context.Context, ref string) error {
	return m.do(ctx, stopSeconds*time.Second, func(ctx context.Context, cli *client.Client) error {
		timeout := stopSeconds
		if _, err := cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
			return err
		}
		ins, err := cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
		if err != nil {
			return err
		}
		if ins.Container.State != nil && ins.Container.State.Running {
			return errors.New("the container is still running after the stop")
		}
		return nil
	})
}

func (m Moby) SetRestart(ctx context.Context, ref string, p container.RestartPolicy) error {
	return m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		_, err := cli.ContainerUpdate(ctx, ref, client.ContainerUpdateOptions{RestartPolicy: &p})
		return err
	})
}

func (m Moby) Rename(ctx context.Context, ref, name string) error {
	return m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		_, err := cli.ContainerRename(ctx, ref, client.ContainerRenameOptions{NewName: name})
		return err
	})
}

func (m Moby) Remove(ctx context.Context, ref string) error {
	return m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		_, err := cli.ContainerRemove(ctx, ref, client.ContainerRemoveOptions{Force: true})
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return err
	})
}

func (m Moby) Wait(ctx context.Context, ref string) (exit int, err error) {
	err = m.do(ctx, -1, func(ctx context.Context, cli *client.Client) error {
		res := cli.ContainerWait(ctx, ref, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
		select {
		case r := <-res.Result:
			exit = int(r.StatusCode)
			return nil
		case err := <-res.Error:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return exit, err
}

const maxOutput = 8 << 20

func (m Moby) Logs(ctx context.Context, ref string) string {
	var out bytes.Buffer
	_ = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		rc, err := cli.ContainerLogs(ctx, ref, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "5"})
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = stdcopy.StdCopy(&out, &out, io.LimitReader(rc, 64<<10))
		return err
	})
	return tail(out.String(), 1000)
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = "…" + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}

func (m Moby) Exec(ctx context.Context, ref string, argv []string) (out []byte, errOut string, exit int, err error) {
	err = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		ex, err := cli.ExecCreate(ctx, ref, client.ExecCreateOptions{Cmd: argv, AttachStdout: true, AttachStderr: true})
		if err != nil {
			return err
		}
		att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
		if err != nil {
			return err
		}
		// A deadline must end the read: the attached connection does not watch ctx.
		stop := context.AfterFunc(ctx, att.Close)
		defer stop()
		defer att.Close()
		var stdout, stderr bytes.Buffer
		if _, err := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(att.Reader, maxOutput)); err != nil {
			return err
		}
		res, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		if err != nil {
			return err
		}
		out, errOut, exit = stdout.Bytes(), tail(stderr.String(), 1000), res.ExitCode
		return nil
	})
	return out, errOut, exit, err
}

func (m Moby) Image(ctx context.Context, ref string) (out *Image, err error) {
	err = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		ins, err := cli.ImageInspect(ctx, ref)
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &Image{ID: ins.ID}
		if c := ins.Config; c != nil {
			out.Env, out.Labels, out.Entrypoint, out.Cmd, out.User, out.WorkingDir = c.Env, c.Labels, c.Entrypoint, c.Cmd, c.User, c.WorkingDir
			for p := range c.ExposedPorts {
				out.Ports = append(out.Ports, p)
			}
		}
		return nil
	})
	return out, err
}

func (m Moby) Pull(ctx context.Context, ref string) error {
	return m.do(ctx, -1, func(ctx context.Context, cli *client.Client) error {
		pull, err := cli.ImagePull(ctx, ref, client.ImagePullOptions{})
		if err != nil {
			return err
		}
		defer pull.Close()
		return pull.Wait(ctx)
	})
}

func (m Moby) RootDir(ctx context.Context) (dir string, err error) {
	err = m.do(ctx, 0, func(ctx context.Context, cli *client.Client) error {
		info, err := cli.Info(ctx, client.InfoOptions{})
		dir = info.Info.DockerRootDir
		return err
	})
	return dir, err
}

// SpecOf reads how a container runs, and why the same one could not be run again (here or, for
// a panel move, elsewhere). Only what can be reproduced is accepted: host paths, published
// ports, tmpfs.
func SpecOf(c container.InspectResponse) (panelmove.HeadscaleSpec, []string) {
	var spec panelmove.HeadscaleSpec
	if c.Config == nil || c.HostConfig == nil {
		return spec, []string{"Docker did not report how the container is configured"}
	}
	var no []string
	cfg, host := c.Config, c.HostConfig
	spec = panelmove.HeadscaleSpec{Image: cfg.Image, ImageID: c.Image, Entrypoint: cfg.Entrypoint, Cmd: cfg.Cmd, Env: cfg.Env, User: cfg.User, WorkingDir: cfg.WorkingDir,
		Tmpfs: host.Tmpfs, ReadOnly: host.ReadonlyRootfs, Restart: string(host.RestartPolicy.Name), RestartMax: host.RestartPolicy.MaximumRetryCount,
		CapAdd: host.CapAdd, CapDrop: host.CapDrop, Managed: cfg.Labels[core.HeadscaleLabel] == core.HeadscaleLabelManaged}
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
	if host.AutoRemove {
		no = append(no, "Docker deletes it when it stops (--rm)")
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

// SpecProblems are the reasons a spec and the directories it names cannot be copied and run
// again, besides those SpecOf found.
func SpecProblems(spec panelmove.HeadscaleSpec) (no []string, size int64) {
	if len(spec.Mounts) == 0 {
		no = append(no, "it mounts no host directory, so its database and keys live in the container itself")
	}
	for _, root := range spec.Roots() {
		if !cleanAbs(root) {
			no = append(no, "it mounts "+root)
		}
	}
	if outer, inner := panelmove.NestedHeadscaleRoots(spec.Roots()); outer != "" {
		no = append(no, "it mounts "+inner+", which lies inside "+outer+", another of its mounts")
	}
	if len(no) > 0 {
		return no, 0
	}
	size, err := panelmove.HeadscaleDataSize(spec.Roots())
	switch {
	case err != nil:
		no = append(no, "its directories cannot be copied: "+err.Error())
	case size > panelmove.MaxHeadscaleData:
		no = append(no, fmt.Sprintf("its directories hold %d MiB, more than the %d MiB a move carries", size>>20, panelmove.MaxHeadscaleData>>20))
	}
	return no, size
}

// CreateOptions is the container a spec asks for.
func CreateOptions(name string, spec panelmove.HeadscaleSpec, labels map[string]string) (client.ContainerCreateOptions, error) {
	image := spec.ImageID
	if image == "" {
		image = spec.Image
	}
	cfg := &container.Config{Image: image, Entrypoint: spec.Entrypoint, Cmd: spec.Cmd, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir,
		Labels: map[string]string{}, ExposedPorts: network.PortSet{}}
	for k, v := range labels {
		cfg.Labels[k] = v
	}
	if spec.Managed {
		cfg.Labels[core.HeadscaleLabel] = core.HeadscaleLabelManaged
	}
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

// onImage is the container c as it would run on another image: everything the admin set stays,
// what it had only because of the old image goes (the new image brings its own).
func onImage(c container.InspectResponse, old Image, newImage string) (*container.Config, *container.HostConfig) {
	cfg, host := *c.Config, *c.HostConfig
	cfg.Image = newImage
	cfg.Env = slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return slices.Contains(old.Env, e) })
	labels := map[string]string{}
	for k, v := range cfg.Labels {
		if ov, inherited := old.Labels[k]; (inherited && ov == v) || k == core.HeadscaleMoveLabel {
			continue
		}
		labels[k] = v
	}
	labels[core.HeadscaleLabel] = core.HeadscaleLabelManaged
	cfg.Labels = labels
	if slices.Equal(cfg.Entrypoint, old.Entrypoint) {
		cfg.Entrypoint = nil
		if slices.Equal(cfg.Cmd, old.Cmd) {
			cfg.Cmd = nil
		}
	}
	if cfg.User == old.User {
		cfg.User = ""
	}
	if cfg.WorkingDir == old.WorkingDir {
		cfg.WorkingDir = ""
	}
	ports := network.PortSet{}
	for p := range cfg.ExposedPorts {
		if _, published := host.PortBindings[p]; published || !slices.Contains(old.Ports, p.String()) {
			ports[p] = struct{}{}
		}
	}
	cfg.ExposedPorts = ports
	// The default hostname is the old container's id; with the host's network it is the host's.
	if (len(c.ID) >= 12 && cfg.Hostname == c.ID[:12]) || host.NetworkMode.IsHost() {
		cfg.Hostname, cfg.Domainname = "", ""
	}
	return &cfg, &host
}
