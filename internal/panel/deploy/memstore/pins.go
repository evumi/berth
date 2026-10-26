package memstore

import (
	"context"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/core"
)

func (y *system) SetNodeWarning(ctx context.Context, id, warning string, on bool) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	has := slices.Contains(n.Warnings, warning)
	switch {
	case on == has:
	case on:
		n.Warnings = append(slices.Clone(n.Warnings), warning)
	default:
		n.Warnings = slices.DeleteFunc(slices.Clone(n.Warnings), func(w string) bool { return w == warning })
	}
	return nil
}

func (o *orgStore) UpdateEnvironmentIf(ctx context.Context, e *core.Environment, status core.EnvStatus, head string) error {
	defer o.lock()()
	x, ok := o.s.envs[e.ID]
	if !ok || x.OrgID != o.org {
		return notFound("environment", e.ID)
	}
	if x.Status != status || x.HeadSHA != head {
		return fmt.Errorf("environment %s changed meanwhile: %w", e.ID, core.ErrConflict)
	}
	e2 := cp(e)
	e2.OrgID = o.org
	o.s.envs[e.ID] = e2
	return nil
}

func (o *orgStore) VolumeNode(ctx context.Context, serviceID, envID string) (string, error) {
	defer o.lock()()
	return o.s.volumeNodes[o.org+"|"+serviceID+"|"+envID], nil
}

func (o *orgStore) SetVolumeNode(ctx context.Context, serviceID, envID, nodeID string) error {
	defer o.lock()()
	if nodeID == "" {
		delete(o.s.volumeNodes, o.org+"|"+serviceID+"|"+envID)
		return nil
	}
	svc, ok := o.s.services[serviceID]
	env, ok2 := o.s.envs[envID]
	if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org {
		return notFound("service", serviceID)
	}
	if o.s.volumeNodes == nil {
		o.s.volumeNodes = map[string]string{}
	}
	o.s.volumeNodes[o.org+"|"+serviceID+"|"+envID] = nodeID
	return nil
}
