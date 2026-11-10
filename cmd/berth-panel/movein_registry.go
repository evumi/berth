package main

// ---------- panel move: the image registry (panelmove owner) ----------

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/registry"
)

// The images of the old panel's registry are copied into a registry on this machine: before
// the switch everything (the admin may switch once it is done), after it what was built in
// between. Both are the same copy; it skips what is already here.

// registryVolumeMarker, in the move-in's registry directory, says this move created the
// registry's storage volume: a cancel removes it, and leaves one that was already here.
const registryVolumeMarker = "created-volume"

// registryHost runs the registry on this machine before a panel does; tests replace it.
type registryHost interface {
	// Start runs the registry container at addr with the old registry's credential and a
	// certificate from the panel CA in caDir. scratch holds its material and the marker.
	Start(ctx context.Context, addr string, info *panelmove.RegistryInfo, caDir, scratch string) error
	// Remove undoes Start for a cancelled move.
	Remove(ctx context.Context, scratch string) error
}

type dockerRegistryHost struct{}

func (dockerRegistryHost) Start(ctx context.Context, addr string, info *panelmove.RegistryInfo, caDir, scratch string) error {
	ca, err := agentsrv.LoadOrCreateCA(caDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return err
	}
	reg, err := registry.New(registry.Config{Addr: addr, DataDir: scratch, Password: info.Password}, nil, ca.IssueServerCert)
	if err != nil {
		return err
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer cli.Close()
	if _, err := cli.VolumeInspect(ctx, registry.DefaultVolume, client.VolumeInspectOptions{}); cerrdefs.IsNotFound(err) {
		if err := os.WriteFile(filepath.Join(scratch, registryVolumeMarker), nil, 0o600); err != nil {
			return err
		}
	}
	_, err = reg.Ensure(ctx, cli)
	return err
}

func (dockerRegistryHost) Remove(ctx context.Context, scratch string) error {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer cli.Close()
	ins, err := cli.ContainerInspect(ctx, registry.DefaultName, client.ContainerInspectOptions{})
	switch {
	case err == nil:
		// Only Berth's registry, never a container that merely has the name.
		if c := ins.Container; c.Config != nil && c.Config.Labels[registry.LabelSystem] == "registry" {
			if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
				return err
			}
		}
	case !cerrdefs.IsNotFound(err):
		return err
	}
	if _, err := os.Stat(filepath.Join(scratch, registryVolumeMarker)); err == nil {
		if _, err := cli.VolumeRemove(ctx, registry.DefaultVolume, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			return err
		}
	}
	return os.RemoveAll(scratch)
}

// registryScratch is where the move-in keeps the target registry's material.
func registryScratch(statusFile string) string { return statusFile + ".registry" }

// undoRegistry is "move-in --undo-registry": the agent runs it when a move is cancelled.
func undoRegistry(ctx context.Context, statusFile string, host registryHost) error {
	scratch := registryScratch(statusFile)
	if _, err := os.Stat(scratch); errors.Is(err, os.ErrNotExist) {
		return nil // this move started no registry here
	}
	return host.Remove(ctx, scratch)
}

// registryClient reaches the registry on this machine: its certificate is from the panel CA.
func registryClient(caDir string) (*http.Client, error) {
	pem, err := os.ReadFile(filepath.Join(caDir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("the panel CA certificate is unreadable")
	}
	return &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, ResponseHeaderTimeout: time.Minute}}, nil
}

func (a *autoMoveIn) registryTarget(addr string, info *panelmove.RegistryInfo, caDir string) (panelmove.RegistryEndpoint, error) {
	if a.registryDst != nil {
		return a.registryDst(addr, info, caDir)
	}
	cl, err := registryClient(caDir)
	if err != nil {
		return panelmove.RegistryEndpoint{}, err
	}
	return panelmove.RegistryEndpoint{Base: "https://" + addr, Client: cl,
		Authorize: func(r *http.Request) { r.SetBasicAuth(info.Username, info.Password) }}, nil
}

// registrySource is the old panel's registry at the first of its addresses that answers.
func (a *autoMoveIn) registrySource(ctx context.Context, bearer string) (panelmove.RegistryEndpoint, error) {
	// No answer within a minute is a failed attempt; a blob may take long.
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: time.Minute, DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSHandshakeTimeout: 10 * time.Second}}
	var last error
	for _, base := range a.from {
		e := panelmove.RegistryEndpoint{Base: base + panelmove.RegistryPath, Client: cl,
			Authorize: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+bearer) }}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.Base+"/v2/", nil)
		if err != nil {
			return e, err
		}
		e.Authorize(req)
		resp, err := cl.Do(req)
		if err != nil {
			last = errors.New("the old panel is unreachable")
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return e, nil
		}
		last = fmt.Errorf("the old panel's registry answered HTTP %d", resp.StatusCode)
	}
	return panelmove.RegistryEndpoint{}, last
}

// copyRegistry copies the old registry's images here, trying again until it is done, ctx
// ends or the deadline passes. A failure is reported in the status, never returned as the
// move-in's own: a panel without some images is repaired by building again, a move-in that
// stopped is a panel that never arrives. start is whether to run the registry first (before a
// panel runs here; afterwards the panel keeps its own).
func (a *autoMoveIn) copyRegistry(ctx context.Context, b *panelmove.Bundle, bearer, caDir, stage string, start bool, deadline time.Time) {
	addr := b.TargetRegistryAddr()
	if b.Registry == nil || addr == "" || a.statusFile == "" {
		return
	}
	once := func() (panelmove.RegistryProgress, error) {
		p := panelmove.RegistryProgress{State: "copying", Stage: stage}
		if start {
			if err := a.registry.Start(ctx, addr, b.Registry, caDir, registryScratch(a.statusFile)); err != nil {
				return p, fmt.Errorf("start the registry on this node: %w", err)
			}
		}
		src, err := a.registrySource(ctx, bearer)
		if err != nil {
			return p, err
		}
		dst, err := a.registryTarget(addr, b.Registry, caDir)
		if err != nil {
			return p, err
		}
		var wrote time.Time
		return panelmove.SyncRegistry(ctx, src, dst, func(p panelmove.RegistryProgress) {
			// Every blob would be a write of the status file; once a second says enough.
			if p.State != "copying" || time.Since(wrote) > time.Second {
				p.Stage, wrote = stage, time.Now()
				a.registryStatus(&p)
			}
		})
	}
	a.registryStatus(&panelmove.RegistryProgress{State: "copying", Stage: stage})
	for {
		p, err := once()
		p.Stage = stage
		if err == nil {
			a.registryStatus(&p)
			return
		}
		if ctx.Err() != nil {
			return // stopped on purpose (the switch came): the next stage reports
		}
		p.State, p.Error = "failed", err.Error()
		a.registryStatus(&p)
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.registryRetry):
		}
	}
}
