package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/machines"
)

// ---------- Platform Admin: Cloud Providers ----------

func (s *server) listCloudProviders(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	list, err := s.d.Store.System().ListCloudProviders(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": list})
}

func (s *server) createCloudProvider(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	var req struct {
		Name              string                 `json:"name"`
		Kind              core.CloudProviderKind `json:"kind"`
		Config            json.RawMessage        `json:"config"`
		ConfigJSON        string                 `json:"config_json"`
		Credentials       string                 `json:"credentials"`
		MaxInstances      int                    `json:"max_instances"`
		MaxCreatesPerHour int                    `json:"max_creates_per_hour"`
		Enabled           *bool                  `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	cfgJSON := req.ConfigJSON
	if cfgJSON == "" && len(req.Config) > 0 {
		cfgJSON = string(req.Config)
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	p, err := s.d.Machines.CreateProvider(r.Context(), machines.CreateProviderInput{
		Name:              req.Name,
		Kind:              req.Kind,
		ConfigJSON:        cfgJSON,
		Credentials:       []byte(req.Credentials),
		MaxInstances:      req.MaxInstances,
		MaxCreatesPerHour: req.MaxCreatesPerHour,
		Enabled:           enabled,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "cloud_provider.create", "cloud_provider:"+p.ID, map[string]any{"name": p.Name, "kind": p.Kind})
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) patchCloudProvider(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "provider")
	var req struct {
		Name              *string         `json:"name"`
		Config            json.RawMessage `json:"config"`
		ConfigJSON        *string         `json:"config_json"`
		Credentials       *string         `json:"credentials"`
		MaxInstances      *int            `json:"max_instances"`
		MaxCreatesPerHour *int            `json:"max_creates_per_hour"`
		Enabled           *bool           `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	cfgPtr := req.ConfigJSON
	if cfgPtr == nil && len(req.Config) > 0 {
		str := string(req.Config)
		cfgPtr = &str
	}
	var creds []byte
	if req.Credentials != nil {
		creds = []byte(*req.Credentials)
	}
	p, err := s.d.Machines.UpdateProvider(r.Context(), id, machines.UpdateProviderInput{
		Name:              req.Name,
		ConfigJSON:        cfgPtr,
		Credentials:       creds,
		MaxInstances:      req.MaxInstances,
		MaxCreatesPerHour: req.MaxCreatesPerHour,
		Enabled:           req.Enabled,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "cloud_provider.update", "cloud_provider:"+p.ID, map[string]any{"enabled": p.Enabled, "max_instances": p.MaxInstances})
	writeJSON(w, http.StatusOK, p)
}

func (s *server) deleteCloudProvider(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "provider")
	if err := s.d.Machines.DeleteProvider(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "cloud_provider.delete", "cloud_provider:"+id, nil)
	noContent(w)
}

func (s *server) validateCloudProvider(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "provider")
	if err := s.d.Machines.ValidateProvider(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) listCloudProviderRegions(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "provider")
	regions, err := s.d.Machines.ListProviderRegions(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"regions": regions})
}

