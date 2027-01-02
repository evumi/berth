package memstore

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (o *orgStore) WAFSettings(ctx context.Context, id string) (*core.WAFSettings, error) {
	if _, err := o.Project(ctx, id); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	v, ok := o.s.wafSettings[id]
	if !ok {
		v = core.DefaultWAFSettings()
	}
	b, _ := json.Marshal(v)
	var c core.WAFSettings
	_ = json.Unmarshal(b, &c)
	if c.Rules == nil {
		c.Rules = []core.WAFRule{}
	}
	if c.NextRuleCode == 0 {
		c.NextRuleCode = core.WAFRuleCodeMin
	}
	return &c, nil
}
func (o *orgStore) UpdateWAFSettings(ctx context.Context, id string, fn func(*core.WAFSettings) error) (*core.WAFSettings, error) {
	// One writer at a time, like the SQL stores' transaction.
	o.s.wafUpdate.Lock()
	defer o.s.wafUpdate.Unlock()
	cur, err := o.WAFSettings(ctx, id)
	if err != nil {
		return nil, err
	}
	if err = fn(cur); err != nil {
		return nil, err
	}
	if err = o.PutWAFSettings(ctx, id, *cur); err != nil {
		return nil, err
	}
	return cur, nil
}
func (o *orgStore) PutWAFSettings(ctx context.Context, id string, v core.WAFSettings) error {
	if _, err := o.Project(ctx, id); err != nil {
		return err
	}
	if err := v.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(v)
	var c core.WAFSettings
	_ = json.Unmarshal(b, &c)
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.wafSettings == nil {
		o.s.wafSettings = map[string]core.WAFSettings{}
	}
	o.s.wafSettings[id] = c
	return nil
}
func (o *orgStore) AddWAFEvents(ctx context.Context, es []core.WAFEvent) error {
	for _, e := range es {
		if e.OrgID != o.org {
			return core.ErrNotFound
		}
		svc, err := o.Service(ctx, e.ServiceID)
		if err != nil {
			return err
		}
		env, err := o.Environment(ctx, e.EnvironmentID)
		if err != nil {
			return err
		}
		if svc.ProjectID != e.ProjectID || env.ProjectID != e.ProjectID {
			return core.ErrNotFound
		}
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	o.s.wafEvents = append(o.s.wafEvents, es...)
	return nil
}
func (o *orgStore) WAFEvents(ctx context.Context, f core.WAFEventFilter) ([]core.WAFEvent, error) {
	if _, err := o.Project(ctx, f.ProjectID); err != nil {
		return nil, err
	}
	if f.EnvironmentID != "" {
		e, err := o.Environment(ctx, f.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	if f.ServiceID != "" {
		s, err := o.Service(ctx, f.ServiceID)
		if err != nil {
			return nil, err
		}
		if s.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := []core.WAFEvent{}
	for _, e := range o.s.wafEvents {
		if e.OrgID != o.org || e.ProjectID != f.ProjectID || f.Before != "" && e.ID >= f.Before || f.EnvironmentID != "" && e.EnvironmentID != f.EnvironmentID || f.ServiceID != "" && e.ServiceID != f.ServiceID || f.Action != "" && e.Action != f.Action || f.RequestID != "" && e.RequestID != f.RequestID {
			continue
		}
		found := f.RuleID == 0
		for _, m := range e.Matches {
			found = found || m.RuleID == f.RuleID
		}
		if found {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out[:min(len(out), min(max(f.Limit, 1), 200))], nil
}
func (o *orgStore) PruneWAFEvents(ctx context.Context, before time.Time) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := o.s.wafEvents[:0]
	for _, e := range o.s.wafEvents {
		if e.OrgID != o.org || !e.At.Before(before) {
			out = append(out, e)
		}
	}
	o.s.wafEvents = out
	return nil
}

func (o *orgStore) WAFStats(ctx context.Context, project string) (core.WAFStats, error) {
	var v core.WAFStats
	if _, err := o.Project(ctx, project); err != nil {
		return v, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	for _, e := range o.s.wafEvents {
		if e.OrgID == o.org && e.ProjectID == project {
			v.Total++
			n := uint64(max(e.Count, 1))
			if e.Action == "block" {
				v.Blocked++
				v.BlockedRequests += n
			}
			if e.Action == "log" {
				v.Logged++
				v.LoggedRequests += n
			}
		}
	}
	return v, nil
}
