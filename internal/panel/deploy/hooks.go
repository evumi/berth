package deploy

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Hooks let P2 packages take part in deployments without the orchestrator knowing them.
// Every field is optional.
type Hooks struct {
	Admission func(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment) error
	// Release applies the project's release policy (releasepolicy.Gate) before Admission. An
	// error fails the deployment (a freeze); a non-empty hold leaves it queued and held until
	// enough approvers accepted it, with hold as the timeline message.
	Release func(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment) (hold string, err error)
	// ServiceResourcesDeleting must succeed before the service row can be removed.
	ServiceResourcesDeleting func(context.Context, store.OrgStore, *core.Service) ([]string, error)
	// Held is told, in its own goroutine, when Release held a deployment for approval
	// (notifications). msg is the hold message.
	Held func(orgID string, d core.Deployment, svc core.Service, env core.Environment, msg string)
	// Prepare runs before a deployment resolves its variables (databases.Manager provisions
	// credentials and link URLs for environments that do not have them yet). An error fails
	// the deployment.
	Prepare func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error
	// Finished is told when a deployment becomes live or failed (notifications). It runs in
	// its own goroutine; msg is already redacted.
	Finished func(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string)
	// Progress is told, in its own goroutine, when a run starts working (its first building
	// or starting status) and when it ends without Finished: cancelled, or failed by restart
	// recovery. Notifications use it to settle Telegram cards that are edited in place. A
	// resumed run may report its start again.
	Progress func(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus)
	// ServiceDeleting runs during a delete, before the service's rows go (databases.Manager
	// removes the link variables a deleted database gave its linked services). It returns what
	// it removed ("<service>/<environment>/<key>", never values); an error is a warning only.
	ServiceDeleting func(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error)
	// ServicesDeleted runs after one or more services (or an entire project when projectID != "")
	// have been deleted from the control-plane store so separated hot/warm/OTel/cold telemetry
	// stores purge all remaining records cleanly.
	ServicesDeleted func(ctx context.Context, orgID string, serviceIDs []string, projectID string)
	// DatabaseBackendsChanged is told, in its own goroutine, when a database's proxies stop
	// being its entry point outside a finished deployment (forwarder mode drained them), so the
	// database gateways and the KV proxy are re-pushed before the proxies stop (databases.Manager
	// and capabilities.Manager BackendsChanged). nil: the periodic config resync picks it up.
	DatabaseBackendsChanged func(orgID string, svc core.Service, env core.Environment)
	// OTelActive returns the container OTel spec and default OTEL_* environment variables when
	// OpenTelemetry is active for (svc, env). Returning (nil, nil, nil) skips OTel injection.
	OTelActive func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*agentpb.OtelContainerSpec, map[string]string, error)
}

// backendsChanged tells DatabaseBackendsChanged about svc in envID.
func (o *Orchestrator) backendsChanged(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) {
	f := o.hooks.DatabaseBackendsChanged
	if f == nil {
		return
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return
	}
	go f(svc.OrgID, *svc, *env)
}

// repushGrace is the least time proxies stay up after their consumers were told to move: the
// gateways' re-push is asynchronous, so a drain period of zero must not stop the proxies before
// it lands.
const repushGrace = 5 * time.Second

// backendsChangedWait is backendsChanged before proxies stop: it waits (within a bound) for the
// hook to have pushed what it pushes synchronously, then for repushGrace or the drain period,
// whichever is longer.
func (o *Orchestrator) backendsChangedWait(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, drain time.Duration) {
	if f := o.hooks.DatabaseBackendsChanged; f != nil {
		if env, err := os.Environment(ctx, envID); err == nil {
			done := make(chan struct{})
			go func() { defer close(done); f(svc.OrgID, *svc, *env) }()
			select {
			case <-done:
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
			}
		}
	}
	_ = o.cfg.Sleep(ctx, max(drain, repushGrace))
}

// recovered tells Progress that restart recovery failed d (Finished is not used: its other
// consumers react to real rollouts, and recovery already restored the routing).
func (o *Orchestrator) recovered(ctx context.Context, os store.OrgStore, d *core.Deployment, svc *core.Service) {
	f := o.hooks.Progress
	if f == nil || svc == nil || d.Trigger == core.TriggerScale {
		return
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return
	}
	dd := *d
	dd.Status = core.DeployFailed
	go f(d.OrgID, dd, *svc, *env, core.DeployFailed)
}

func (r *run) progress(status core.DeployStatus) {
	f := r.o.hooks.Progress
	// A scale changes no version: no card is posted for it, so none is settled either.
	if f == nil || r.svc == nil || r.env == nil || r.dep.Trigger == core.TriggerScale {
		return
	}
	d, svc, env := *r.dep, *r.svc, *r.env
	d.Status = status
	go f(r.dep.OrgID, d, svc, env, status)
}

func (r *run) finished(status core.DeployStatus, msg string) {
	f := r.o.hooks.Finished
	// A scale changes no version: nothing follows it (notifications, cron jobs, capabilities).
	if f == nil || r.svc == nil || r.env == nil || r.dep.Trigger == core.TriggerScale {
		return
	}
	d, svc, env := *r.dep, *r.svc, *r.env
	d.Status = status
	go f(r.dep.OrgID, d, svc, env, status, msg)
}

// dockerVolumeName derives a Docker volume name from server-side ids. Ids are lowercase
// base32 with a prefix, so the result matches Docker's name rules; the user part was validated
// as a volume label (^[a-z0-9][a-z0-9_.-]{0,62}$).
func dockerVolumeName(orgID, serviceID, envID, name string) string {
	return DockerVolumeName(orgID, serviceID, envID, name)
}

// DockerVolumeName is the Docker volume deployments mount for a service volume (the API's
// database storage view measures it).
func DockerVolumeName(orgID, serviceID, envID, name string) string {
	return "berth-" + strings.ToLower(orgID) + "-" + strings.ToLower(serviceID) + "-" + strings.ToLower(envID) + "-" + name
}

// DockerVolumeNameGen returns the Docker volume name for a given Blue-Green volume generation.
// Generation 0 preserves the legacy name without a suffix; generation N >= 1 appends "-g<N>".
func DockerVolumeNameGen(orgID, serviceID, envID, name string, gen int) string {
	base := DockerVolumeName(orgID, serviceID, envID, name)
	if gen <= 0 {
		return base
	}
	return base + "-g" + strconv.Itoa(gen)
}
