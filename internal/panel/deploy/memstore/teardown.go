package memstore

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Tombstones, the durable cleanup queue and the cascades of DeleteService / DeleteProject, as
// in sqlite (migration 0017 and the foreign keys of 0001+).

func (o *orgStore) MarkServiceDeleting(ctx context.Context, id string) error {
	defer o.lock()()
	sv, ok := o.s.services[id]
	if !ok || sv.OrgID != o.org {
		return notFound("service", id)
	}
	sv.Deleting = true
	return nil
}

func (o *orgStore) SetServicePaused(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	sv, ok := o.s.services[id]
	if !ok || sv.OrgID != o.org {
		return notFound("service", id)
	}
	sv.Paused, sv.PausedAt = !at.IsZero(), at
	if at.IsZero() {
		delete(o.s.staticExpiredAt, id)
	} else {
		sv.Sleeping, sv.SleepingAt = false, time.Time{}
	}
	return nil
}

func (o *orgStore) SetServiceSleeping(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	sv, ok := o.s.services[id]
	if !ok || sv.OrgID != o.org {
		return notFound("service", id)
	}
	sv.Sleeping, sv.SleepingAt = !at.IsZero(), at
	return nil
}

func (o *orgStore) UpdateServiceLastActive(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	sv, ok := o.s.services[id]
	if !ok || sv.OrgID != o.org {
		return notFound("service", id)
	}
	if at.After(sv.LastActiveAt) {
		sv.LastActiveAt = at
	}
	return nil
}

func (o *orgStore) MarkProjectDeleting(ctx context.Context, id string) error {
	defer o.lock()()
	p, ok := o.s.projects[id]
	if !ok || p.OrgID != o.org {
		return notFound("project", id)
	}
	p.Deleting = true
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && sv.ProjectID == id {
			sv.Deleting = true
		}
	}
	return nil
}

// cascadeServiceLocked drops everything that references the service (ON DELETE CASCADE in
// sqlite), plus its service-specific variables and its instances' metrics.
func (s *Store) cascadeServiceLocked(id string) {
	delete(s.staticExpiredAt, id)
	for key, b := range s.analytics.bindings {
		if b.ServiceID == id {
			delete(s.analytics.bindings, key)
		}
	}
	for project, d := range s.workerDrafts {
		if d.ServiceID == id {
			delete(s.workerDrafts, project)
		}
	}
	for key, d := range s.workerVersions {
		if d.ServiceID == id {
			delete(s.workerVersions, key)
		}
	}
	inst := map[string]bool{}
	for did, d := range s.deployments {
		if d.ServiceID != id {
			continue
		}
		delete(s.deployments, did)
		delete(s.events, did)
		delete(s.buildLogs, did)
		delete(s.scale.approvals, did)
	}
	s.scale.dropService(id)
	for iid, i := range s.instances {
		if i.ServiceID == id {
			inst[iid] = true
			delete(s.instances, iid)
		}
	}
	// G8: service_geo_routing has ON DELETE CASCADE on service_id in sqlite (0057_geo_routing.sql).
	delete(s.geoSettings, id)
	delete(s.edgeCache, id)
	for k, v := range s.variables {
		if v.ServiceID == id {
			delete(s.variables, k)
		}
	}
	for k, f := range s.serviceFiles {
		if f.ServiceID == id {
			delete(s.serviceFiles, k)
		}
	}
	for k, d := range s.domains {
		if d.ServiceID == id {
			delete(s.domains, k)
		}
	}
	kept := s.metrics[:0]
	for _, m := range s.metrics {
		if !inst[m.InstanceID] {
			kept = append(kept, m)
		}
	}
	s.metrics = kept
	if s.external != nil {
		delete(s.external, id)
	}
	for k, h := range s.holds {
		if h.ServiceID == id || inst[k] {
			delete(s.holds, k)
		}
	}
	s.migrations = slices.DeleteFunc(s.migrations, func(m core.ServiceMigration) bool { return m.ServiceID == id })
	for k, key := range s.dbKeys {
		if key.ServiceID == id {
			delete(s.dbKeys, k)
		}
	}
	for k := range s.volumeNodes {
		if svcOfPin(k) == id {
			delete(s.volumeNodes, k)
		}
	}
	for k := range s.dbMembers {
		if strings.HasPrefix(k, id+"|") {
			delete(s.dbMembers, k)
		}
	}
	if s.data != nil {
		for k := range s.data.links {
			if k[0] == id || k[1] == id {
				delete(s.data.links, k)
			}
		}
		delete(s.data.schedules, id)
		for k, b := range s.data.backups {
			if b.ServiceID == id {
				delete(s.data.backups, k)
			}
		}
	}
	delete(s.services, id)
}

// svcOfPin reads the service id out of an "org|service|env" volume pin key.
func svcOfPin(k string) string {
	first, rest := -1, -1
	for i := 0; i < len(k); i++ {
		if k[i] == '|' {
			if first < 0 {
				first = i
			} else {
				rest = i
				break
			}
		}
	}
	if first < 0 || rest < 0 {
		return ""
	}
	return k[first+1 : rest]
}

// ---------- system ----------

func (y *system) PutRemoval(ctx context.Context, r *core.Removal) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removals == nil {
		s.removals = map[string]core.Removal{}
	}
	c := *r
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now()
	}
	if old, ok := s.removals[c.ID]; ok {
		c.CreatedAt = old.CreatedAt
	}
	s.removals[c.ID] = c
	return nil
}

func (y *system) DeleteRemoval(ctx context.Context, id string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.removals, id)
	return nil
}

func (y *system) Removals(ctx context.Context, nodeID string) ([]core.Removal, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Removal
	for _, r := range s.removals {
		if nodeID == "" || r.NodeID == nodeID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (y *system) DeletingServices(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][2]string
	for _, sv := range s.services {
		if sv.Deleting {
			out = append(out, [2]string{sv.OrgID, sv.ID})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1] < out[j][1] })
	return out, nil
}

func (y *system) PausedServices(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][2]string
	for _, sv := range s.services {
		if sv.Paused && !sv.Deleting {
			out = append(out, [2]string{sv.OrgID, sv.ID})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1] < out[j][1] })
	return out, nil
}

func (y *system) DeletingProjects(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][2]string
	for _, p := range s.projects {
		if p.Deleting {
			out = append(out, [2]string{p.OrgID, p.ID})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1] < out[j][1] })
	return out, nil
}
