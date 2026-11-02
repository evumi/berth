package memstore

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/core"
)

func (o *orgStore) CreateScriptVersion(ctx context.Context, v *core.ScriptVersion) error {
	if (v.Kind == "notification") != (v.ProjectID == "") {
		return core.ErrInvalid
	}
	if err := v.Validate(); err != nil {
		return err
	}
	if err := o.scriptScope(ctx, v.ProjectID); err != nil {
		return err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.scriptVersions == nil {
		o.s.scriptVersions = map[string]core.ScriptVersion{}
	}
	if _, ok := o.s.scriptVersions[o.org+":"+v.ID]; ok {
		return core.ErrConflict
	}
	n := 0
	for key, p := range o.s.scriptVersions {
		if strings.HasPrefix(key, o.org+":") && p.ProjectID == v.ProjectID {
			n++
		}
	}
	if n >= 100 {
		return core.ErrConflict
	}
	o.s.scriptVersions[o.org+":"+v.ID] = *v
	return nil
}
func (o *orgStore) ScriptVersion(ctx context.Context, id string) (*core.ScriptVersion, error) {
	o.s.mu.Lock()
	v, ok := o.s.scriptVersions[o.org+":"+id]
	o.s.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	if err := o.scriptScope(ctx, v.ProjectID); err != nil {
		return nil, err
	}
	return &v, nil
}
func (o *orgStore) ScriptVersions(ctx context.Context, p string) ([]core.ScriptVersion, error) {
	if err := o.scriptScope(ctx, p); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := []core.ScriptVersion{}
	for key, v := range o.s.scriptVersions {
		if strings.HasPrefix(key, o.org+":") && v.ProjectID == p {
			out = append(out, v)
		}
	}
	return out, nil
}
func (o *orgStore) ScriptBindings(ctx context.Context, p string) ([]core.ScriptBinding, error) {
	if err := o.scriptScope(ctx, p); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := []core.ScriptBinding{}
	for key, v := range o.s.scriptBindings {
		if strings.HasPrefix(key, o.org+":") && v.ProjectID == p {
			out = append(out, v)
		}
	}
	return out, nil
}
func (o *orgStore) PutScriptBinding(ctx context.Context, v core.ScriptBinding) error {
	if (v.Kind == "notification") != (v.ProjectID == "") {
		return core.ErrInvalid
	}
	if err := o.scriptScope(ctx, v.ProjectID); err != nil {
		return err
	}
	switch v.Kind {
	case "request", "webhook", "deploy", "notification":
	default:
		return core.ErrInvalid
	}
	if v.VersionID != "" {
		p, err := o.ScriptVersion(ctx, v.VersionID)
		if err != nil {
			return err
		}
		if p.ProjectID != v.ProjectID || p.Kind != v.Kind {
			return core.ErrNotFound
		}
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.scriptBindings == nil {
		o.s.scriptBindings = map[string]core.ScriptBinding{}
	}
	key := o.org + ":" + v.ProjectID + ":" + v.Kind
	old := o.s.scriptBindings[key]
	if old.Revision != v.Revision {
		return core.ErrConflict
	}
	v.Revision++
	o.s.scriptBindings[key] = v
	return nil
}
func (o *orgStore) ScriptDecision(ctx context.Context, id string) (*core.ScriptDecision, error) {
	if _, err := o.Deployment(ctx, id); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	v, ok := o.s.scriptDecisions[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	return &v, nil
}
func (o *orgStore) PutScriptDecision(ctx context.Context, v core.ScriptDecision) error {
	d, err := o.Deployment(ctx, v.DeploymentID)
	if err != nil {
		return err
	}
	if v.VersionID != "" {
		ver, err := o.ScriptVersion(ctx, v.VersionID)
		if err != nil {
			return err
		}
		s, err := o.Service(ctx, d.ServiceID)
		if err != nil {
			return err
		}
		if ver.ProjectID != s.ProjectID || ver.Kind != "deploy" {
			return core.ErrNotFound
		}
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.scriptDecisions == nil {
		o.s.scriptDecisions = map[string]core.ScriptDecision{}
	}
	if _, ok := o.s.scriptDecisions[v.DeploymentID]; ok {
		return core.ErrConflict
	}
	o.s.scriptDecisions[v.DeploymentID] = v
	return nil
}

func (o *orgStore) scriptScope(ctx context.Context, p string) error {
	if p == "" {
		_, err := o.Get(ctx)
		return err
	}
	_, err := o.Project(ctx, p)
	return err
}
