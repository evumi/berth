package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/store"
)

// RemoteBuilder produces an immutable image without using a deployment node to build it.
type RemoteBuilder interface {
	Ensure(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment, string) (*core.RemoteBuild, error)
	Poll(context.Context, store.OrgStore, string) (*core.RemoteBuild, error)
	Cancel(context.Context, store.OrgStore, string, core.RemoteBuildStatus) error
	Consume(context.Context, store.OrgStore, string) (*core.RemoteBuild, error)
}

// remotePlatform is the architecture of the workers when they all share arm64 or amd64, else
// amd64 (placement then keeps the image on amd64 workers).
func (r *run) remotePlatform(ctx context.Context) string {
	if a, ok := r.o.placer.(ArchPlacer); ok {
		if archs, err := a.WorkerArchs(ctx); err == nil && len(archs) == 1 && archs[0] == "arm64" {
			return "linux/arm64"
		}
	}
	return "linux/amd64"
}

func (r *run) remoteBuild(ctx context.Context) error {
	if r.o.remote == nil {
		return errors.New("GitHub Actions build executor is unavailable")
	}
	if err := r.to(ctx, core.DeployDispatching, "Dispatching the GitHub Actions build."); err != nil {
		return err
	}
	// Retain the service/environment lock while letting other services deploy.
	resume, release := r.o.parkRemote()
	defer release()
	platform := r.remotePlatform(ctx)
	b, err := r.o.remote.Ensure(ctx, r.os, r.dep, r.svc, r.env, platform)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := r.checkEnv(ctx); err != nil {
			return err
		}
		newer, err := r.os.Deployments(ctx, r.svc.ID, r.env.ID, 1)
		if err != nil {
			return err
		}
		if len(newer) != 0 && newer[0].ID != r.dep.ID && newer[0].CreatedAt.After(r.dep.CreatedAt) {
			_ = r.o.remote.Cancel(ctx, r.os, b.ID, core.RemoteSuperseded)
			return errors.New("remote build superseded by a newer deployment")
		}
		switch b.Status {
		case core.RemoteReady, core.RemoteConsumed:
			if b.Image() == "" {
				return errors.New("remote build returned no immutable image")
			}
			if err := resume(ctx); err != nil {
				return err
			}
			if err := r.to(ctx, core.DeployArtifactReady, "Verified image is ready for deployment."); err != nil {
				return err
			}
			if err := r.os.SetDeploymentImage(ctx, r.dep.ID, b.Image(), b.SourceSHA, r.dep.CommitMessage); err != nil {
				return err
			}
			if _, err := r.o.remote.Consume(ctx, r.os, b.ID); err != nil {
				return err
			}
			arch := strings.TrimPrefix(platform, "linux/")
			if err := r.os.SetDeploymentArch(ctx, r.dep.ID, arch); err != nil {
				return err
			}
			r.image, r.imageArch = b.Image(), arch
			r.dep.CommitSHA = b.SourceSHA
			return nil
		case core.RemoteFailed, core.RemoteCancelled, core.RemoteTimedOut, core.RemoteSuperseded:
			return fmt.Errorf("GitHub Actions build %s: %s", b.Status, b.Error)
		default:
			next := core.DeployWaitingRunner
			if b.Status == core.RemoteInProgress {
				next = core.DeployBuilding
			}
			if b.Status == core.RemoteDispatching {
				next = core.DeployDispatching
			}
			if next != r.status {
				if err := r.to(ctx, next, "GitHub Actions build: "+string(b.Status)); err != nil {
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		next, err := r.o.remote.Poll(ctx, r.os, b.ID)
		if err != nil {
			// Preserve the last durable intent through transient GitHub failures, but never
			// retry binding/permission errors or wait beyond the build's persisted deadline.
			if ctx.Err() == nil && !b.DeadlineAt.IsZero() && r.now().Before(b.DeadlineAt) && retryRemotePoll(err) {
				continue
			}
			return err
		}
		b = next
	}
}

func retryRemotePoll(err error) bool {
	if api, ok := errors.AsType[*github.APIError](err); ok {
		return api.Status == 429 || api.Status >= 500
	}
	var network net.Error
	return errors.As(err, &network)
}
