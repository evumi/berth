// Package capabilityscope maps deployment environments to durable project resource hosts.
package capabilityscope

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Preview returns the project's stable preview resource host. It is never a PR and must
// not be archived, slept, or deleted by deployment-environment lifecycle operations.
func Preview(ctx context.Context, os store.OrgStore, project string) (*core.Environment, error) {
	p, err := os.Project(ctx, project)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, core.ErrNotFound
	}
	id := "env_resources_" + project
	e, err := os.Environment(ctx, id)
	if err == nil {
		if e.ProjectID != project || !e.CapabilityScope {
			return nil, core.ErrConflict
		}
		return e, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	e = &core.Environment{ID: id, ProjectID: project, Kind: core.EnvPreview, Name: id, Status: core.EnvActive, CapabilityScope: true, CreatedAt: time.Now().UTC()}
	if err = os.CreateEnvironment(ctx, e); err != nil {
		// Concurrent first requests converge on the same durable identity.
		current, readErr := os.Environment(ctx, id)
		if readErr == nil && current.ProjectID == project && current.CapabilityScope {
			return current, nil
		}
		return nil, err
	}
	return e, nil
}

// Resolve first authorizes the requested deployment environment, then selects its resource
// scope. The literal production/preview selectors also work before a PR has ever existed.
func Resolve(ctx context.Context, os store.OrgStore, project, envID string) (*core.Environment, error) {
	p, err := os.Project(ctx, project)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, core.ErrNotFound
	}
	if envID == "preview" {
		return Preview(ctx, os, project)
	}
	if envID == "" || envID == "production" {
		es, err := os.Environments(ctx, project)
		if err != nil {
			return nil, err
		}
		for i := range es {
			if es[i].Kind == core.EnvProduction {
				return &es[i], nil
			}
		}
		return nil, core.ErrNotFound
	}
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if e.ProjectID != project || e.Status.RemovesData() {
		return nil, core.ErrNotFound
	}
	if e.Kind == core.EnvProduction {
		return e, nil
	}
	return Preview(ctx, os, project)
}
