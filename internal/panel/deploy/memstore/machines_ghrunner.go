package memstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type machineTables struct {
	providers map[string]*core.CloudProvider
	pools     map[string]*core.MachinePool
	instances map[string]*core.MachineInstance
	leases    map[string]*core.MachineLease
	profiles  map[string]*core.RunnerProfile
	jobs      map[string]*core.RunnerJob
}

func (s *Store) mt() *machineTables {
	if s.machines == nil {
		s.machines = &machineTables{
			providers: map[string]*core.CloudProvider{},
			pools:     map[string]*core.MachinePool{},
			instances: map[string]*core.MachineInstance{},
			leases:    map[string]*core.MachineLease{},
			profiles:  map[string]*core.RunnerProfile{},
			jobs:      map[string]*core.RunnerJob{},
		}
	}
	return s.machines
}

func (s *system) SetNodeCompute(_ context.Context, id string, c store.NodeCompute) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.Runner, n.DedicatedCI, n.CostTier = c.Runner, c.DedicatedCI, c.CostTier
	return nil
}

func (s *system) CreateCloudProvider(_ context.Context, p *core.CloudProvider) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if p.ID == "" {
		p.ID = ids.New(ids.CloudProvider)
	}
	for _, existing := range mt.providers {
		if existing.Name == p.Name {
			return core.ErrConflict
		}
	}
	mt.providers[p.ID] = cp(p)
	return nil
}

func (s *system) UpdateCloudProvider(_ context.Context, p *core.CloudProvider) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if _, ok := mt.providers[p.ID]; !ok {
		return notFound("cloud provider", p.ID)
	}
	mt.providers[p.ID] = cp(p)
	return nil
}

func (s *system) UpdateCloudProviderValidation(_ context.Context, id string, validatedAt time.Time, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	p, ok := mt.providers[id]
	if !ok {
		return notFound("cloud provider", id)
	}
	p.LastValidatedAt = validatedAt
	p.LastError = errMsg
	return nil
}

func (s *system) CloudProvider(_ context.Context, id string) (*core.CloudProvider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := (*Store)(s).mt().providers[id]
	if !ok {
		return nil, notFound("cloud provider", id)
	}
	return cp(p), nil
}

func (s *system) ListCloudProviders(_ context.Context) ([]core.CloudProvider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	out := make([]core.CloudProvider, 0, len(mt.providers))
	for _, p := range mt.providers {
		out = append(out, *cp(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *system) DeleteCloudProvider(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if _, ok := mt.providers[id]; !ok {
		return notFound("cloud provider", id)
	}
	delete(mt.providers, id)
	return nil
}

func (s *system) CreateMachinePool(_ context.Context, p *core.MachinePool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if p.ID == "" {
		p.ID = ids.New(ids.MachinePool)
	}
	mt.pools[p.ID] = cp(p)
	return nil
}

func (s *system) UpdateMachinePool(_ context.Context, p *core.MachinePool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if _, ok := mt.pools[p.ID]; !ok {
		return notFound("machine pool", p.ID)
	}
	mt.pools[p.ID] = cp(p)
	return nil
}

func (s *system) MachinePool(_ context.Context, id string) (*core.MachinePool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := (*Store)(s).mt().pools[id]
	if !ok {
		return nil, notFound("machine pool", id)
	}
	return cp(p), nil
}

func (s *system) ListMachinePools(_ context.Context) ([]core.MachinePool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	out := make([]core.MachinePool, 0, len(mt.pools))
	for _, p := range mt.pools {
		out = append(out, *cp(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CostTier < out[j].CostTier })
	return out, nil
}

func (s *system) DeleteMachinePool(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if _, ok := mt.pools[id]; !ok {
		return notFound("machine pool", id)
	}
	delete(mt.pools, id)
	return nil
}

func (s *system) CreateMachine(_ context.Context, m *core.MachineInstance) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if m.ID == "" {
		m.ID = ids.New(ids.Machine)
	}
	mt.instances[m.ID] = cp(m)
	return nil
}

func (s *system) Machine(_ context.Context, id string) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := (*Store)(s).mt().instances[id]
	if !ok {
		return nil, notFound("machine", id)
	}
	return cp(m), nil
}

func (s *system) MachineByNodeID(_ context.Context, nodeID string) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range (*Store)(s).mt().instances {
		if m.NodeID == nodeID {
			return cp(m), nil
		}
	}
	return nil, notFound("machine", nodeID)
}

func (s *system) MachineByProviderID(_ context.Context, providerID, providerInstanceID string) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range (*Store)(s).mt().instances {
		if m.ProviderID == providerID && m.ProviderInstanceID == providerInstanceID {
			return cp(m), nil
		}
	}
	return nil, notFound("machine", providerInstanceID)
}

