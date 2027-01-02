package memstore

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
)

type browserCheckKey struct {
	orgID, envID string
	hour         int64
	kind         string
}

func (y *system) PruneBrowserCheckCounts(_ context.Context, before time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.browserChecks {
		if k.hour < before.UTC().Unix() {
			delete(s.browserChecks, k)
		}
	}
	return nil
}

func (o *orgStore) AddBrowserCheckCounts(ctx context.Context, counts []core.BrowserCheckCount) error {
	for _, c := range counts {
		if c.EnvironmentID == "" || c.Hour.IsZero() || c.Count <= 0 || !slices.Contains(core.CheckKinds(), c.Kind) {
			return core.ErrInvalid
		}
		if _, err := o.Environment(ctx, c.EnvironmentID); err != nil {
			return err
		}
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.browserChecks == nil {
		s.browserChecks = map[browserCheckKey]int64{}
	}
	for _, c := range counts {
		s.browserChecks[browserCheckKey{o.org, c.EnvironmentID, c.Hour.UTC().Truncate(time.Hour).Unix(), c.Kind}] += c.Count
	}
	return nil
}

func (o *orgStore) BrowserCheckCounts(ctx context.Context, projectID string, kind core.EnvKind, from, to time.Time) ([]core.BrowserCheckCount, error) {
	if _, err := o.Project(ctx, projectID); err != nil {
		return nil, err
	}
	s := o.s
	s.mu.Lock()
	keys := map[browserCheckKey]int64{}
	for k, n := range s.browserChecks {
		if k.orgID == o.org {
			keys[k] = n
		}
	}
	s.mu.Unlock()
	sums := map[browserCheckKey]int64{}
	for k, n := range keys {
		env, err := o.Environment(ctx, k.envID)
		if err != nil || env.ProjectID != projectID || (env.Kind == core.EnvProduction) != (kind == core.EnvProduction) {
			continue
		}
		if k.hour >= from.UTC().Unix() && k.hour < to.UTC().Unix() {
			sums[browserCheckKey{hour: k.hour, kind: k.kind}] += n
		}
	}
	var out []core.BrowserCheckCount
	for k, n := range sums {
		out = append(out, core.BrowserCheckCount{OrgID: o.org, Hour: time.Unix(k.hour, 0).UTC(), Kind: k.kind, Count: n})
	}
	slices.SortFunc(out, func(a, b core.BrowserCheckCount) int {
		return cmp.Or(a.Hour.Compare(b.Hour), cmp.Compare(a.Kind, b.Kind))
	})
	return out, nil
}

func (o *orgStore) BrowserCheckSince(ctx context.Context, projectID string, kind core.EnvKind) (time.Time, error) {
	all, err := o.BrowserCheckCounts(ctx, projectID, kind, time.Unix(0, 0), time.Unix(1<<50, 0))
	if err != nil || len(all) == 0 {
		return time.Time{}, err
	}
	return all[0].Hour, nil
}
