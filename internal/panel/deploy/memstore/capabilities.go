package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type capTables struct {
	enabled map[string]map[string]bool      // project -> capability
	valkeys map[string]*store.ProjectValkey // project
	users   map[string]*store.ValkeyUser    // environment
}

func (t *capTables) init() {
	if t.enabled == nil {
		t.enabled, t.valkeys, t.users = map[string]map[string]bool{}, map[string]*store.ProjectValkey{}, map[string]*store.ValkeyUser{}
	}
}

func (t *capTables) dropProject(id string) {
	t.init()
	delete(t.enabled, id)
	delete(t.valkeys, id)
	for k, u := range t.users {
		if u.ProjectID == id {
			delete(t.users, k)
		}
	}
}

func (o *orgStore) capProject(id string) (*core.Project, error) {
	if p, ok := o.s.projects[id]; ok && p.OrgID == o.org {
		return p, nil
	}
	return nil, notFound("project", id)
}

func (o *orgStore) ProjectCapabilities(ctx context.Context, projectID string) ([]string, error) {
	defer o.lock()()
	if _, err := o.capProject(projectID); err != nil {
		return nil, err
	}
	o.s.caps.init()
	out := []string{}
	for n := range o.s.caps.enabled[projectID] {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func (o *orgStore) SetProjectCapability(ctx context.Context, projectID, name string, enabled bool, by string, at time.Time) error {
	defer o.lock()()
	if !slices.Contains(core.Capabilities, name) {
		return fmt.Errorf("capability %q: %w", name, core.ErrInvalid)
	}
	p, err := o.capProject(projectID)
	if err != nil {
		return err
	}
	o.s.caps.init()
	if !enabled {
		delete(o.s.caps.enabled[projectID], name)
		return nil
	}
	if p.Deleting {
		return notFound("project", projectID)
	}
	if o.s.caps.enabled[projectID] == nil {
		o.s.caps.enabled[projectID] = map[string]bool{}
	}
	o.s.caps.enabled[projectID][name] = true
	return nil
}

func (o *orgStore) ProjectValkey(ctx context.Context, projectID string) (*store.ProjectValkey, error) {
	defer o.lock()()
	o.s.caps.init()
	if v, ok := o.s.caps.valkeys[projectID]; ok && v.OrgID == o.org {
		return cp(v), nil
	}
	return nil, notFound("project valkey", projectID)
}

func (o *orgStore) CreateProjectValkey(ctx context.Context, v *store.ProjectValkey) error {
	defer o.lock()()
	if v.ServiceID == "" || v.MemoryLimitMB <= 0 {
		return core.ErrInvalid
	}
	p, err := o.capProject(v.ProjectID)
	if err != nil {
		return err
	}
	if p.Deleting {
		return notFound("project", v.ProjectID)
	}
	o.s.caps.init()
	if _, ok := o.s.caps.valkeys[v.ProjectID]; ok {
		return core.ErrConflict
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = time.Now().UTC()
	}
	if v.Status == "" {
		v.Status = store.ValkeyProvisioning
	}
	v.OrgID, v.UpdatedAt = o.org, v.CreatedAt
	o.s.caps.valkeys[v.ProjectID] = cp(v)
	return nil
}

func (o *orgStore) SetProjectValkeyStatus(ctx context.Context, projectID, serviceID string, from []string, status, errMsg string, at time.Time) error {
	defer o.lock()()
	o.s.caps.init()
	v, ok := o.s.caps.valkeys[projectID]
	if !ok || v.OrgID != o.org || v.ServiceID != serviceID {
		return notFound("project valkey", projectID)
	}
	if len(from) > 0 && !slices.Contains(from, v.Status) {
		return core.ErrConflict
	}
	v.Status, v.Error, v.UpdatedAt = status, errMsg, at
	return nil
}

func (o *orgStore) SetProjectValkeyUsage(ctx context.Context, projectID string, usedBytes int64, at time.Time) error {
	defer o.lock()()
	o.s.caps.init()
	v, ok := o.s.caps.valkeys[projectID]
	if !ok || v.OrgID != o.org {
		return notFound("project valkey", projectID)
	}
	v.UsedBytes, v.UpdatedAt = usedBytes, at
	return nil
}

func (o *orgStore) DeleteProjectValkey(ctx context.Context, projectID string) error {
	defer o.lock()()
	o.s.caps.init()
	v, ok := o.s.caps.valkeys[projectID]
	if !ok || v.OrgID != o.org {
		return notFound("project valkey", projectID)
	}
	delete(o.s.caps.valkeys, projectID)
	for k, u := range o.s.caps.users {
		if u.ProjectID == projectID && u.OrgID == o.org {
			delete(o.s.caps.users, k)
		}
	}
	return nil
}

func (o *orgStore) ValkeyUser(ctx context.Context, envID string) (*store.ValkeyUser, error) {
	defer o.lock()()
	o.s.caps.init()
	if u, ok := o.s.caps.users[envID]; ok && u.OrgID == o.org {
		return cp(u), nil
	}
	return nil, notFound("valkey user", envID)
}

func (o *orgStore) ValkeyUsers(ctx context.Context, projectID string) ([]store.ValkeyUser, error) {
	defer o.lock()()
	o.s.caps.init()
	var out []store.ValkeyUser
	for _, u := range o.s.caps.users {
		if u.OrgID == o.org && u.ProjectID == projectID {
			out = append(out, *u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EnvironmentID < out[j].EnvironmentID })
	return out, nil
}

func (o *orgStore) CreateValkeyUser(ctx context.Context, u *store.ValkeyUser) (*store.ValkeyUser, error) {
	defer o.lock()()
	if u.Username == "" || len(u.Cipher) == 0 {
		return nil, core.ErrInvalid
	}
	e, ok := o.s.envs[u.EnvironmentID]
	if !ok || e.OrgID != o.org {
		return nil, notFound("environment", u.EnvironmentID)
	}
	o.s.caps.init()
	if v, ok := o.s.caps.valkeys[e.ProjectID]; !ok || v.OrgID != o.org {
		return nil, notFound("project valkey", e.ProjectID)
	}
	if cur, ok := o.s.caps.users[e.ID]; ok {
		return cp(cur), nil
	}
	n := cp(u)
	n.OrgID, n.ProjectID = o.org, e.ProjectID
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	o.s.caps.users[e.ID] = n
	return cp(n), nil
}

func (o *orgStore) DeleteValkeyUser(ctx context.Context, envID string) error {
	defer o.lock()()
	o.s.caps.init()
	if u, ok := o.s.caps.users[envID]; ok && u.OrgID == o.org {
		delete(o.s.caps.users, envID)
		return nil
	}
	return notFound("valkey user", envID)
}

func (y *system) ProjectValkeys(ctx context.Context) ([]store.ProjectValkey, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caps.init()
	var out []store.ProjectValkey
	for _, v := range s.caps.valkeys {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrgID+out[i].ProjectID < out[j].OrgID+out[j].ProjectID })
	return out, nil
}