func (s *system) ListMachines(_ context.Context, poolID string, includeDeleted bool) ([]core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.MachineInstance
	for _, m := range (*Store)(s).mt().instances {
		if poolID != "" && m.PoolID != poolID {
			continue
		}
		if !includeDeleted && m.State.IsTerminal() {
			continue
		}
		out = append(out, *cp(m))
	}
	return out, nil
}

func (s *system) CountActiveMachinesByPool(_ context.Context, poolID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range (*Store)(s).mt().instances {
		if m.PoolID == poolID && !m.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

func (s *system) CountActiveMachinesByProvider(_ context.Context, providerID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range (*Store)(s).mt().instances {
		if m.ProviderID == providerID && !m.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

func (s *system) CountRecentMachinesByProvider(_ context.Context, providerID string, since time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range (*Store)(s).mt().instances {
		if m.ProviderID == providerID && !m.CreatedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

func (s *system) TransitionMachineState(_ context.Context, id string, expected, next core.MachineState, upd store.MachineUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := (*Store)(s).mt().instances[id]
	if !ok {
		return notFound("machine", id)
	}
	if expected != "" && m.State != expected {
		return core.ErrConflict
	}
	m.State = next
	if upd.ProviderInstanceID != nil {
		m.ProviderInstanceID = *upd.ProviderInstanceID
	}
	if upd.NodeID != nil {
		m.NodeID = *upd.NodeID
	}
	if upd.PublicIP != nil {
		m.PublicIP = *upd.PublicIP
	}
	if upd.BoundOrgID != nil {
		m.BoundOrgID = *upd.BoundOrgID
	}
	if upd.ReusePolicy != nil {
		m.ReusePolicy = *upd.ReusePolicy
	}
	if upd.RunnerTokenHash != nil {
		m.RunnerTokenHash = append([]byte(nil), upd.RunnerTokenHash...)
	}
	if upd.ReadyAt != nil {
		m.ReadyAt = *upd.ReadyAt
	}
	if upd.LastActiveAt != nil {
		m.LastActiveAt = *upd.LastActiveAt
	}
	if upd.DeletedAt != nil {
		m.DeletedAt = *upd.DeletedAt
	}
	if upd.LastError != nil {
		m.LastError = *upd.LastError
	}
	if upd.IncJobsCompleted {
		m.JobsCompleted++
	}
	return nil
}

func (s *system) ConsumeBootstrapToken(_ context.Context, tokenHash []byte, at time.Time) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range (*Store)(s).mt().instances {
		if bytes.Equal(m.BootstrapTokenHash, tokenHash) && m.BootstrapUsedAt.IsZero() && m.BootstrapExpiresAt.After(at) && (m.State == core.MachineCreating || m.State == core.MachineBooting) {
			m.BootstrapUsedAt = at
			return cp(m), nil
		}
	}
	return nil, core.ErrNotFound
}

func (s *system) MachineByRunnerToken(_ context.Context, tokenHash []byte) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range (*Store)(s).mt().instances {
		if bytes.Equal(m.RunnerTokenHash, tokenHash) && !m.State.IsTerminal() {
			return cp(m), nil
		}
	}
	return nil, core.ErrNotFound
}

func (s *system) FindReusableHourlyMachine(_ context.Context, poolIDs []string, orgID string, at time.Time, minRemaining time.Duration) (*core.MachineInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	for _, m := range mt.instances {
		if m.BootstrapMode != core.BootstrapStandaloneRunner || m.ReusePolicy != core.ReuseSameOrgHourly || m.State != core.MachineReady || m.BoundOrgID != orgID {
			continue
		}
		if len(poolIDs) > 0 && !slices.Contains(poolIDs, m.PoolID) {
			continue
		}
		busy := false
		for _, l := range mt.leases {
			if l.MachineID == m.ID && l.ReleasedAt.IsZero() && l.ExpiresAt.After(at) {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		elapsed := max(at.Sub(m.CreatedAt), 0)
		if time.Hour-(elapsed%time.Hour) >= minRemaining {
			return cp(m), nil
		}
	}
	return nil, core.ErrNotFound
}

func (s *system) CreateMachineLease(_ context.Context, l *core.MachineLease) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt := (*Store)(s).mt()
	if l.ID == "" {
		l.ID = ids.New(ids.MachineLease)
	}
	mt.leases[l.ID] = cp(l)
	return nil
}

func (s *system) MachineLease(_ context.Context, id string) (*core.MachineLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := (*Store)(s).mt().leases[id]
	if !ok {
		return nil, notFound("machine lease", id)
	}
	return cp(l), nil
}

func (s *system) ReleaseMachineLease(_ context.Context, id, outcome string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := (*Store)(s).mt().leases[id]
	if !ok {
		return notFound("machine lease", id)
	}
	if l.ReleasedAt.IsZero() {
		l.ReleasedAt = at
		l.Outcome = outcome
	}
	return nil
}

func (s *system) ActiveLeasesByMachine(_ context.Context, machineID string, at time.Time) ([]core.MachineLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.MachineLease
	for _, l := range (*Store)(s).mt().leases {
		if l.MachineID == machineID && l.ReleasedAt.IsZero() && l.ExpiresAt.After(at) {
			out = append(out, *cp(l))
		}
	}
	return out, nil
}

func (s *system) ActiveLeasesByNode(_ context.Context, nodeID string, at time.Time) ([]core.MachineLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.MachineLease
	for _, l := range (*Store)(s).mt().leases {
		if l.NodeID == nodeID && l.ReleasedAt.IsZero() && l.ExpiresAt.After(at) {
			out = append(out, *cp(l))
		}
	}
	return out, nil
}

func (s *system) CountActiveLeasesByNode(ctx context.Context, nodeID string, at time.Time) (int, error) {
	list, err := s.ActiveLeasesByNode(ctx, nodeID, at)
	return len(list), err
}

func (s *system) ExpireStaleLeases(_ context.Context, at time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, l := range (*Store)(s).mt().leases {
		if l.ReleasedAt.IsZero() && !l.ExpiresAt.After(at) {
			l.ReleasedAt = at
			l.Outcome = "expired"
			n++
		}
	}
	return n, nil
}

// ---------- RunnerOrgStore & RunnerSystemStore ----------

func (o *orgStore) CreateRunnerProfile(_ context.Context, p *core.RunnerProfile) error {
	defer o.lock()()
	mt := o.s.mt()
	if p.ID == "" {
		p.ID = ids.New(ids.RunnerProfile)
	}
	p.OrgID = o.org
	mt.profiles[p.ID] = cp(p)
	return nil
}

func (o *orgStore) UpdateRunnerProfile(_ context.Context, p *core.RunnerProfile) error {
	defer o.lock()()
	mt := o.s.mt()
	cur, ok := mt.profiles[p.ID]
	if !ok || cur.OrgID != o.org {
		return notFound("runner profile", p.ID)
	}
	c := cp(p)
	c.OrgID = o.org
	mt.profiles[p.ID] = c
	return nil
}

func (o *orgStore) RunnerProfile(_ context.Context, id string) (*core.RunnerProfile, error) {
	defer o.lock()()
	p, ok := o.s.mt().profiles[id]
	if !ok || p.OrgID != o.org {
		return nil, notFound("runner profile", id)
	}
	return cp(p), nil
}

func (o *orgStore) ListRunnerProfiles(_ context.Context) ([]core.RunnerProfile, error) {
	defer o.lock()()
	var out []core.RunnerProfile
	for _, p := range o.s.mt().profiles {
		if p.OrgID == o.org {
			out = append(out, *cp(p))
		}
	}
	return out, nil
}

func (o *orgStore) DeleteRunnerProfile(_ context.Context, id string) error {
	defer o.lock()()
	mt := o.s.mt()
	p, ok := mt.profiles[id]
	if !ok || p.OrgID != o.org {
		return notFound("runner profile", id)
	}
	delete(mt.profiles, id)
	return nil
}

func (o *orgStore) CreateRunnerJob(_ context.Context, j *core.RunnerJob) error {
	defer o.lock()()
	mt := o.s.mt()
	if j.ID == "" {
		j.ID = ids.New(ids.RunnerJob)
	}
	j.OrgID = o.org
	mt.jobs[j.ID] = cp(j)
	return nil
}

func (o *orgStore) RunnerJob(_ context.Context, id string) (*core.RunnerJob, error) {
	defer o.lock()()
	j, ok := o.s.mt().jobs[id]
	if !ok || j.OrgID != o.org {
		return nil, notFound("runner job", id)
	}
	return cp(j), nil
}

func (o *orgStore) RunnerJobByGitHubID(_ context.Context, githubJobID int64) (*core.RunnerJob, error) {
	defer o.lock()()
	for _, j := range o.s.mt().jobs {
		if j.OrgID == o.org && j.GitHubJobID == githubJobID {
			return cp(j), nil
		}
	}
	return nil, core.ErrNotFound
}

func (o *orgStore) RunnerJobByLease(_ context.Context, leaseID string) (*core.RunnerJob, error) {
	defer o.lock()()
	for _, j := range o.s.mt().jobs {
		if leaseID != "" && j.OrgID == o.org && j.LeaseID == leaseID && !j.Status.IsTerminal() {
			return cp(j), nil
		}
	}
	return nil, core.ErrNotFound
}

func (o *orgStore) ListRunnerJobs(_ context.Context, status core.RunnerJobStatus, limit int) ([]core.RunnerJob, error) {
	defer o.lock()()
	var out []core.RunnerJob
	for _, j := range o.s.mt().jobs {
		if j.OrgID == o.org && (status == "" || j.Status == status) {
			out = append(out, *cp(j))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) UpdateRunnerJobState(_ context.Context, id string, upd store.RunnerJobUpdate) error {
	defer o.lock()()
	j, ok := o.s.mt().jobs[id]
	if !ok || j.OrgID != o.org {
		return notFound("runner job", id)
	}
	if j.Status.IsTerminal() {
		return fmt.Errorf("runner job %s is finished: %w", id, core.ErrConflict)
	}
	j.Status = upd.Status
	if upd.ExecutionMode != nil {
		j.ExecutionMode = *upd.ExecutionMode
	}
	if upd.TierUsed != nil {
		j.TierUsed = *upd.TierUsed
	}
	if upd.NodeID != nil {
		j.NodeID = *upd.NodeID
	}
	if upd.MachineID != nil {
		j.MachineID = *upd.MachineID
	}
	if upd.LeaseID != nil {
		j.LeaseID = *upd.LeaseID
	}
	if upd.ContainerID != nil {
		j.ContainerID = *upd.ContainerID
	}
	if upd.IsForkPR != nil {
		j.IsForkPR = *upd.IsForkPR
	}
	if upd.IsPR != nil {
		j.IsPR = *upd.IsPR
	}
	if upd.Error != nil {
		j.Error = *upd.Error
	}
	if upd.StartedAt != nil {
		j.StartedAt = *upd.StartedAt
	}
	if upd.FinishedAt != nil {
		j.FinishedAt = *upd.FinishedAt
	}
	if upd.BillableSeconds != nil {
		j.BillableSeconds = *upd.BillableSeconds
	}
	return nil
}

func (s *system) RunnerJobOrgByGitHubID(_ context.Context, githubJobID int64) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range (*Store)(s).mt().jobs {
		if j.GitHubJobID == githubJobID {
			return j.OrgID, j.ID, nil
		}
	}
	return "", "", core.ErrNotFound
}

func (s *system) RunnerJobOrgByID(_ context.Context, jobID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := (*Store)(s).mt().jobs[jobID]
	if !ok {
		return "", core.ErrNotFound
	}
	return j.OrgID, nil
}

func (s *system) ActiveRunnerJobs(_ context.Context, limit int) ([]core.RunnerJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.RunnerJob
	for _, j := range (*Store)(s).mt().jobs {
		if !j.Status.IsTerminal() {
			out = append(out, *cp(j))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *system) NextClaimableRunnerJob(_ context.Context, orgID, machineID string) (*core.RunnerJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range (*Store)(s).mt().jobs {
		if j.OrgID == orgID && j.MachineID == machineID && (j.Status == core.RunnerJobQueued || j.Status == core.RunnerJobProvisioning) {
			return cp(j), nil
		}
	}
	return nil, core.ErrNotFound
}

func (s *system) RunnerJobByMachineID(_ context.Context, machineID string) (*core.RunnerJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range (*Store)(s).mt().jobs {
		if j.MachineID == machineID && !j.Status.IsTerminal() {
			return cp(j), nil
		}
	}
	return nil, core.ErrNotFound
}
