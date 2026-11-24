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
	enabled map[string]map[string]bool                     // project -> capability
	valkeys map[string]*store.ProjectValkey                // project
	users   map[string]*store.ValkeyUser                   // environment
	cells   map[string]map[string]*store.ProjectValkeyCell // project -> region
}

func (t *capTables) init() {
	if t.enabled == nil {
		t.enabled, t.valkeys, t.users = map[string]map[string]bool{}, map[string]*store.ProjectValkey{}, map[string]*store.ValkeyUser{}
	}
	if t.cells == nil {
		t.cells = map[string]map[string]*store.ProjectValkeyCell{}
	}
}

func (t *capTables) dropProject(id string) {
	t.init()
	delete(t.enabled, id)
	delete(t.valkeys, id)
	delete(t.cells, id)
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

// cpValkey copies a row with its own region list, read as [] while single (as sqlite returns it).
func cpValkey(v *store.ProjectValkey) *store.ProjectValkey {
	c := *v
	c.Regions = append([]string{}, v.Regions...)
	return &c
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
		return cpValkey(v), nil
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
	if v.Mode == "" {
		v.Mode = core.ValkeySingle
	}
	if !v.Mode.Valid() {
		return core.ErrInvalid
	}
	v.OrgID, v.UpdatedAt = o.org, v.CreatedAt
	o.s.caps.valkeys[v.ProjectID] = cpValkey(v)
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
	delete(o.s.caps.cells, projectID)
	for k, u := range o.s.caps.users {
		if u.ProjectID == projectID && u.OrgID == o.org {
			delete(o.s.caps.users, k)
		}
	}
	return nil
}

func (o *orgStore) SetProjectValkeyMode(ctx context.Context, projectID string, mode core.ValkeyMode, homeRegion string, regions []string, at time.Time) error {
	defer o.lock()()
	if !mode.Valid() {
		return core.ErrInvalid
	}
	o.s.caps.init()
	v, ok := o.s.caps.valkeys[projectID]
	if !ok || v.OrgID != o.org {
		return notFound("project valkey", projectID)
	}
	v.Mode, v.UpdatedAt, v.Regions = mode, at, slices.Clone(regions)
	if homeRegion != "" {
		v.HomeRegion = homeRegion
	}
	return nil
}

func (o *orgStore) ProjectValkeyCells(ctx context.Context, projectID string) ([]store.ProjectValkeyCell, error) {
	defer o.lock()()
	if _, err := o.capProject(projectID); err != nil {
		return nil, err
	}
	o.s.caps.init()
	out := []store.ProjectValkeyCell{}
	for _, c := range o.s.caps.cells[projectID] {
		if c.OrgID == o.org {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Region < out[j].Region })
	return out, nil
}

func (o *orgStore) ProjectValkeyCell(ctx context.Context, projectID, region string) (*store.ProjectValkeyCell, error) {
	defer o.lock()()
	o.s.caps.init()
	if c, ok := o.s.caps.cells[projectID][region]; ok && c.OrgID == o.org {
		return cp(c), nil
	}
	return nil, notFound("project valkey cell", projectID+"/"+region)
}

func (o *orgStore) UpsertProjectValkeyCell(ctx context.Context, c *store.ProjectValkeyCell) error {
	defer o.lock()()
	if c.Region == "" || !core.ValidRegion(c.Region) || c.ServiceID == "" || c.MemoryLimitMB <= 0 {
		return core.ErrInvalid
	}
	o.s.caps.init()
	if v, ok := o.s.caps.valkeys[c.ProjectID]; !ok || v.OrgID != o.org {
		return notFound("project valkey", c.ProjectID)
	}
	at := c.CreatedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if c.Status == "" {
		c.Status = store.ValkeyProvisioning
	}
	c.OrgID, c.CreatedAt, c.UpdatedAt = o.org, at, at
	if o.s.caps.cells[c.ProjectID] == nil {
		o.s.caps.cells[c.ProjectID] = map[string]*store.ProjectValkeyCell{}
	}
	if cur, ok := o.s.caps.cells[c.ProjectID][c.Region]; ok {
		c.CreatedAt = cur.CreatedAt
		c.UsedBytes = 0
	}
	o.s.caps.cells[c.ProjectID][c.Region] = cp(c)
	return nil
}

func (o *orgStore) SetProjectValkeyCellStatus(ctx context.Context, projectID, region, serviceID string, from []string, status, errMsg string, at time.Time) error {
	defer o.lock()()
	o.s.caps.init()
	c, ok := o.s.caps.cells[projectID][region]
	if !ok || c.OrgID != o.org || c.ServiceID != serviceID {
		return notFound("project valkey cell", projectID+"/"+region)
	}
	if len(from) > 0 && !slices.Contains(from, c.Status) {
		return core.ErrConflict
	}
	c.Status, c.Error, c.UpdatedAt = status, errMsg, at
	return nil
}

func (o *orgStore) SetProjectValkeyCellUsage(ctx context.Context, projectID, region string, usedBytes int64, at time.Time) error {
	defer o.lock()()
	o.s.caps.init()
	c, ok := o.s.caps.cells[projectID][region]
	if !ok || c.OrgID != o.org {
		return notFound("project valkey cell", projectID+"/"+region)
	}
	c.UsedBytes, c.UpdatedAt = usedBytes, at
	return nil
}

func (o *orgStore) DeleteProjectValkeyCell(ctx context.Context, projectID, region string) error {
	defer o.lock()()
	o.s.caps.init()
	c, ok := o.s.caps.cells[projectID][region]
	if !ok || c.OrgID != o.org {
		return notFound("project valkey cell", projectID+"/"+region)
	}
	delete(o.s.caps.cells[projectID], region)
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
		out = append(out, *cpValkey(v))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrgID+out[i].ProjectID < out[j].OrgID+out[j].ProjectID })
	return out, nil
}
