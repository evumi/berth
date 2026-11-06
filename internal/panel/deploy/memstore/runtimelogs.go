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

// Runtime log history and log drains (store.RuntimeLogStore), as the sqlite store.

type memRuntimeLog struct {
	line     core.RuntimeLogLine
	received time.Time
	size     int64
}

type memLogDrain struct {
	d       core.LogDrain
	headers store.SealedSecret
}

type runtimeLogTables struct {
	seq     int64
	lines   []memRuntimeLog
	cursors map[string]struct {
		org string
		at  time.Time
		upd time.Time
	}
	drains map[string]*memLogDrain
}

func (s *Store) rlTables() *runtimeLogTables {
	if s.rl == nil {
		s.rl = &runtimeLogTables{drains: map[string]*memLogDrain{}, cursors: map[string]struct {
			org string
			at  time.Time
			upd time.Time
		}{}}
	}
	return s.rl
}

func (o *orgStore) AppendRuntimeLogs(ctx context.Context, lines []core.RuntimeLogLine, received time.Time) error {
	defer o.lock()()
	cursors := map[string]time.Time{}
	for _, l := range lines {
		if !l.System && l.InstanceID != "" && l.At.After(cursors[l.InstanceID]) {
			cursors[l.InstanceID] = l.At
		}
	}
	o.appendLocked(lines, received)
	o.cursorsLocked(cursors, received)
	return nil
}

func (o *orgStore) appendLocked(lines []core.RuntimeLogLine, received time.Time) {
	t := o.s.rlTables()
	for _, l := range lines {
		svc, ok := o.s.services[l.ServiceID]
		env, ok2 := o.s.envs[l.EnvironmentID]
		if !ok || !ok2 || svc.OrgID != o.org || env.OrgID != o.org || env.ProjectID != svc.ProjectID {
			continue
		}
		l.Line = core.CleanRuntimeLogLine(l.Line, 0)
		t.seq++
		l.ID, l.OrgID = t.seq, o.org
		t.lines = append(t.lines, memRuntimeLog{line: l, received: received, size: int64(len(l.Line) + store.RuntimeLogOverhead)})
	}
}

func (o *orgStore) cursorsLocked(cursors map[string]time.Time, received time.Time) {
	t := o.s.rlTables()
	for id, at := range cursors {
		c, seen := t.cursors[id]
		if id == "" || seen && c.org != o.org {
			continue
		}
		if at.After(c.at) {
			c.at = at
		}
		c.org, c.upd = o.org, received
		t.cursors[id] = c
	}
}

func (y *system) WriteRuntimeLogs(ctx context.Context, writes []store.RuntimeLogWrite, received time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range writes {
		o := &orgStore{s: s, org: w.OrgID}
		o.appendLocked(w.Lines, received)
		o.cursorsLocked(w.Cursors, received)
	}
	return nil
}

func runtimeLogLess(a, b core.RuntimeLogLine) bool {
	if !a.At.Equal(b.At) {
		return a.At.Before(b.At)
	}
	return a.ID < b.ID
}

