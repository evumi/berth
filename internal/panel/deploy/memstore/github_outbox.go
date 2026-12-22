package memstore

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"sort"
	"time"
)

func (o *orgStore) EnqueueGitHubTask(ctx context.Context, t *store.GitHubTask) error {
	defer o.lock()()
	if t.Key == "" {
		return core.ErrInvalid
	}
	switch t.Kind {
	case "deployment":
		if d := o.s.deployments[t.TargetID]; d == nil || d.OrgID != o.org {
			return core.ErrNotFound
		}
	case "preview":
		if e := o.s.envs[t.TargetID]; e == nil || e.OrgID != o.org {
			return core.ErrNotFound
		}
	case "refused":
		if o.s.orgs[o.org] == nil {
			return core.ErrNotFound
		}
	default:
		return core.ErrInvalid
	}
	if o.s.githubTasks == nil {
		o.s.githubTasks = map[string]*store.GitHubTask{}
	}
	k := o.org + "|" + t.Key
	n := cp(t)
	n.OrgID = o.org
	n.Version = 1
	n.Claim = ""
	n.LeaseUntil = time.Time{}
	n.NextAttempt = time.Time{}
	if old := o.s.githubTasks[k]; old != nil {
		n.Version = old.Version + 1
		n.Claim = old.Claim
		n.LeaseUntil = old.LeaseUntil
		n.Attempts = old.Attempts
	}
	o.s.githubTasks[k] = n
	return nil
}
func (o *orgStore) ClaimGitHubTask(ctx context.Context, key, claim string, at, until time.Time) (*store.GitHubTask, error) {
	defer o.lock()()
	if claim == "" || !until.After(at) {
		return nil, core.ErrInvalid
	}
	t := o.s.githubTasks[o.org+"|"+key]
	if t == nil || t.LeaseUntil.After(at) || t.NextAttempt.After(at) {
		return nil, core.ErrNotFound
	}
	t.Claim = claim
	t.LeaseUntil = until
	t.Attempts++
	return cp(t), nil
}
func (o *orgStore) FinishGitHubTask(ctx context.Context, key, claim string, version int64, retry time.Time) error {
	defer o.lock()()
	k := o.org + "|" + key
	t := o.s.githubTasks[k]
	if t == nil || t.Claim != claim {
		return nil
	}
	if t.Version == version && retry.IsZero() {
		delete(o.s.githubTasks, k)
		return nil
	}
	t.Claim = ""
	t.LeaseUntil = time.Time{}
	t.NextAttempt = retry
	if t.Version != version {
		t.NextAttempt = time.Time{}
	}
	return nil
}
func (o *orgStore) PostponeGitHubTask(ctx context.Context, key, claim string, version int64, until time.Time) error {
	defer o.lock()()
	t := o.s.githubTasks[o.org+"|"+key]
	if t == nil || t.Claim != claim {
		return nil
	}
	t.Claim, t.LeaseUntil, t.NextAttempt = "", time.Time{}, until
	t.Attempts--
	if t.Version != version {
		t.NextAttempt = time.Time{}
	}
	return nil
}
func (s *system) DueGitHubTasks(ctx context.Context, at time.Time, limit int) ([][2]string, error) {
	m := (*Store)(s)
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	first := map[string]*store.GitHubTask{}
	for _, t := range m.githubTasks {
		if t.LeaseUntil.After(at) || t.NextAttempt.After(at) {
			continue
		}
		if f := first[t.OrgID]; f == nil || t.NextAttempt.Before(f.NextAttempt) || t.NextAttempt.Equal(f.NextAttempt) && t.Key < f.Key {
			first[t.OrgID] = t
		}
	}
	var result [][2]string
	for org, t := range first {
		result = append(result, [2]string{org, t.Key})
	}
	sort.Slice(result, func(i, j int) bool { return result[i][0] < result[j][0] })
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}
func (o *orgStore) GitHubDeployment(ctx context.Context, id string) (*store.GitHubDeployment, error) {
	defer o.lock()()
	if d := o.s.githubDeployments[o.org+"|"+id]; d != nil {
		return cp(d), nil
	}
	return nil, core.ErrNotFound
}
func (o *orgStore) PutGitHubDeployment(ctx context.Context, d *store.GitHubDeployment) error {
	defer o.lock()()
	if dep := o.s.deployments[d.DeploymentID]; dep == nil || dep.OrgID != o.org {
		return core.ErrNotFound
	}
	if (d.GitHubID != -1 && d.GitHubID <= 0) || d.RepoID <= 0 || d.InstallationID <= 0 {
		return core.ErrInvalid
	}
	if o.s.githubDeployments == nil {
		o.s.githubDeployments = map[string]*store.GitHubDeployment{}
	}
	k := o.org + "|" + d.DeploymentID
	if o.s.githubDeployments[k] != nil && d.GitHubID == -1 {
		return core.ErrConflict
	}
	if o.s.githubDeployments[k] == nil || (o.s.githubDeployments[k].GitHubID == -1 && d.GitHubID > 0) {
		o.s.githubDeployments[k] = cp(d)
	}
	return nil
}
