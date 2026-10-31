// Package volcopy copies stopped service volumes through Docker's archive API. Helpers are
// created, never started; neither an executable nor a network image is needed.
package volcopy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const helperImage = "berth-volume-helper:1"
const ownerLabel = "berth.volume-transfer"

// Docker is the archive and lifecycle subset consumed by Runner. There is deliberately no
// ContainerStart method: even an empty helper must never execute.
type Docker interface {
	ImageImport(context.Context, client.ImageImportSource, string, client.ImageImportOptions) (client.ImageImportResult, error)
	ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error)
	VolumeInspect(context.Context, string, client.VolumeInspectOptions) (client.VolumeInspectResult, error)
	VolumeCreate(context.Context, client.VolumeCreateOptions) (client.VolumeCreateResult, error)
	VolumeRemove(context.Context, string, client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerCreate(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	CopyFromContainer(context.Context, string, client.CopyFromContainerOptions) (client.CopyFromContainerResult, error)
	CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error)
}

// IDs match the panel's server-generated identifiers; the final component matches a Docker
// volume label. This excludes platform volumes, slashes and option-like names.
var volumeRE = regexp.MustCompile(`^berth-[a-z]+_[a-z0-9_]{1,64}-[a-z]+_[a-z0-9_]{1,64}-[a-z]+_[a-z0-9_]{1,64}-[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

func validRequest(volume, transfer, token string) error {
	if len(volume) > 255 || !volumeRE.MatchString(volume) {
		return errors.New("invalid service volume name")
	}
	if transfer == "" || len(transfer) > 256 || token == "" || len(token) > 1024 {
		return errors.New("invalid volume transfer credentials")
	}
	return nil
}

// Runner is shared by commands. Per-volume exclusion prevents concurrent local copies;
// callers must also stop workloads and prevent starts for the duration of a transfer.
type Runner struct {
	Docker  Docker
	active  sync.Map
	imageMu sync.Mutex
	imageID string
}

func (r *Runner) acquire(volume string) (func(), error) {
	if _, busy := r.active.LoadOrStore(volume, true); busy {
		return nil, errors.New("volume transfer already in progress")
	}
	return func() { r.active.Delete(volume) }, nil
}

func (r *Runner) image(ctx context.Context) (string, error) {
	r.imageMu.Lock()
	defer r.imageMu.Unlock()
	if r.imageID != "" {
		if _, err := r.Docker.ImageInspect(ctx, r.imageID); err == nil {
			return r.imageID, nil
		} else if !errdefs.IsNotFound(err) {
			return "", errors.New("inspect volume helper image failed")
		}
	}
	// Always import our own empty rootfs on first use. An arbitrary preexisting tag, even
	// one with copied labels, is not evidence that its filesystem or image config is safe.
	var root bytes.Buffer
	if err := tar.NewWriter(&root).Close(); err != nil {
		return "", err
	}
	body, err := r.Docker.ImageImport(ctx, client.ImageImportSource{Source: &root, SourceName: "-"}, helperImage,
		client.ImageImportOptions{Changes: []string{"LABEL berth.system=volume-helper", "LABEL berth.volume-helper=1"}})
	if err != nil {
		return "", errors.New("import volume helper image failed")
	}
	defer body.Close()
	// Progress errors are delivered in a successful HTTP response. Bound the JSON body,
	// and never return daemon-provided text (it may quote archive contents).
	limited := &io.LimitedReader{R: body, N: (1 << 20) + 1}
	dec := json.NewDecoder(limited)
	importedID := ""
	for {
		var progress struct {
			Status      string `json:"status"`
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&progress); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", errors.New("invalid volume helper import response")
		}
		if progress.Error != "" || progress.ErrorDetail != nil {
			return "", errors.New("volume helper image import failed")
		}
		if len(progress.Status) == 71 && progress.Status[:7] == "sha256:" {
			if _, err := hex.DecodeString(progress.Status[7:]); err == nil {
				importedID = progress.Status
			}
		}
	}
	if limited.N == 0 || importedID == "" {
		return "", errors.New("incomplete volume helper import response")
	}
	image, err := r.Docker.ImageInspect(ctx, importedID)
	if err != nil || image.ID != importedID || image.Config == nil || image.Config.Labels["berth.volume-helper"] != "1" || image.Config.Labels["berth.system"] != "volume-helper" {
		return "", errors.New("volume helper image verification failed")
	}
	r.imageID = image.ID // use immutable ID, never a mutable tag, when creating helpers
	return r.imageID, nil
}

func (r *Runner) unused(ctx context.Context, volume string) error {
	// Inspect all mounts because paused and restarting containers are writers too. Stopped
	// source containers remain available for rollback; the panel holds starts during copying.
	all, err := r.Docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("volume", volume)})
	if err != nil {
		return errors.New("check volume users failed")
	}
	for _, c := range all.Items {
		inspect, err := r.Docker.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil {
			return errors.New("inspect volume user failed")
		}
		for _, m := range inspect.Container.Mounts {
			if m.Type == mount.TypeVolume && m.Name == volume {
				state := inspect.Container.State
				if state == nil || state.Running || state.Restarting || state.Paused {
					return errors.New("volume is in use by an active container")
				}
			}
		}
	}
	return nil
}

func (r *Runner) helper(ctx context.Context, volume, image, owner string, readonly bool) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("helper identity: %w", err)
	}
	name := "berth-volume-helper-" + hex.EncodeToString(nonce[:])
	c, err := r.Docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{Image: image, Cmd: []string{"/never-start"}, NetworkDisabled: true,
			Labels: map[string]string{"berth.system": "volume-helper", ownerLabel: owner}},
		HostConfig: &container.HostConfig{NetworkMode: "none", ReadonlyRootfs: true,
			CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"},
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: "/data", ReadOnly: readonly,
				VolumeOptions: &mount.VolumeOptions{NoCopy: true}}}},
	})
	if err != nil || c.ID == "" {
		// A cancelled HTTP response does not prove Docker did not create the container.
		// Its unguessable assigned name lets cleanup resolve that ambiguous outcome.
		return name, errors.Join(errors.New("create volume helper failed"), r.removeHelper(name))
	}
	return c.ID, nil
}

func (r *Runner) removeHelper(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := r.Docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if err != nil && !errdefs.IsNotFound(err) {
		return errors.New("remove volume helper failed")
	}
	return nil
}

func (r *Runner) createVolume(ctx context.Context, name string, labels map[string]string) (string, error) {
	_, err := r.Docker.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err == nil {
		// Empty preexisting targets are refused too: streaming extraction cannot roll back
		// partial writes without deleting data this transfer does not own.
		return "", errors.New("destination volume already exists")
	}
	if !errdefs.IsNotFound(err) {
		return "", errors.New("inspect destination volume failed")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("volume ownership marker: %w", err)
	}
	owner := hex.EncodeToString(nonce[:])
	labels = maps.Clone(labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ownerLabel] = owner
	v, err := r.Docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Driver: "local", Labels: labels})
	if err != nil {
		// Docker may have completed the create after its response was lost. The random
		// marker distinguishes that case from another actor's destination.
		return "", errors.Join(errors.New("create destination volume failed"), r.removeVolume(name, owner))
	}
	// Docker create is idempotent, not exclusive. A competing creation must not become ours.
	if v.Volume.Name != name || v.Volume.Labels[ownerLabel] != owner || v.Volume.Driver != "local" || len(v.Volume.Options) != 0 {
		return "", errors.New("destination volume ownership changed")
	}
	return owner, nil
}

func (r *Runner) removeVolume(name, owner string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, err := r.Docker.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil || v.Volume.Labels[ownerLabel] != owner {
		return errors.New("destination cleanup ownership check failed")
	}
	if _, err := r.Docker.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil {
		return errors.New("remove failed destination volume failed")
	}
	return nil
}
