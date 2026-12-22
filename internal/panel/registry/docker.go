package registry

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"strconv"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// createOptions is the registry container. It is a pure function so the exposure rules are
// unit-tested: the port is published on the backend IP only, storage is a named volume, and
// auth/TLS material is copied in (no host bind mounts).
func (r *Registry) createOptions(addr string, m *material) (client.ContainerCreateOptions, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return client.ContainerCreateOptions{}, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() {
		return client.ContainerCreateOptions{}, fmt.Errorf("registry: %q is not a specific IP address", host)
	}
	if _, err := strconv.Atoi(portStr); err != nil {
		return client.ContainerCreateOptions{}, err
	}
	labels := map[string]string{LabelSystem: "registry", labelSpec: m.spec}
	maps.Copy(labels, r.cfg.Labels)
	port, _ := network.PortFrom(5000, network.TCP)
	return client.ContainerCreateOptions{
		Name: r.cfg.Name,
		Config: &container.Config{
			Image: r.cfg.Image,
			Env: []string{
				"REGISTRY_HTTP_ADDR=0.0.0.0:5000",
				"REGISTRY_HTTP_TLS_CERTIFICATE=/berth/certs/tls.crt",
				"REGISTRY_HTTP_TLS_KEY=/berth/certs/tls.key",
				"REGISTRY_AUTH=htpasswd",
				"REGISTRY_AUTH_HTPASSWD_REALM=berth",
				"REGISTRY_AUTH_HTPASSWD_PATH=/berth/auth/htpasswd",
				"REGISTRY_STORAGE_DELETE_ENABLED=true",
				// One registry process: the upload-state secret only needs to survive restarts.
				"REGISTRY_HTTP_SECRET=" + m.spec,
			},
			ExposedPorts: network.PortSet{port: {}},
			Labels:       labels,
		},
		HostConfig: &container.HostConfig{
			PortBindings:  network.PortMap{port: {{HostIP: ip, HostPort: portStr}}},
			Mounts:        []mount.Mount{{Type: mount.TypeVolume, Source: r.cfg.Volume, Target: "/var/lib/registry"}},
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:     container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			SecurityOpt:   []string{"no-new-privileges:true"},
		},
	}, nil
}

// materialTar packs the auth and TLS files for CopyToContainer at "/".
func materialTar(m *material) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	for _, d := range []string{"berth/", "berth/auth/", "berth/certs/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now}); err != nil {
			return nil, err
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"berth/auth/htpasswd", m.htpasswd}, {"berth/certs/tls.crt", m.certPEM}, {"berth/certs/tls.key", m.keyPEM}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(f.data)), ModTime: now}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// copyMaterial puts the auth and TLS files into a created container.
func copyMaterial(ctx context.Context, cli *client.Client, id string, m *material) error {
	archive, err := materialTar(m)
	if err != nil {
		return err
	}
	if _, err := cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: "/", Content: bytes.NewReader(archive)}); err != nil {
		return fmt.Errorf("registry: copy material: %w", err)
	}
	return nil
}

// Ensure makes the registry container match the current address and material: it creates it
// on first use, recreates it when the address, image or material changed (the storage volume
// is kept), and starts it when stopped. It returns ErrNotReady while the address is unknown.
func (r *Registry) Ensure(ctx context.Context, cli *client.Client) (changed bool, err error) {
	addr := r.Addr()
	if addr == "" {
		return false, ErrNotReady
	}
	m, err := r.material(addr)
	if err != nil {
		return false, err
	}
	opts, err := r.createOptions(addr, m)
	if err != nil {
		return false, err
	}
	ins, err := cli.ContainerInspect(ctx, r.cfg.Name, client.ContainerInspectOptions{})
	switch {
	case err == nil:
		c := ins.Container
		if c.Config != nil && c.Config.Labels[labelSpec] == m.spec {
			if c.State != nil && c.State.Running {
				return false, nil
			}
			// A panel that died right after creating it never copied the files in; the copy
			// is idempotent, so it runs before every start.
			if err := copyMaterial(ctx, cli, c.ID, m); err != nil {
				return false, err
			}
			if _, err := cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
				return false, fmt.Errorf("registry: start: %w", err)
			}
			return true, nil
		}
		if c.Config == nil || c.Config.Labels[LabelSystem] != "registry" {
			return false, fmt.Errorf("registry: a container named %s exists and is not Berth's registry", r.cfg.Name)
		}
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return false, fmt.Errorf("registry: replace: %w", err)
		}
	case !cerrdefs.IsNotFound(err):
		return false, fmt.Errorf("registry: inspect: %w", err)
	}

	if _, err := cli.ImageInspect(ctx, r.cfg.Image); err != nil {
		if !cerrdefs.IsNotFound(err) {
			return false, fmt.Errorf("registry: inspect image: %w", err)
		}
		resp, err := cli.ImagePull(ctx, r.cfg.Image, client.ImagePullOptions{})
		if err != nil {
			return false, fmt.Errorf("registry: pull %s: %w", r.cfg.Image, err)
		}
		err = resp.Wait(ctx)
		resp.Close()
		if err != nil {
			return false, fmt.Errorf("registry: pull %s: %w", r.cfg.Image, err)
		}
	}
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: r.cfg.Volume, Labels: opts.Config.Labels}); err != nil {
		return false, fmt.Errorf("registry: volume: %w", err)
	}
	res, err := cli.ContainerCreate(ctx, opts)
	if err != nil {
		return false, fmt.Errorf("registry: create: %w", err)
	}
	if err := copyMaterial(ctx, cli, res.ID, m); err != nil {
		_, _ = cli.ContainerRemove(context.WithoutCancel(ctx), res.ID, client.ContainerRemoveOptions{Force: true})
		return false, err
	}
	if _, err := cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return false, fmt.Errorf("registry: start: %w", err)
	}
	r.log.Info("registry container started", "addr", addr, "image", r.cfg.Image)
	return true, nil
}

// Run calls Ensure every Interval until ctx ends. Errors are logged; ErrNotReady quietly waits
// for the control node to join the mesh.
func (r *Registry) Run(ctx context.Context, cli *client.Client) error {
	if r == nil {
		return nil
	}
	t := time.NewTicker(r.cfg.Interval)
	defer t.Stop()
	var last string
	for {
		_, err := r.Ensure(ctx, cli)
		msg := ""
		if err != nil && err != ErrNotReady {
			msg = err.Error()
		}
		if msg != "" && msg != last && ctx.Err() == nil {
			r.log.Warn("registry not running", "err", err)
		}
		last = msg
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
