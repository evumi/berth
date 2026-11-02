package deploy

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Hooks let P2 packages take part in deployments without the orchestrator knowing them.
// Every field is optional.
type Hooks struct {
	Admission func(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment) error
	// ServiceResourcesDeleting must succeed before the service row can be removed.
	ServiceResourcesDeleting func(context.Context, store.OrgStore, *core.Service) ([]string, error)
	// Prepare runs before a deployment resolves its variables (databases.Manager provisions
	// credentials and link URLs for environments that do not have them yet). An error fails
	// the deployment.
	Prepare func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error
	// Finished is told when a deployment becomes live or failed (notifications). It runs in
	// its own goroutine; msg is already redacted.
	Finished func(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string)
	// ServiceDeleting runs during a delete, before the service's rows go (databases.Manager
	// removes the link variables a deleted database gave its linked services). It returns what
	// it removed ("<service>/<environment>/<key>", never values); an error is a warning only.
	ServiceDeleting func(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error)
}

func (r *run) finished(status core.DeployStatus, msg string) {
	f := r.o.hooks.Finished
	if f == nil || r.svc == nil || r.env == nil {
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
	return "berth-" + strings.ToLower(orgID) + "-" + strings.ToLower(serviceID) + "-" + strings.ToLower(envID) + "-" + name
}
