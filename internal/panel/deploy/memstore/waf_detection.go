package memstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
)

const maxWAFDetectionBytes = 8192

// cpWAFDetection copies through JSON, as the SQL stores do, so no caller shares a slice.
func cpWAFDetection(d core.WAFDetection) core.WAFDetection {
	b, _ := json.Marshal(d)
	var c core.WAFDetection
	_ = json.Unmarshal(b, &c)
	return c
}

func (o *orgStore) PutWAFDetection(ctx context.Context, d core.WAFDetection) error {
	if d.OrgID != o.org {
		return core.ErrNotFound
	}
	if d.ID == "" {
		return core.ErrInvalid
	}
	if _, err := o.Project(ctx, d.ProjectID); err != nil {
		return err
	}
	env, err := o.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return err
	}
	svc, err := o.Service(ctx, d.ServiceID)
	if err != nil {
		return err
	}
	if env.ProjectID != d.ProjectID || svc.ProjectID != d.ProjectID {
		return core.ErrNotFound
	}
	defer o.lock()()
	old, found := o.s.wafDetections[d.ID]
	if found && old.OrgID != o.org {
		return notFound("WAF detection", d.ID)
	}
	// A report that has not heard of the release must not revive the ban.
	if old.ReleasedAt != nil {
		d.ReleasedAt, d.ReleasedBy = old.ReleasedAt, old.ReleasedBy
	}
	if found && d.Rev < old.Rev {
		return nil
	}
	d.Blocked = 0
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(b) > maxWAFDetectionBytes {
		return core.ErrInvalid
	}
	c := cpWAFDetection(d)
	c.Blocked = old.Blocked
	if o.s.wafDetections == nil {
		o.s.wafDetections = map[string]core.WAFDetection{}
	}
	o.s.wafDetections[d.ID] = c
	return nil
}

func (o *orgStore) WAFDetection(_ context.Context, id string) (*core.WAFDetection, error) {
	defer o.lock()()
	d, ok := o.s.wafDetections[id]
	if !ok || d.OrgID != o.org {
		return nil, notFound("WAF detection", id)
	}
	c := cpWAFDetection(d)
	return &c, nil
}

// wafDetectionList returns the organization's detections that keep accepts, newest ID first.
func (o *orgStore) wafDetectionList(keep func(*core.WAFDetection) bool) []core.WAFDetection {
	defer o.lock()()
	out := []core.WAFDetection{}
	for _, d := range o.s.wafDetections {
		if d.OrgID == o.org && keep(&d) {
			out = append(out, cpWAFDetection(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

func enforcedWAFBan(d *core.WAFDetection) bool { return d.Level == core.WAFLevelBan && !d.Shadow }

func (o *orgStore) WAFDetections(ctx context.Context, f core.WAFDetectionFilter) ([]core.WAFDetection, error) {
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
	out := o.wafDetectionList(func(d *core.WAFDetection) bool {
		orgBan := d.ScopeID == o.org && enforcedWAFBan(d)
		switch {
		case d.ProjectID != f.ProjectID && !orgBan:
			return false
		case f.EnvironmentID != "" && d.EnvironmentID != f.EnvironmentID && !orgBan && (d.ScopeID != f.ProjectID || !enforcedWAFBan(d)):
			return false
		case f.Level != "" && d.Level != f.Level:
			return false
		case !f.ActiveAt.IsZero() && !d.BanActive(f.ActiveAt):
			return false
		}
		return f.Before == "" || d.ID < f.Before
	})
	return out[:min(len(out), min(max(f.Limit, 1), 200))], nil
}

func (o *orgStore) WAFBans(_ context.Context, now time.Time, limit int) ([]core.WAFDetection, error) {
	out := o.wafDetectionList(func(d *core.WAFDetection) bool { return d.BanActive(now) })
	return out[:min(len(out), max(limit, 0))], nil
}

func (o *orgStore) WAFClientBans(_ context.Context, scopeID, client string, since time.Time) ([]core.WAFDetection, error) {
	out := o.wafDetectionList(func(d *core.WAFDetection) bool {
		return enforcedWAFBan(d) && d.ScopeID == scopeID && d.Client == client && !d.StartedAt.Before(since)
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out, nil
}

func (o *orgStore) AddWAFDetectionHits(_ context.Context, id string, n int64) error {
	if n < 0 {
		return core.ErrInvalid
	}
	defer o.lock()()
	d, ok := o.s.wafDetections[id]
	if !ok || d.OrgID != o.org {
		return notFound("WAF detection", id)
	}
	d.Blocked += n
	o.s.wafDetections[id] = d
	return nil
}

func (o *orgStore) ReleaseWAFDetection(_ context.Context, id, by string, at time.Time) (*core.WAFDetection, error) {
	defer o.lock()()
	d, ok := o.s.wafDetections[id]
	if !ok || d.OrgID != o.org {
		return nil, notFound("WAF detection", id)
	}
	if !d.BanActive(at) {
		return nil, fmt.Errorf("WAF detection %s is not a ban in force: %w", id, core.ErrConflict)
	}
	at = at.UTC()
	d.ReleasedAt, d.ReleasedBy, d.UpdatedAt = &at, by, at
	o.s.wafDetections[id] = d
	c := cpWAFDetection(d)
	return &c, nil
}

func (o *orgStore) PruneWAFDetections(_ context.Context, before time.Time) error {
	defer o.lock()()
	now := time.Now()
	for id, d := range o.s.wafDetections {
		if d.OrgID == o.org && d.UpdatedAt.Before(before) && !d.BanActive(now) {
			delete(o.s.wafDetections, id)
		}
	}
	return nil
}
