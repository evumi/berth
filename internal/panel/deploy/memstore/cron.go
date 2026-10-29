package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Cron tables (cron.go of the real store), created on first use. No cascades: tests delete
// what they need.
type cronTables struct {
	jobs    map[string]*store.CronJob
	runs    map[string]*store.CronRun
	logs    map[string][]byte
	cursors map[string]time.Time // job|env
	configs map[string][]byte    // deployment
	secrets map[string]*store.PlatformSecret
	seq     int
	order   map[string]int // run id -> insertion order
}

func (t *cronTables) init() {
	if t.jobs == nil {
		t.jobs, t.runs, t.logs = map[string]*store.CronJob{}, map[string]*store.CronRun{}, map[string][]byte{}
		t.cursors, t.configs, t.secrets, t.order = map[string]time.Time{}, map[string][]byte{}, map[string]*store.PlatformSecret{}, map[string]int{}
	}
}

func cpJob(j *store.CronJob) store.CronJob {
	c := *j
	c.Command = slices.Clone(j.Command)
	return c
}

func (o *orgStore) cron() *cronTables { o.s.cron.init(); return &o.s.cron }

func (o *orgStore) CronJobs(ctx context.Context, projectID string) ([]store.CronJob, error) {
	defer o.lock()()
	if _, err := o.capProject(projectID); err != nil {
		return nil, err
	}
	out := []store.CronJob{}
	for _, j := range o.cron().jobs {
		if j.OrgID == o.org && j.ProjectID == projectID {
			out = append(out, cpJob(j))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].ServiceID != out[b].ServiceID {
			return out[a].ServiceID < out[b].ServiceID
		}
		if out[a].Name != out[b].Name {
			return out[a].Name < out[b].Name
		}
		return out[a].EnvironmentID < out[b].EnvironmentID
	})
	return out, nil
}

func (o *orgStore) cronJob(id string) (*store.CronJob, error) {
	if j, ok := o.cron().jobs[id]; ok && j.OrgID == o.org {
		return j, nil
	}
	return nil, notFound("cron job", id)
}

func (o *orgStore) CronJob(ctx context.Context, id string) (*store.CronJob, error) {
	defer o.lock()()
	j, err := o.cronJob(id)
	if err != nil {
		return nil, err
	}
	c := cpJob(j)
	return &c, nil
}

func (o *orgStore) nameTaken(j *store.CronJob) bool {
	for _, x := range o.cron().jobs {
		if x.ID != j.ID && x.ServiceID == j.ServiceID && x.EnvironmentID == j.EnvironmentID && x.Name == j.Name {
			return true
		}
	}
	return false
}

func (o *orgStore) CreateCronJob(ctx context.Context, j *store.CronJob) error {
	defer o.lock()()
	svc, ok := o.s.services[j.ServiceID]
	if !ok || svc.OrgID != o.org || svc.ProjectID != j.ProjectID || svc.Deleting {
		return notFound("service", j.ServiceID)
	}
	if j.EnvironmentID != "" {
		if e, ok := o.s.envs[j.EnvironmentID]; !ok || e.OrgID != o.org || e.ProjectID != j.ProjectID {
			return notFound("environment", j.EnvironmentID)
		}
	}
	return o.insertJob(j)
}

func (o *orgStore) insertJob(j *store.CronJob) error {
	if j.ID == "" {
		j.ID = ids.New("crj")
	}
	if j.CreatedAt.IsZero() {
		j.CreatedAt = time.Now().UTC()
	}
	if j.UpdatedAt.IsZero() {
		j.UpdatedAt = j.CreatedAt
	}
	j.OrgID = o.org
	if o.nameTaken(j) {
		return fmt.Errorf("cron job %q: %w", j.Name, core.ErrConflict)
	}
	c := cpJob(j)
	o.cron().jobs[j.ID] = &c
	return nil
}