func (s *server) listCloudProviderInstanceTypes(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "provider")
	types, err := s.d.Machines.ListProviderInstanceTypes(r.Context(), id, r.URL.Query().Get("region"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instance_types": types})
}

// ---------- Platform Admin: Machine Pools ----------

func (s *server) listMachinePools(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	list, err := s.d.Store.System().ListMachinePools(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pools": list})
}

func (s *server) createMachinePool(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	var req struct {
		ProviderID         string                 `json:"provider_id"`
		Name               string                 `json:"name"`
		BootstrapMode      core.BootstrapMode     `json:"bootstrap_mode"`
		Roles              core.MachinePoolRoles  `json:"roles"`
		Region             string                 `json:"region"`
		Arch               string                 `json:"arch"`
		InstanceType       string                 `json:"instance_type"`
		ImageRef           string                 `json:"image_ref"`
		Spot               bool                   `json:"spot"`
		BillingUnit        core.BillingUnit       `json:"billing_unit"`
		CostTier           int                    `json:"cost_tier"`
		HourlyCostCents    int                    `json:"hourly_cost_cents"`
		MinInstances       int                    `json:"min_instances"`
		MaxInstances       int                    `json:"max_instances"`
		IdleTTLSeconds     int                    `json:"idle_ttl_seconds"`
		MaxLifetimeSeconds int                    `json:"max_lifetime_seconds"`
		BootTimeoutSeconds int                    `json:"boot_timeout_seconds"`
		ReusePolicy        core.ReusePolicy       `json:"reuse_policy"`
		ProviderConfigJSON string                 `json:"provider_config_json"`
		Enabled            *bool                  `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	p := core.MachinePool{
		ProviderID:         req.ProviderID,
		Name:               req.Name,
		BootstrapMode:      req.BootstrapMode,
		Roles:              req.Roles,
		Region:             req.Region,
		Arch:               req.Arch,
		InstanceType:       req.InstanceType,
		ImageRef:           req.ImageRef,
		Spot:               req.Spot,
		BillingUnit:        req.BillingUnit,
		CostTier:           req.CostTier,
		HourlyCostCents:    req.HourlyCostCents,
		MinInstances:       req.MinInstances,
		MaxInstances:       req.MaxInstances,
		IdleTTLSeconds:     req.IdleTTLSeconds,
		MaxLifetimeSeconds: req.MaxLifetimeSeconds,
		BootTimeoutSeconds: req.BootTimeoutSeconds,
		ReusePolicy:        req.ReusePolicy,
		ProviderConfigJSON: req.ProviderConfigJSON,
		Enabled:            enabled,
	}
	if err := s.d.Machines.CreatePool(r.Context(), &p); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine_pool.create", "machine_pool:"+p.ID, map[string]any{"name": p.Name, "mode": p.BootstrapMode, "max": p.MaxInstances})
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) patchMachinePool(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "pool")
	cur, err := s.d.Store.System().MachinePool(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Name               *string                `json:"name"`
		BootstrapMode      *core.BootstrapMode    `json:"bootstrap_mode"`
		Roles              *core.MachinePoolRoles `json:"roles"`
		Region             *string                `json:"region"`
		Arch               *string                `json:"arch"`
		InstanceType       *string                `json:"instance_type"`
		ImageRef           *string                `json:"image_ref"`
		Spot               *bool                  `json:"spot"`
		BillingUnit        *core.BillingUnit      `json:"billing_unit"`
		CostTier           *int                   `json:"cost_tier"`
		HourlyCostCents    *int                   `json:"hourly_cost_cents"`
		MinInstances       *int                   `json:"min_instances"`
		MaxInstances       *int                   `json:"max_instances"`
		IdleTTLSeconds     *int                   `json:"idle_ttl_seconds"`
		MaxLifetimeSeconds *int                   `json:"max_lifetime_seconds"`
		BootTimeoutSeconds *int                   `json:"boot_timeout_seconds"`
		ReusePolicy        *core.ReusePolicy      `json:"reuse_policy"`
		ProviderConfigJSON *string                `json:"provider_config_json"`
		Enabled            *bool                  `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Name != nil {
		cur.Name = *req.Name
	}
	if req.BootstrapMode != nil {
		cur.BootstrapMode = *req.BootstrapMode
	}
	if req.Roles != nil {
		cur.Roles = *req.Roles
	}
	if req.Region != nil {
		cur.Region = *req.Region
	}
	if req.Arch != nil {
		cur.Arch = *req.Arch
	}
	if req.InstanceType != nil {
		cur.InstanceType = *req.InstanceType
	}
	if req.ImageRef != nil {
		cur.ImageRef = *req.ImageRef
	}
	if req.Spot != nil {
		cur.Spot = *req.Spot
	}
	if req.BillingUnit != nil {
		cur.BillingUnit = *req.BillingUnit
	}
	if req.CostTier != nil {
		cur.CostTier = *req.CostTier
	}
	if req.HourlyCostCents != nil {
		cur.HourlyCostCents = *req.HourlyCostCents
	}
	if req.MinInstances != nil {
		cur.MinInstances = *req.MinInstances
	}
	if req.MaxInstances != nil {
		cur.MaxInstances = *req.MaxInstances
	}
	if req.IdleTTLSeconds != nil {
		cur.IdleTTLSeconds = *req.IdleTTLSeconds
	}
	if req.MaxLifetimeSeconds != nil {
		cur.MaxLifetimeSeconds = *req.MaxLifetimeSeconds
	}
	if req.BootTimeoutSeconds != nil {
		cur.BootTimeoutSeconds = *req.BootTimeoutSeconds
	}
	if req.ReusePolicy != nil {
		cur.ReusePolicy = *req.ReusePolicy
	}
	if req.ProviderConfigJSON != nil {
		cur.ProviderConfigJSON = *req.ProviderConfigJSON
	}
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	if err := s.d.Machines.UpdatePool(r.Context(), cur); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine_pool.update", "machine_pool:"+cur.ID, map[string]any{"enabled": cur.Enabled, "max": cur.MaxInstances})
	writeJSON(w, http.StatusOK, cur)
}

func (s *server) deleteMachinePool(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "pool")
	if err := s.d.Machines.DeletePool(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine_pool.delete", "machine_pool:"+id, nil)
	noContent(w)
}

// ---------- Platform Admin: Machines & Kill Switch ----------

func (s *server) listMachines(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	poolID := r.URL.Query().Get("pool_id")
	includeDeleted := r.URL.Query().Get("include_deleted") == "true"
	list, err := s.d.Store.System().ListMachines(r.Context(), poolID, includeDeleted)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"machines": list})
}

func (s *server) provisionMachine(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	var req struct {
		PoolID string `json:"pool_id"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	inst, err := s.d.Machines.ProvisionMachine(r.Context(), machines.ProvisionRequest{PoolID: req.PoolID})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine.provision", "machine:"+inst.ID, map[string]any{"pool_id": inst.PoolID})
	writeJSON(w, http.StatusCreated, inst)
}

func (s *server) drainMachine(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "machine")
	if err := s.d.Machines.DrainMachine(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine.drain", "machine:"+id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) deleteMachine(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	id := chi.URLParam(r, "machine")
	if err := s.d.Machines.DeleteMachine(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "machine.delete", "machine:"+id, nil)
	noContent(w)
}

func (s *server) getCloudKillSwitch(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	ks, err := s.d.Machines.KillSwitch(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ks)
}

func (s *server) putCloudKillSwitch(w http.ResponseWriter, r *http.Request) {
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	var req struct {
		Paused       bool   `json:"paused"`
		Reason       string `json:"reason"`
		TerminateAll bool   `json:"terminate_all"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ks, term, err := s.d.Machines.SetKillSwitch(r.Context(), req.Paused, req.Reason, s.user(r).ID, req.TerminateAll)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "cloud_compute.kill_switch", "platform:cloud_compute", map[string]any{"paused": ks.Paused, "terminated": term})
	writeJSON(w, http.StatusOK, map[string]any{"kill_switch": ks, "terminated_machines": term})
}

// ---------- Internal VM Bootstrap & Standalone Runner Callbacks ----------

func (s *server) exchangeMachineBootstrap(w http.ResponseWriter, r *http.Request) {
	if s.machineInternalIPs != nil && !s.machineInternalIPs.Allow("ip:"+s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many bootstrap requests; wait before retrying"})
		return
	}
	if s.d.Machines == nil {
		s.writeError(w, r, unavailable("cloud compute"))
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := decode(w, r, &req, 16<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.Machines.ExchangeBootstrapToken(r.Context(), req.Token)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func bearerFromHeader(r *http.Request) string {
	tok, _ := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	return strings.TrimSpace(tok)
}

func (s *server) claimStandaloneRunnerJob(w http.ResponseWriter, r *http.Request) {
	if s.machineInternalIPs != nil && !s.machineInternalIPs.Allow("ip:"+s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many runner claim requests; wait before retrying"})
		return
	}
	if s.d.Runners == nil {
		s.writeError(w, r, unavailable("github runners"))
		return
	}
	res, err := s.d.Runners.ClaimJobForMachine(r.Context(), bearerFromHeader(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) completeStandaloneRunnerJob(w http.ResponseWriter, r *http.Request) {
	if s.machineInternalIPs != nil && !s.machineInternalIPs.Allow("ip:"+s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many runner completion requests; wait before retrying"})
		return
	}
	if s.d.Runners == nil {
		s.writeError(w, r, unavailable("github runners"))
		return
	}
	var req struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
	}
	if err := decode(w, r, &req, 16<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Runners.CompleteJobFromMachine(r.Context(), bearerFromHeader(r), req.JobID, req.Status); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) serveRunnerCache(w http.ResponseWriter, r *http.Request) {
	if s.runnerCacheIPs != nil && !s.runnerCacheIPs.Allow("ip:"+s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many runner cache requests; wait before retrying"})
		return
	}
	if s.d.RunnerCache == nil {
		s.writeError(w, r, unavailable("runner cache"))
		return
	}
	http.StripPrefix(apiPrefix+"/internal/runner/cache", s.d.RunnerCache).ServeHTTP(w, r)
}

// ---------- Org-scoped: GitHub Actions Runner Profiles & Jobs ----------

func (s *server) listRunnerProfiles(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "org")
	list, err := s.d.Store.Org(orgID).ListRunnerProfiles(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": list})
}

func (s *server) createRunnerProfile(w http.ResponseWriter, r *http.Request) {
	if s.d.Runners == nil {
		s.writeError(w, r, unavailable("github runners"))
		return
	}
	orgID := chi.URLParam(r, "org")
	var req struct {
		Name             string                   `json:"name"`
		MatchLabels      []string                 `json:"match_labels"`
		PoolIDs          []string                 `json:"pool_ids"`
		ExecutionMode    core.RunnerExecutionMode `json:"execution_mode"`
		RequireDocker    bool                     `json:"require_docker"`
		Image            string                   `json:"image"`
		Arch             string                   `json:"arch"`
		CPUMilli         int                      `json:"cpu_milli"`
		MemoryMB         int                      `json:"memory_mb"`
		TimeoutMinutes   int                      `json:"timeout_minutes"`
		AllowPublicRepos bool                     `json:"allow_public_repos"`
		AllowForkPRs     bool                     `json:"allow_fork_prs"`
		CacheEnabled     *bool                    `json:"cache_enabled"`
		Enabled          *bool                    `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	cacheEnabled := true
	if req.CacheEnabled != nil {
		cacheEnabled = *req.CacheEnabled
	}
	p := core.RunnerProfile{
		Name:             req.Name,
		MatchLabels:      req.MatchLabels,
		PoolIDs:          req.PoolIDs,
		ExecutionMode:    req.ExecutionMode,
		RequireDocker:    req.RequireDocker,
		Image:            req.Image,
		Arch:             req.Arch,
		CPUMilli:         req.CPUMilli,
		MemoryMB:         req.MemoryMB,
		TimeoutMinutes:   req.TimeoutMinutes,
		AllowPublicRepos: req.AllowPublicRepos,
		AllowForkPRs:     req.AllowForkPRs,
		CacheEnabled:     cacheEnabled,
		Enabled:          enabled,
	}
	if err := s.d.Runners.CreateProfile(r.Context(), orgID, &p); err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = audit.Record(r.Context(), s.d.Store.Org(orgID), s.user(r).ID, "runner_profile.create", "runner_profile:"+p.ID, map[string]any{"name": p.Name, "mode": p.ExecutionMode})
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) patchRunnerProfile(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "org")
	id := chi.URLParam(r, "profile")
	cur, err := s.d.Store.Org(orgID).RunnerProfile(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Runners == nil {
		s.writeError(w, r, unavailable("github runners"))
		return
	}
	var req struct {
		Name             *string                   `json:"name"`
		MatchLabels      *[]string                 `json:"match_labels"`
		PoolIDs          *[]string                 `json:"pool_ids"`
		ExecutionMode    *core.RunnerExecutionMode `json:"execution_mode"`
		RequireDocker    *bool                     `json:"require_docker"`
		Image            *string                   `json:"image"`
		Arch             *string                   `json:"arch"`
		CPUMilli         *int                      `json:"cpu_milli"`
		MemoryMB         *int                      `json:"memory_mb"`
		TimeoutMinutes   *int                      `json:"timeout_minutes"`
		AllowPublicRepos *bool                     `json:"allow_public_repos"`
		AllowForkPRs     *bool                     `json:"allow_fork_prs"`
		CacheEnabled     *bool                     `json:"cache_enabled"`
		Enabled          *bool                     `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Name != nil {
		cur.Name = *req.Name
	}
	if req.MatchLabels != nil {
		cur.MatchLabels = *req.MatchLabels
	}
	if req.PoolIDs != nil {
		cur.PoolIDs = *req.PoolIDs
	}
	if req.ExecutionMode != nil {
		cur.ExecutionMode = *req.ExecutionMode
	}
	if req.RequireDocker != nil {
		cur.RequireDocker = *req.RequireDocker
	}
	if req.Image != nil {
		cur.Image = *req.Image
	}
	if req.Arch != nil {
		cur.Arch = *req.Arch
	}
	if req.CPUMilli != nil {
		cur.CPUMilli = *req.CPUMilli
	}
	if req.MemoryMB != nil {
		cur.MemoryMB = *req.MemoryMB
	}
	if req.TimeoutMinutes != nil {
		cur.TimeoutMinutes = *req.TimeoutMinutes
	}
	if req.AllowPublicRepos != nil {
		cur.AllowPublicRepos = *req.AllowPublicRepos
	}
	if req.AllowForkPRs != nil {
		cur.AllowForkPRs = *req.AllowForkPRs
	}
	if req.CacheEnabled != nil {
		cur.CacheEnabled = *req.CacheEnabled
	}
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	if err := s.d.Runners.UpdateProfile(r.Context(), orgID, cur); err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = audit.Record(r.Context(), s.d.Store.Org(orgID), s.user(r).ID, "runner_profile.update", "runner_profile:"+cur.ID, map[string]any{"enabled": cur.Enabled})
	writeJSON(w, http.StatusOK, cur)
}

func (s *server) deleteRunnerProfile(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "org")
	id := chi.URLParam(r, "profile")
	if err := s.d.Store.Org(orgID).DeleteRunnerProfile(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = audit.Record(r.Context(), s.d.Store.Org(orgID), s.user(r).ID, "runner_profile.delete", "runner_profile:"+id, nil)
	noContent(w)
}

func (s *server) listRunnerJobs(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "org")
	status := core.RunnerJobStatus(r.URL.Query().Get("status"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.d.Store.Org(orgID).ListRunnerJobs(r.Context(), status, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": list})
}

func (s *server) cancelRunnerJob(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "org")
	id := chi.URLParam(r, "job")
	if _, err := s.d.Store.Org(orgID).RunnerJob(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Runners == nil {
		s.writeError(w, r, unavailable("github runners"))
		return
	}
	if err := s.d.Runners.CancelJob(r.Context(), orgID, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = audit.Record(r.Context(), s.d.Store.Org(orgID), s.user(r).ID, "runner_job.cancel", "runner_job:"+id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