func (o *orgStore) RuntimeLogs(ctx context.Context, f store.RuntimeLogFilter) ([]core.RuntimeLogLine, error) {
	defer o.lock()()
	if f.ServiceID == "" || f.EnvironmentID == "" {
		return nil, fmt.Errorf("runtime logs: %w", core.ErrInvalid)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	out := []core.RuntimeLogLine{}
	for _, r := range o.s.rlTables().lines {
		l := r.line
		if l.OrgID != o.org || l.ServiceID != f.ServiceID || l.EnvironmentID != f.EnvironmentID ||
			f.InstanceID != "" && l.InstanceID != f.InstanceID || f.NodeID != "" && l.NodeID != f.NodeID ||
			f.Stderr != nil && l.Stderr != *f.Stderr || !f.From.IsZero() && l.At.Before(f.From) ||
			!f.To.IsZero() && !l.At.Before(f.To) || !f.ReceivedSince.IsZero() && r.received.Before(f.ReceivedSince) {
			continue
		}
		if f.Asc && (!f.After.At.IsZero() || f.After.ID != 0) && !runtimeLogLess(core.RuntimeLogLine{At: f.After.At, ID: f.After.ID}, l) {
			continue
		}
		if !f.Asc && (!f.Before.At.IsZero() || f.Before.ID != 0) && !runtimeLogLess(l, core.RuntimeLogLine{At: f.Before.At, ID: f.Before.ID}) {
			continue
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return runtimeLogLess(out[i], out[j]) })
	if !f.Asc {
		slices.Reverse(out)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) RuntimeLogLine(ctx context.Context, id int64) (*core.RuntimeLogLine, error) {
	defer o.lock()()
	for _, r := range o.s.rlTables().lines {
		if r.line.ID == id && r.line.OrgID == o.org {
			l := r.line
			return &l, nil
		}
	}
	return nil, notFound("runtime log line", fmt.Sprint(id))
}

func (y *system) RuntimeLogCursors(ctx context.Context) (map[string]time.Time, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]time.Time{}
	for id, c := range s.rlTables().cursors {
		out[id] = c.at
	}
	return out, nil
}

func (y *system) PruneRuntimeLogs(ctx context.Context, r store.RuntimeLogRetention) (int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.rlTables()
	before := len(t.lines)
	kept := t.lines[:0]
	for _, l := range t.lines {
		if r.ReceivedBefore.IsZero() || !l.received.Before(r.ReceivedBefore) {
			kept = append(kept, l)
		}
	}
	t.lines = kept
	// Lines of deleted services and environments go too (the store does not cascade).
	kept = t.lines[:0]
	for _, l := range t.lines {
		svc, ok := s.services[l.line.ServiceID]
		env, ok2 := s.envs[l.line.EnvironmentID]
		if ok && ok2 && svc.OrgID == l.line.OrgID && env.OrgID == l.line.OrgID {
			kept = append(kept, l)
		}
	}
	t.lines = kept
	budget := func(key func(core.RuntimeLogLine) string, max int64) {
		if max <= 0 {
			return
		}
		used := map[string]int64{}
		keep := make([]bool, len(t.lines))
		for i := len(t.lines) - 1; i >= 0; i-- { // newest (highest id) first
			k := key(t.lines[i].line)
			used[k] += t.lines[i].size
			keep[i] = used[k] <= max
		}
		out := t.lines[:0]
		for i, l := range t.lines {
			if keep[i] {
				out = append(out, l)
			}
		}
		t.lines = out
	}
	budget(func(l core.RuntimeLogLine) string { return l.ServiceID }, r.ServiceMaxBytes)
	budget(func(l core.RuntimeLogLine) string { return l.OrgID }, r.OrgMaxBytes)
	return int64(before - len(t.lines)), nil
}

func validMemDrain(d *core.LogDrain) error {
	if d.ID == "" || d.Name == "" || d.Endpoint == "" || (d.Protocol != core.LogDrainHTTP && d.Protocol != core.LogDrainGRPC) {
		return fmt.Errorf("log drain: %w", core.ErrInvalid)
	}
	return nil
}

func (o *orgStore) checkDrainLocked(d *core.LogDrain) error {
	for _, p := range d.ProjectIDs {
		if x, ok := o.s.projects[p]; !ok || x.OrgID != o.org {
			return notFound("project", p)
		}
	}
	for id, x := range o.s.rlTables().drains {
		if id != d.ID && x.d.OrgID == o.org && x.d.Name == d.Name {
			return fmt.Errorf("log drain: %w", core.ErrConflict)
		}
	}
	return nil
}

func cpDrain(d core.LogDrain) core.LogDrain {
	d.Headers = append([]core.LogDrainHeader{}, d.Headers...)
	d.ProjectIDs = append([]string{}, d.ProjectIDs...)
	return d
}

func (o *orgStore) LogDrains(ctx context.Context) ([]core.LogDrain, error) {
	defer o.lock()()
	out := []core.LogDrain{}
	for _, x := range o.s.rlTables().drains {
		if x.d.OrgID == o.org {
			out = append(out, cpDrain(x.d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (o *orgStore) drainLocked(id string) (*memLogDrain, error) {
	if x, ok := o.s.rlTables().drains[id]; ok && x.d.OrgID == o.org {
		return x, nil
	}
	return nil, notFound("log drain", id)
}

func (o *orgStore) LogDrain(ctx context.Context, id string) (*core.LogDrain, error) {
	defer o.lock()()
	x, err := o.drainLocked(id)
	if err != nil {
		return nil, err
	}
	d := cpDrain(x.d)
	return &d, nil
}

func (o *orgStore) LogDrainHeaders(ctx context.Context, id string) (store.SealedSecret, error) {
	defer o.lock()()
	x, err := o.drainLocked(id)
	if err != nil {
		return store.SealedSecret{}, err
	}
	return cpSealed(x.headers), nil
}

func (o *orgStore) CreateLogDrain(ctx context.Context, d *core.LogDrain, headers store.SealedSecret) error {
	defer o.lock()()
	if err := validMemDrain(d); err != nil {
		return err
	}
	if _, ok := o.s.rlTables().drains[d.ID]; ok {
		return fmt.Errorf("log drain: %w", core.ErrConflict)
	}
	if err := o.checkDrainLocked(d); err != nil {
		return err
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	d.UpdatedAt, d.OrgID = d.CreatedAt, o.org
	o.s.rl.drains[d.ID] = &memLogDrain{d: cpDrain(*d), headers: cpSealed(headers)}
	return nil
}

func (o *orgStore) UpdateLogDrain(ctx context.Context, d *core.LogDrain, headers *store.SealedSecret) error {
	defer o.lock()()
	if err := validMemDrain(d); err != nil {
		return err
	}
	x, err := o.drainLocked(d.ID)
	if err != nil {
		return err
	}
	if err := o.checkDrainLocked(d); err != nil {
		return err
	}
	d.UpdatedAt = time.Now().UTC()
	n := cpDrain(*d)
	n.OrgID, n.CreatedAt, n.CreatedBy = o.org, x.d.CreatedAt, x.d.CreatedBy
	n.LastSuccessAt, n.LastErrorAt, n.LastErrorClass = x.d.LastSuccessAt, x.d.LastErrorAt, x.d.LastErrorClass
	if headers == nil {
		n.Headers = x.d.Headers
	} else {
		x.headers = cpSealed(*headers)
	}
	x.d = n
	return nil
}

func (o *orgStore) DeleteLogDrain(ctx context.Context, id string) error {
	defer o.lock()()
	if _, err := o.drainLocked(id); err != nil {
		return err
	}
	delete(o.s.rl.drains, id)
	return nil
}

func (o *orgStore) PutLogDrainDelivery(ctx context.Context, id string, success, failure time.Time, class string) error {
	defer o.lock()()
	if x, err := o.drainLocked(id); err == nil {
		x.d.LastSuccessAt, x.d.LastErrorAt, x.d.LastErrorClass = success, failure, class
	}
	return nil
}

func (y *system) AllLogDrains(ctx context.Context) ([]core.LogDrain, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []core.LogDrain{}
	for _, x := range s.rlTables().drains {
		out = append(out, cpDrain(x.d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrgID+out[i].Name < out[j].OrgID+out[j].Name })
	return out, nil
}