func (o *orgStore) UpdateCronJob(ctx context.Context, j *store.CronJob) error {
	defer o.lock()()
	cur, err := o.cronJob(j.ID)
	if err != nil {
		return err
	}
	if o.nameTaken(&store.CronJob{ID: j.ID, ServiceID: cur.ServiceID, EnvironmentID: cur.EnvironmentID, Cron: berthjson.Cron{Name: j.Name}}) {
		return fmt.Errorf("cron job %q: %w", j.Name, core.ErrConflict)
	}
	if j.UpdatedAt.IsZero() {
		j.UpdatedAt = time.Now().UTC()
	}
	cur.Cron, cur.Enabled, cur.UpdatedAt = j.Cron, j.Enabled, j.UpdatedAt
	cur.Command = slices.Clone(j.Command)
	return nil
}

func (o *orgStore) dropJob(id string) {
	t := o.cron()
	delete(t.jobs, id)
	for rid, r := range t.runs {
		if r.JobID == id {
			delete(t.runs, rid)
			delete(t.logs, rid)
		}
	}
	for k := range t.cursors {
		if len(k) > len(id) && k[:len(id)+1] == id+"|" {
			delete(t.cursors, k)
		}
	}
}

func (o *orgStore) DeleteCronJob(ctx context.Context, id string) error {
	defer o.lock()()
	if _, err := o.cronJob(id); err != nil {
		return err
	}
	o.dropJob(id)
	return nil
}

