package memstore

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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

func (o *orgStore) DataNodeIDs(ctx context.Context) ([]string, error) {
	defer o.lock()()
	nodes := map[string]bool{}
	add := func(serviceID, envID, nodeID string) {
		svc, env := o.s.services[serviceID], o.s.envs[envID]
		if nodeID != "" && svc != nil && svc.OrgID == o.org && !svc.Deleting &&
			env != nil && env.OrgID == o.org && !env.Status.RemovesData() {
			nodes[nodeID] = true
		}
	}
	for key, nodeID := range o.s.volumeNodes {
		if scope, ok := strings.CutPrefix(key, o.org+"|"); ok {
			serviceID, envID, _ := strings.Cut(scope, "|")
			add(serviceID, envID, nodeID)
		}
	}
	for _, members := range o.s.dbMembers {
		for _, m := range members {
			if m.OrgID == o.org {
				add(m.ServiceID, m.EnvironmentID, m.NodeID)
			}
		}
	}
	return slices.Sorted(maps.Keys(nodes)), nil
}

func (o *orgStore) VolumeGeneration(ctx context.Context, serviceID, envID string) (int, error) {
	defer o.lock()()
	return o.s.volumeGens[o.org+"|"+serviceID+"|"+envID], nil
}

func (o *orgStore) SetVolumeGeneration(ctx context.Context, serviceID, envID string, gen int) error {
	defer o.lock()()
	if gen < 0 {
		return fmt.Errorf("volume generation: %w", core.ErrInvalid)
	}
	svc, ok := o.s.services[serviceID]
	env, ok2 := o.s.envs[envID]
	if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org || env.ProjectID != svc.ProjectID {
		return notFound("service", serviceID)
	}
	if o.s.volumeGens == nil {
		o.s.volumeGens = map[string]int{}
	}
	if o.s.volumeMaxGens == nil {
		o.s.volumeMaxGens = map[string]int{}
	}
	k := o.org + "|" + serviceID + "|" + envID
	o.s.volumeGens[k] = gen
	if gen > o.s.volumeMaxGens[k] {
		o.s.volumeMaxGens[k] = gen
	}
	return nil
}

func (o *orgStore) AllocateVolumeGeneration(ctx context.Context, serviceID, envID string) (int, int, error) {
	defer o.lock()()
	svc, ok := o.s.services[serviceID]
	env, ok2 := o.s.envs[envID]
	if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org || env.ProjectID != svc.ProjectID {
		return 0, 0, notFound("service", serviceID)
	}
	if o.s.volumeGens == nil {
		o.s.volumeGens = map[string]int{}
	}
	if o.s.volumeMaxGens == nil {
		o.s.volumeMaxGens = map[string]int{}
	}
	k := o.org + "|" + serviceID + "|" + envID
	cur := o.s.volumeGens[k]
	hi := o.s.volumeMaxGens[k]
	if cur > hi {
		hi = cur
	}
	next := hi + 1
	o.s.volumeMaxGens[k] = next
	return cur, next, nil
}

func (o *orgStore) DBMembers(ctx context.Context, serviceID, envID string) ([]core.DBMember, error) {
	defer o.lock()()
	svc, ok := o.s.services[serviceID]
	if !ok || svc.OrgID != o.org {
		return nil, nil
	}
	return slices.Clone(o.s.dbMembers[serviceID+"|"+envID]), nil
}

func (o *orgStore) ProjectDBMembers(ctx context.Context, projectID string) ([]core.DBMember, error) {
	defer o.lock()()
	var out []core.DBMember
	for _, ms := range o.s.dbMembers {
		for _, m := range ms {
			if m.OrgID == o.org && o.inProject(m.ServiceID, projectID) {
				out = append(out, m)
			}
		}
	}
	slices.SortFunc(out, func(a, b core.DBMember) int {
		return cmp.Or(cmp.Compare(a.ServiceID, b.ServiceID), cmp.Compare(a.EnvironmentID, b.EnvironmentID), a.Ordinal-b.Ordinal)
	})
	return out, nil
}

func (o *orgStore) PutDBMember(ctx context.Context, m *core.DBMember) error {
	defer o.lock()()
	svc, ok := o.s.services[m.ServiceID]
	env, ok2 := o.s.envs[m.EnvironmentID]
	if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org {
		return notFound("service", m.ServiceID)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	m.OrgID = o.org
	k := m.ServiceID + "|" + m.EnvironmentID
	ms := o.s.dbMembers[k]
	if m.Role == core.DBPrimary {
		for _, x := range ms {
			if x.Role == core.DBPrimary && x.Ordinal != m.Ordinal {
				return fmt.Errorf("database member %d is already the primary: %w", x.Ordinal, core.ErrConflict)
			}
		}
	}
	if o.s.dbMembers == nil {
		o.s.dbMembers = map[string][]core.DBMember{}
	}
	i := slices.IndexFunc(ms, func(x core.DBMember) bool { return x.Ordinal == m.Ordinal })
	if i >= 0 {
		ms[i].NodeID, ms[i].Role, ms[i].PromotionPending = m.NodeID, m.Role, m.PromotionPending
	} else {
		ms = append(ms, *m)
		slices.SortFunc(ms, func(a, b core.DBMember) int { return a.Ordinal - b.Ordinal })
	}
	o.s.dbMembers[k] = ms
	return nil
}

func (o *orgStore) SetDBPrimary(ctx context.Context, serviceID, envID string, ordinal int) error {
	defer o.lock()()
	svc, ok := o.s.services[serviceID]
	if !ok || svc.OrgID != o.org {
		return notFound("service", serviceID)
	}
	ms := o.s.dbMembers[serviceID+"|"+envID]
	if !slices.ContainsFunc(ms, func(x core.DBMember) bool { return x.Ordinal == ordinal }) {
		return notFound("database member", fmt.Sprint(ordinal))
	}
	for i := range ms {
		switch {
		case ms[i].Ordinal == ordinal:
			ms[i].Role = core.DBPrimary
			ms[i].PromotionPending = false
		case ms[i].Role == core.DBPrimary:
			ms[i].Role = core.DBReplica
		}
	}
	return nil
}

func (o *orgStore) DeleteDBMember(ctx context.Context, serviceID, envID string, ordinal int) error {
	defer o.lock()()
	svc, ok := o.s.services[serviceID]
	if !ok || svc.OrgID != o.org {
		return nil
	}
	k := serviceID + "|" + envID
	o.s.dbMembers[k] = slices.DeleteFunc(o.s.dbMembers[k], func(x core.DBMember) bool { return x.Ordinal == ordinal })
	return nil
}
