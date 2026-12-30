package main

// ---------- panel move: Headscale's container, through Docker (panelmove owner) ----------

import (
	"context"
	"errors"
	"fmt"
	"io"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// headscaleMoveLabel, on the container a move-in created, names the move.
const headscaleMoveLabel = core.HeadscaleMoveLabel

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
	out.Spec, out.Unsupported = headscale.SpecOf(c)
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

// headscaleCreateOptions is the container a move creates from a spec.
func headscaleCreateOptions(name string, spec panelmove.HeadscaleSpec, moveID string) (client.ContainerCreateOptions, error) {
	return headscale.CreateOptions(name, spec, map[string]string{headscaleMoveLabel: moveID})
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