func (o *orgStore) SyncFileCronJobs(ctx context.Context, serviceID, environmentID, source string, crons []berthjson.Cron, at time.Time) ([]store.CronJob, error) {
	defer o.lock()()
	svc, ok := o.s.services[serviceID]
	if !ok || svc.OrgID != o.org {
		return nil, notFound("service", serviceID)
	}
	if e, ok := o.s.envs[environmentID]; !ok || e.OrgID != o.org || e.ProjectID != svc.ProjectID {
		return nil, notFound("environment", environmentID)
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	keep := map[string]bool{}
	for _, c := range crons {
		keep[c.Name] = true
		var found *store.CronJob
		for _, j := range o.cron().jobs {
			if j.OrgID == o.org && j.ServiceID == serviceID && j.EnvironmentID == environmentID && j.Name == c.Name {
				found = j
			}
		}
		if found != nil {
			if found.Schedule != c.Schedule || found.Source != source {
				for k := range o.cron().cursors {
					if len(k) > len(found.ID) && k[:len(found.ID)+1] == found.ID+"|" {
						delete(o.cron().cursors, k)
					}
				}
			}
			found.Cron, found.Source, found.Enabled, found.UpdatedAt = c, source, true, at
			continue
		}
		j := &store.CronJob{ProjectID: svc.ProjectID, ServiceID: serviceID, EnvironmentID: environmentID, Source: source, Cron: c,
			Enabled: true, CreatedAt: at, UpdatedAt: at}
		if err := o.insertJob(j); err != nil {
			return nil, err
		}
	}
	var out []store.CronJob
	for id, j := range o.cron().jobs {
		if j.OrgID == o.org && j.ServiceID == serviceID && j.EnvironmentID == environmentID {
			if !keep[j.Name] {
				o.dropJob(id)
				continue
			}
			out = append(out, cpJob(j))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (o *orgStore) SetDeploymentJobConfig(ctx context.Context, deploymentID string, config []byte) error {
	defer o.lock()()
	if d, ok := o.s.deployments[deploymentID]; !ok || d.OrgID != o.org {
		return notFound("deployment", deploymentID)
	}
	o.cron().configs[deploymentID] = slices.Clone(config)
	return nil
}

func (o *orgStore) DeploymentJobConfig(ctx context.Context, deploymentID string) ([]byte, error) {
	defer o.lock()()
	if d, ok := o.s.deployments[deploymentID]; !ok || d.OrgID != o.org {
		return nil, notFound("deployment", deploymentID)
	}
	c, ok := o.cron().configs[deploymentID]
	if !ok {
		return nil, notFound("deployment job config", deploymentID)
	}
	return slices.Clone(c), nil
}

func cpRun(r *store.CronRun) store.CronRun { return *r }

func (o *orgStore) CreateCronRun(ctx context.Context, r *store.CronRun, cursor time.Time) error {
	defer o.lock()()
	j, err := o.cronJob(r.JobID)
	if err != nil {
		return err
	}
	if e, ok := o.s.envs[r.EnvironmentID]; !ok || e.OrgID != o.org || e.ProjectID != j.ProjectID {
		return notFound("environment", r.EnvironmentID)
	}
	if r.ID == "" {
		r.ID = ids.New("run")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	r.OrgID, r.ProjectID, r.ServiceID, r.JobName = o.org, j.ProjectID, j.ServiceID, j.Name
	t := o.cron()
	c := cpRun(r)
	t.runs[r.ID] = &c
	t.seq++
	t.order[r.ID] = t.seq
	if !cursor.IsZero() {
		t.cursors[r.JobID+"|"+r.EnvironmentID] = cursor
	}
	// keep the newest CronRunsKept finished ones
	runs := o.runsOf(r.JobID, r.EnvironmentID)
	for i, x := range runs {
		if i >= store.CronRunsKept && x.Finished() && x.Status != store.RunResultUnknown {
			delete(t.runs, x.ID)
			delete(t.logs, x.ID)
		}
	}
	return nil
}

// runsOf lists the job's runs in the environment, newest first.
func (o *orgStore) runsOf(jobID, envID string) []*store.CronRun {
	t := o.cron()
	var out []*store.CronRun
	for _, r := range t.runs {
		if r.OrgID == o.org && r.JobID == jobID && (envID == "" || r.EnvironmentID == envID) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return t.order[out[a].ID] > t.order[out[b].ID]
	})
	return out
}

func (o *orgStore) cronRun(id string) (*store.CronRun, error) {
	if r, ok := o.cron().runs[id]; ok && r.OrgID == o.org {
		return r, nil
	}
	return nil, notFound("cron run", id)
}

func (o *orgStore) CronRun(ctx context.Context, id string) (*store.CronRun, error) {
	defer o.lock()()
	r, err := o.cronRun(id)
	if err != nil {
		return nil, err
	}
	c := cpRun(r)
	return &c, nil
}

func (o *orgStore) CronRuns(ctx context.Context, jobID, environmentID string, limit int) ([]store.CronRun, error) {
	defer o.lock()()
	if limit <= 0 || limit > store.CronRunsKept {
		limit = store.CronRunsKept
	}
	out := []store.CronRun{}
	for _, r := range o.runsOf(jobID, environmentID) {
		if len(out) == limit {
			break
		}
		out = append(out, cpRun(r))
	}
	return out, nil
}

func (o *orgStore) CronRunsForCleanup(ctx context.Context, environmentID string) ([]store.CronRun, error) {
	defer o.lock()()
	if _, err := o.cfgEnv(environmentID); err != nil {
		return nil, err
	}
	out := []store.CronRun{}
	for _, r := range o.cron().runs {
		if r.OrgID == o.org && r.EnvironmentID == environmentID {
			out = append(out, cpRun(r))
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

func (o *orgStore) UnfinishedCronRun(ctx context.Context, jobID, environmentID string) (*store.CronRun, error) {
	defer o.lock()()
	for _, r := range o.runsOf(jobID, environmentID) {
		if !r.Finished() {
			c := cpRun(r)
			return &c, nil
		}
	}
	return nil, notFound("cron run", jobID)
}

func (o *orgStore) UpdateCronRun(ctx context.Context, r *store.CronRun, from ...string) error {
	defer o.lock()()
	cur, err := o.cronRun(r.ID)
	if err != nil {
		return err
	}
	if len(from) > 0 && !slices.Contains(from, cur.Status) {
		return fmt.Errorf("cron run is %s: %w", cur.Status, core.ErrConflict)
	}
	if !cur.SameExecution(r) {
		return fmt.Errorf("cron execution identity is immutable: %w", core.ErrConflict)
	}
	cur.ExecutionKind, cur.DeploymentID, cur.TimeoutSeconds = r.ExecutionKind, r.DeploymentID, r.TimeoutSeconds
	cur.CancelRequested = cur.CancelRequested || r.CancelRequested
	r.CancelRequested = cur.CancelRequested
	cur.Status, cur.StartedAt, cur.FinishedAt, cur.ExitCode, cur.HTTPStatus, cur.Error, cur.NodeID =
		r.Status, r.StartedAt, r.FinishedAt, r.ExitCode, r.HTTPStatus, r.Error, r.NodeID
	return nil
}

func (o *orgStore) AppendCronRunLog(ctx context.Context, runID string, chunk []byte) error {
	defer o.lock()()
	r, err := o.cronRun(runID)
	if err != nil {
		return err
	}
	if r.LogsPruned {
		return nil
	}
	l := append(o.cron().logs[runID], chunk...)
	if over := len(l) - store.CronRunLogMax; over > 0 {
		l = l[over:]
	}
	o.cron().logs[runID] = l
	return nil
}

func (o *orgStore) CronRunLog(ctx context.Context, runID string) ([]byte, error) {
	defer o.lock()()
	if _, err := o.cronRun(runID); err != nil {
		return nil, err
	}
	return slices.Clone(o.cron().logs[runID]), nil
}

func (o *orgStore) PruneCronRunLogs(ctx context.Context, projectID string, now time.Time) (int, error) {
	return 0, nil
}

func (o *orgStore) CronCursor(ctx context.Context, jobID, environmentID string) (time.Time, error) {
	defer o.lock()()
	return o.cron().cursors[jobID+"|"+environmentID], nil
}

func (o *orgStore) SetCronCursor(ctx context.Context, jobID, environmentID string, slot time.Time) error {
	defer o.lock()()
	if _, err := o.cronJob(jobID); err != nil {
		return err
	}
	o.cron().cursors[jobID+"|"+environmentID] = slot
	return nil
}

func (o *orgStore) DeleteCronCursors(ctx context.Context, jobID string) error {
	defer o.lock()()
	for k := range o.cron().cursors {
		if len(k) > len(jobID) && k[:len(jobID)+1] == jobID+"|" {
			delete(o.cron().cursors, k)
		}
	}
	return nil
}

func (o *orgStore) PlatformSecret(ctx context.Context, environmentID, name string) (*store.PlatformSecret, error) {
	defer o.lock()()
	if p, ok := o.cron().secrets[environmentID+"|"+name]; ok && p.OrgID == o.org {
		c := *p
		return &c, nil
	}
	return nil, notFound("platform secret", name)
}

func (o *orgStore) CreatePlatformSecret(ctx context.Context, p *store.PlatformSecret) (*store.PlatformSecret, error) {
	defer o.lock()()
	e, ok := o.s.envs[p.EnvironmentID]
	if !ok || e.OrgID != o.org {
		return nil, notFound("environment", p.EnvironmentID)
	}
	k := p.EnvironmentID + "|" + p.Name
	if cur, ok := o.cron().secrets[k]; ok {
		c := *cur
		return &c, nil
	}
	c := *p
	c.OrgID, c.ProjectID = o.org, e.ProjectID
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	o.cron().secrets[k] = &c
	out := c
	return &out, nil
}

func (y *system) CronProjects(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cron.init()
	seen := map[[2]string]bool{}
	var out [][2]string
	for _, j := range s.cron.jobs {
		k := [2]string{j.OrgID, j.ProjectID}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a][0]+out[a][1] < out[b][0]+out[b][1] })
	return out, nil
}

func (y *system) UnfinishedCronRuns(ctx context.Context) ([]store.CronRun, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cron.init()
	var out []store.CronRun
	for _, r := range s.cron.runs {
		if !r.Finished() {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.Before(out[b].CreatedAt)
		}
		return s.cron.order[out[a].ID] < s.cron.order[out[b].ID]
	})
	return out, nil
}
