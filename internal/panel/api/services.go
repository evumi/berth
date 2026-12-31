package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/placement"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// checkQuota verifies the org stays within its limits once svc exists (replacing the stored
// version on update). The rules live in internal/panel/quota (see quota.go in this package).
func (s *server) checkQuota(ctx context.Context, os store.OrgStore, svc *core.Service, _ bool) error {
	return quotaError(s.quotaChecker().CheckServices(ctx, s.quotaOrg(os), svc))
}

type envStatus struct {
	EnvironmentID    string            `json:"environment_id"`
	InternalHostname string            `json:"internal_hostname"`
	Name             string            `json:"name"`
	Kind             core.EnvKind      `json:"kind"`
	Status           core.DeployStatus `json:"status,omitempty"` // latest deployment's status, empty if never deployed
	DeploymentID     string            `json:"deployment_id,omitempty"`
	// AwaitingApproval: that deployment is queued but held by the release policy.
	AwaitingApproval bool   `json:"awaiting_approval,omitempty"`
	LiveID           string `json:"live_deployment_id,omitempty"`
	// UpdatedAt is when the latest deployment finished, or was created while still running.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// URL is https://<first custom domain>, else the generated hostname; empty without domains.
	URL string `json:"url,omitempty"`
	// RuntimeStatus reflects withdrawn instances without rewriting deployment history.
	RuntimeStatus string `json:"runtime_status,omitempty"`
	// Instances counts healthy instances still eligible for traffic.
	Instances int `json:"instances"`
	// LastFailure: the deployment standing for the service failed. Instances and
	// RuntimeStatus say whether something still serves.
	LastFailure      *deployFailure `json:"last_failure,omitempty"`
	StaticFileCount  int            `json:"static_file_count,omitempty"`
	StaticBundleSize int64          `json:"static_bundle_size,omitempty"`
	// IngressOutages: ingress nodes that right now have no usable backend for one of the
	// environment's hostnames while it has healthy instances. Visitors arriving through such a
	// node get the platform 503 page; the instances' own health checks run on their node and
	// do not see it. Ended outages are left to the edge_no_backend incident: listed here they
	// would follow every restart of the service itself.
	IngressOutages []ingressOutage `json:"ingress_outages,omitempty"`
}

type deployFailure struct {
	DeploymentID string    `json:"deployment_id"`
	At           time.Time `json:"at"`
	Reason       string    `json:"reason,omitempty"`
}

// maxFailureReason bounds, in runes, the text a listing repeats for every environment.
const maxFailureReason = 500

// setDeployment fills what comes from the deployment standing for the service.
func (st *envStatus) setDeployment(d *core.Deployment) {
	if d == nil {
		return
	}
	st.Status, st.DeploymentID, st.AwaitingApproval = d.Status, d.ID, d.AwaitingApproval
	at := d.CreatedAt
	if !d.FinishedAt.IsZero() {
		at = d.FinishedAt
	}
	at = at.UTC()
	st.UpdatedAt = &at
	if d.Status == core.DeployFailed {
		reason := d.Error
		if r := []rune(reason); len(r) > maxFailureReason {
			reason = string(r[:maxFailureReason]) + "…"
		}
		st.LastFailure = &deployFailure{DeploymentID: d.ID, At: at, Reason: reason}
	}
}

// setRuntime counts what serves the live deployment and sets runtime_status. ins are the
// environment's active instances of the service (after markGone), members its database cluster
// members.
func (st *envStatus) setRuntime(svc *core.Service, kind core.EnvKind, live *core.Deployment, ins []core.Instance, members []core.DBMember) {
	// A paused or sleeping Scale-to-Zero service runs nothing on purpose: not degraded.
	idle := svc.Paused || (svc.Sleeping && kind == core.EnvProduction)
	if databases.IsCluster(svc) && len(members) > 0 {
		// A failed rolling deployment leaves members of either version serving, so the
		// deployment does not matter. Proxies run no member and are not replicas.
		healthy := map[int]bool{}
		proxy := false
		for _, in := range ins {
			switch {
			case in.State != core.InstanceHealthy || in.HealthReason != "":
			case in.Member == databases.ProxyMember:
				proxy = proxy || in.Weight > 0
			default:
				healthy[in.Member] = true
			}
		}
		st.Instances = len(healthy)
		primary := slices.ContainsFunc(members, func(m core.DBMember) bool {
			return m.Role == core.DBPrimary && healthy[m.Ordinal]
		})
		// While it is not known who the primary is, writes are fenced or held at the proxies.
		pending := slices.ContainsFunc(members, func(m core.DBMember) bool { return m.PromotionPending })
		// Redis may be reached through the agents' forwarders and then has no proxies.
		kindOf := svc.Source.DatabaseKind
		needsProxy := kindOf == "postgres" || kindOf == "mysql"
		switch {
		case idle:
		case !primary || pending || (needsProxy && !proxy):
			st.RuntimeStatus = "unhealthy"
		case st.Instances < svc.ReplicasIn(kind):
			st.RuntimeStatus = "degraded"
		}
		return
	}
	// An instance with a health reason (runtime probe failing, restarts spent, stopped
	// outside Berth, its node gone) is not counted, and makes a background service degraded as well.
	failing := false
	for _, in := range ins {
		if in.DeploymentID != live.ID || in.State != core.InstanceHealthy {
			continue
		}
		if in.HealthReason != "" {
			failing = true
		} else if svc.Port == 0 || in.Weight > 0 {
			st.Instances++
		}
	}
	if (svc.Port > 0 || failing) && !idle && st.Instances < svc.ReplicasIn(kind) {
		st.RuntimeStatus = "degraded"
		if st.Instances == 0 {
			st.RuntimeStatus = "unhealthy"
		}
	}
}

// nodeGone is the health reason markGone gives; it is never stored.
const nodeGone = "node gone"

// markGone gives the instances of nodes that no longer serve a health reason, so that they do not
// count, as in the route tables: their rows stay healthy, because nobody is there to report
// otherwise.
func markGone(clock presence.Clock, nodes []core.Node, ins []core.Instance) []core.Instance {
	gone := map[string]bool{}
	for _, n := range nodes {
		gone[n.ID] = !clock.Serving(n)
	}
	ins = slices.Clone(ins)
	for i := range ins {
		if gone[ins[i].NodeID] {
			ins[i].HealthReason = nodeGone
		}
	}
	return ins
}

func (s *server) presence() presence.Clock {
	return presence.Clock{Now: s.now, Grace: s.d.NodeOfflineGrace}
}

type ingressOutage struct {
	NodeID    string     `json:"node_id"`
	NodeName  string     `json:"node_name"`
	Region    string     `json:"region"`
	Host      string     `json:"host"`
	Since     time.Time  `json:"since"`
	Until     *time.Time `json:"until,omitempty"` // absent: still without a backend
	Responses int64      `json:"responses"`       // 503 pages answered
	Backends  int        `json:"backends"`
	Reason    string     `json:"reason"` // connect | timeout | status
}

// ingressOutageMin hides the seconds a pool is empty while a deployment swaps containers.
const ingressOutageMin = 15 * time.Second

// ingressOutages indexes what the ingress nodes report by service and environment.
func (s *server) ingressOutages(ctx context.Context) map[svcEnv][]ingressOutage {
	if s.d.IngressOutages == nil {
		return nil
	}
	reported := s.d.IngressOutages()
	if len(reported) == 0 {
		return nil
	}
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return nil
	}
	now := s.now()
	out := map[svcEnv][]ingressOutage{}
	for _, o := range reported {
		if !o.Until.IsZero() || now.Sub(o.Since) < ingressOutageMin {
			continue
		}
		v := ingressOutage{NodeID: o.NodeID, NodeName: o.NodeID, Host: o.Host, Since: o.Since, Responses: o.Responses, Backends: o.Backends, Reason: o.Reason}
		if i := slices.IndexFunc(nodes, func(n core.Node) bool { return n.ID == o.NodeID }); i >= 0 {
			v.Region = nodes[i].Region
			if nodes[i].Name != "" {
				v.NodeName = nodes[i].Name
			}
		}
		k := svcEnv{o.ServiceID, o.EnvironmentID}
		out[k] = append(out[k], v)
	}
	return out
}

// withIngressOutages adds the outages of the environment's own hostnames. The host comes from
// a node's report, so it is shown only when it is one of this service's domains. An
// environment with no healthy instance is left alone: its status says so already.
func (st *envStatus) withIngressOutages(all []ingressOutage, doms []core.Domain) {
	if st.Instances == 0 {
		return
	}
	for _, o := range all {
		if slices.ContainsFunc(doms, func(d core.Domain) bool { return strings.EqualFold(d.Hostname, o.Host) }) {
			st.IngressOutages = append(st.IngressOutages, o)
		}
	}
}

type serviceView struct {
	core.Service
	// D2 marks the project's D2 database (Platform is not part of the service JSON): it alone
	// runs libSQL with replicas.
	D2           bool        `json:"d2,omitempty"`
	Environments []envStatus `json:"environments"`
}

// serviceOut is a single service as the API returns it.
type serviceOut struct {
	*core.Service
	D2 bool `json:"d2,omitempty"`
}

func outService(svc *core.Service) serviceOut {
	if svc.DeploymentRegions == nil { // Auto is [] on the wire, never null
		c := *svc
		c.DeploymentRegions = []string{}
		svc = &c
	}
	return serviceOut{Service: svc, D2: svc.Platform == core.PlatformD2}
}

func (s *server) listServices(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envs, err := os.Environments(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ps, err := loadProjectSummaries(ctx, os, s.d.Store.System(), p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ps.outages, ps.clock = s.ingressOutages(ctx), s.presence()
	out := make([]serviceView, 0, len(svcs))
	for _, svc := range svcs {
		v := serviceView{Service: svc, D2: svc.Platform == core.PlatformD2, Environments: []envStatus{}}
		v.DeploymentRegions = nonNil(v.DeploymentRegions)
		for _, e := range envs {
			if e.Status == core.EnvDeleted {
				continue
			}
			st, err := ps.summary(ctx, &svc, &e)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			v.Environments = append(v.Environments, st)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, items(out))
}

type svcEnv struct{ svc, env string }

// projectSummaries holds what envSummary reads per service and environment, loaded for the
// whole project in a few queries: a listing with many previews would otherwise make several
// queries per pair.
type projectSummaries struct {
	sys      store.SystemStore
	latest   map[svcEnv]*core.Deployment
	live     map[svcEnv]*core.Deployment
	active   map[svcEnv][]core.Instance // ServiceInstances
	members  map[svcEnv][]core.DBMember
	domains  map[svcEnv][]core.Domain
	nodes    []core.Node
	nodesSet bool
	outages  map[svcEnv][]ingressOutage // server.ingressOutages; nil: none
	clock    presence.Clock
}

func loadProjectSummaries(ctx context.Context, os store.OrgStore, sys store.SystemStore, projectID string) (*projectSummaries, error) {
	latest, err := os.ProjectLatestDeployments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	live, err := os.ProjectLiveDeployments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ins, err := os.ProjectServiceInstances(ctx, projectID)
	if err != nil {
		return nil, err
	}
	doms, err := os.ProjectDomains(ctx, projectID)
	if err != nil {
		return nil, err
	}
	members, err := os.ProjectDBMembers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ps := indexSummaries(sys, latest, live, ins, doms)
	for _, m := range members {
		k := svcEnv{m.ServiceID, m.EnvironmentID}
		ps.members[k] = append(ps.members[k], m)
	}
	return ps, nil
}

func indexSummaries(sys store.SystemStore, latest, live []core.Deployment, ins []core.Instance, doms []core.Domain) *projectSummaries {
	ps := &projectSummaries{sys: sys, latest: map[svcEnv]*core.Deployment{}, live: map[svcEnv]*core.Deployment{},
		active: map[svcEnv][]core.Instance{}, members: map[svcEnv][]core.DBMember{}, domains: map[svcEnv][]core.Domain{}}
	for i := range latest {
		ps.latest[svcEnv{latest[i].ServiceID, latest[i].EnvironmentID}] = &latest[i]
	}
	for i := range live {
		ps.live[svcEnv{live[i].ServiceID, live[i].EnvironmentID}] = &live[i]
	}
	for _, in := range ins {
		k := svcEnv{in.ServiceID, in.EnvironmentID}
		ps.active[k] = append(ps.active[k], in)
	}
	for _, d := range doms {
		k := svcEnv{d.ServiceID, d.EnvironmentID}
		ps.domains[k] = append(ps.domains[k], d)
	}
	return ps
}

// statusDeployment is the deployment whose status stands for the service in an environment:
// the latest one, except that a scale never stands for it (it changes no version and ends
// superseded), so the live deployment does while a scale is the latest.
func statusDeployment(latest, live *core.Deployment) *core.Deployment {
	if latest != nil && latest.Trigger == core.TriggerScale && live != nil {
		return live
	}
	return latest
}

// summary is envSummary from the preloaded rows; keep the two in step.
func (ps *projectSummaries) summary(ctx context.Context, svc *core.Service, e *core.Environment) (envStatus, error) {
	k := svcEnv{svc.ID, e.ID}
	host, err := ps.hostname(ctx, svc, e)
	if err != nil {
		return envStatus{}, err
	}
	st := envStatus{EnvironmentID: e.ID, InternalHostname: host, Name: e.Name, Kind: e.Kind}
	st.setDeployment(statusDeployment(ps.latest[k], ps.live[k]))
	if live := ps.live[k]; live != nil {
		st.LiveID = live.ID
		st.StaticFileCount, st.StaticBundleSize = live.StaticFileCount, live.StaticBundleSize
		ins := ps.active[k]
		if len(ins) > 0 {
			nodes, err := ps.nodeList(ctx)
			if err != nil {
				return envStatus{}, err
			}
			ins = markGone(ps.clock, nodes, ins)
		}
		st.setRuntime(svc, e.Kind, live, ins, ps.members[k])
	}
	for _, d := range ps.domains[k] {
		if !d.Generated {
			st.URL = "https://" + d.Hostname
			break
		}
		if st.URL == "" {
			st.URL = "https://" + d.Hostname
		}
	}
	st.withIngressOutages(ps.outages[k], ps.domains[k])
	return st, nil
}

func (ps *projectSummaries) nodeList(ctx context.Context) ([]core.Node, error) {
	if !ps.nodesSet {
		nodes, err := ps.sys.ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		ps.nodes, ps.nodesSet = nodes, true
	}
	return ps.nodes, nil
}

// hostname is serviceaddress.Hostname over the preloaded instances.
func (ps *projectSummaries) hostname(ctx context.Context, svc *core.Service, env *core.Environment) (string, error) {
	return serviceaddress.Choose(svc, env, func() ([]core.Node, error) { return ps.nodeList(ctx) }, func() ([]core.Instance, error) { return ps.active[svcEnv{svc.ID, env.ID}], nil })
}

func (s *server) envSummary(ctx context.Context, os store.OrgStore, svc *core.Service, e *core.Environment) (envStatus, error) {
	host, err := serviceaddress.Hostname(ctx, os, s.d.Store.System(), svc.ID, e)
	if err != nil {
		return envStatus{}, err
	}
	st := envStatus{EnvironmentID: e.ID, InternalHostname: host, Name: e.Name, Kind: e.Kind}
	ds, err := os.Deployments(ctx, svc.ID, e.ID, 1)
	if err != nil {
		return st, err
	}
	live, err := os.LiveDeployment(ctx, svc.ID, e.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return st, err
	}
	var latest *core.Deployment
	if len(ds) > 0 {
		latest = &ds[0]
	}
	if err != nil {
		live = nil
	}
	st.setDeployment(statusDeployment(latest, live))
	if live != nil {
		st.LiveID = live.ID
		st.StaticFileCount, st.StaticBundleSize = live.StaticFileCount, live.StaticBundleSize
		ins, err := os.ServiceInstances(ctx, svc.ID, e.ID)
		if err != nil {
			return st, err
		}
		var members []core.DBMember
		if databases.IsCluster(svc) {
			if members, err = os.DBMembers(ctx, svc.ID, e.ID); err != nil {
				return st, err
			}
		}
		if len(ins) > 0 {
			nodes, err := s.d.Store.System().ListNodes(ctx)
			if err != nil {
				return st, err
			}
			ins = markGone(s.presence(), nodes, ins)
		}
		st.setRuntime(svc, e.Kind, live, ins, members)
	}
	doms, err := os.Domains(ctx, svc.ID, e.ID)
	if err != nil {
		return st, err
	}
	for _, d := range doms {
		if !d.Generated {
			st.URL = "https://" + d.Hostname
			break
		}
		if st.URL == "" {
			st.URL = "https://" + d.Hostname
		}
	}
	st.withIngressOutages(s.ingressOutages(ctx)[svcEnv{svc.ID, e.ID}], doms)
	return st, nil
}

func (s *server) createService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var input struct {
		core.Service
		Public *bool `json:"public"`
	}
	if err := decode(w, r, &input, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	svc := input.Service
	svc.Public = svc.Kind == core.ServiceKindStatic
	if input.Public != nil {
		svc.Public = *input.Public
	}
	// Server-owned fields are never taken from the client. GitHubRepoID is accepted only for a
	// repository of the org's GitHub App installations (checked against GitHub), so a service
	// cannot subscribe to someone else's repository.
	svc.ID, svc.OrgID, svc.ProjectID, svc.CreatedAt = "", os.OrgID(), p.ID, s.now()
	svc.Integration = "" // set by templates or an owner, never by this request
	svc.Paused, svc.PausedAt = false, time.Time{}
	svc.Sleeping, svc.SleepingAt, svc.LastActiveAt = false, time.Time{}, time.Time{}
	if svc.Source.Type == core.SourceWorker {
		s.writeError(w, r, invalid("source.type", "create a Worker through the project's worker endpoint"))
		return
	}
	if err := s.checkGitHubRepo(ctx, os, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	afterGit, err := s.checkGitConnRepo(ctx, os, &svc, nil)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svc.Slug = slugify(svc.Name)
	svc.OwnerServiceID = ""
	svc.Defaults()
	if err := s.validateArtifact(ctx, os, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.normalize(&svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkDemoService(r, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := checkMembers(nil, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if svc.DeploymentRegions, err = s.normalizeRegions(ctx, nil, svc.DeploymentRegions); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkBuildChange(ctx, os, nil, &svc, membership(r).Role); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.validateServiceOTelScripts(ctx, r, os, p.ID, nil, svc.OTel); err != nil {
		s.writeError(w, r, err)
		return
	}
	if svc.Kind == core.ServiceKindStatic && svc.Static != nil && svc.Static.StorageBackend == core.StaticStorageInternalS3 {
		// Pre-check quota and slug uniqueness before side-effecting VaultS3 provisioning.
		if err := s.checkQuota(ctx, os, &svc, true); err != nil {
			s.writeError(w, r, err)
			return
		}
		if existing, lerr := os.Services(ctx, p.ID); lerr == nil {
			for _, ex := range existing {
				if ex.Slug == svc.Slug {
					s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "a service with this name already exists in the project", Field: "name"})
					return
				}
			}
		}
		if err := s.prepareServiceStaticStorage(r, os, p.ID, svc.Static); err != nil {
			s.writeError(w, r, err)
			return
		}
		svc.Static.AutoEnableStorage = false
	}
	unlock := lockQuota(os.OrgID()) // check + insert are atomic per org
	if err := s.checkQuota(ctx, os, &svc, true); err != nil {
		unlock()
		s.writeError(w, r, err)
		return
	}
	if err := checkVolumeShares(ctx, os, &svc); err != nil {
		unlock()
		s.writeError(w, r, err)
		return
	}
	if svc.Kind == core.ServiceKindStatic && svc.Public {
		err = s.d.Store.Tx(ctx, func(tx store.Store) error {
			scoped := tx.Org(os.OrgID())
			if err := scoped.CreateService(ctx, &svc); err != nil {
				return err
			}
			env, err := resolveStaticUploadEnv(ctx, s, scoped, &svc, "")
			if err != nil {
				return err
			}
			_, err = s.ensureGeneratedDomain(ctx, scoped, &svc, env)
			return err
		})
	} else {
		err = os.CreateService(ctx, &svc)
	}
	unlock()
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = &Error{Status: http.StatusConflict, Code: codeConflict, Message: "a service with this name already exists in the project", Field: "name"}
		}
		s.writeError(w, r, err)
		return
	}
	if s.d.OTel != nil && svc.OTel != nil {
		s.d.OTel.NotifyConfigChanged()
	}
	afterGit()
	if svc.Kind == core.ServiceKindStatic && svc.Public {
		s.scheduleStaticAnalytics(r, &svc)
		s.routesChanged(ctx)
	}
	s.audit(r, os, "service.create", "service:"+svc.ID, map[string]any{"name": svc.Name, "project_id": p.ID})
	writeJSON(w, http.StatusCreated, outService(&svc))
}

func (s *server) getService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, outService(svc))
}

// patchService merges the JSON body onto the stored service (fields absent from the body keep
// their value; arrays are replaced), then re-validates. It does not deploy.
func (s *server) patchService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	cur, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, defaultBodyLimit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	next := *cur
	next.Command = append([]string(nil), cur.Command...)
	next.Entrypoint = append([]string(nil), cur.Entrypoint...)
	next.Health.Command = append([]string(nil), cur.Health.Command...)
	next.Volumes = append([]core.Volume(nil), cur.Volumes...)
	next.ExtraPorts = slices.Clone(cur.ExtraPorts)
	next.DuckDB = duckdb.Clone(cur.DuckDB)
	// decoding into a slice reuses its backing array, which would rewrite cur's list
	next.DeploymentRegions = slices.Clone(cur.DeploymentRegions)
	if cur.Autoscale != nil { // decoded into: never share cur's
		a := *cur.Autoscale
		next.Autoscale = &a
	}
	if cur.ScaleToZero != nil {
		z := *cur.ScaleToZero
		next.ScaleToZero = &z
	}
	next.OTel = cloneServiceOTel(cur.OTel)
	if cur.Build.Actions != nil { // decoded into: never share cur's
		a := *cur.Build.Actions
		a.RunsOn.Labels = append([]string(nil), a.RunsOn.Labels...)
		next.Build.Actions = &a
	}
	if cur.Static != nil { // decoded into: never share cur's
		st := *cur.Static
		if st.AutoEvumi != nil {
			st.AutoEvumi = new(*st.AutoEvumi)
		}
		if st.ExpiresAt != nil {
			at := *st.ExpiresAt
			st.ExpiresAt = &at
		}
		st.BuildCommand = append([]string(nil), cur.Static.BuildCommand...)
		st.Redirects = append([]core.StaticRedirect(nil), cur.Static.Redirects...)
		st.Headers = append([]core.StaticHeader(nil), cur.Static.Headers...)
		next.Static = &st
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&next); err != nil {
		s.writeError(w, r, invalid("", "malformed JSON body"))
		return
	}
	// The integration mark gates enrollment, so only templates or an owner may set it.
	next.Integration = cur.Integration
	// autoscale is replaced as a whole (null turns it off), never merged field by field: a
	// target left out of the body is a target removed.
	var scaleProbe struct {
		Autoscale   json.RawMessage `json:"autoscale"`
		ScaleToZero json.RawMessage `json:"scale_to_zero"`
	}
	if json.Unmarshal(body, &scaleProbe) == nil && scaleProbe.Autoscale != nil {
		next.Autoscale = nil
		if string(bytes.TrimSpace(scaleProbe.Autoscale)) != "null" {
			var a core.Autoscale
			if err := json.Unmarshal(scaleProbe.Autoscale, &a); err != nil {
				s.writeError(w, r, invalid("autoscale", "malformed autoscale setting"))
				return
			}
			next.Autoscale = &a
		}
	}
	if json.Unmarshal(body, &scaleProbe) == nil && scaleProbe.ScaleToZero != nil {
		raw := bytes.TrimSpace(scaleProbe.ScaleToZero)
		if string(raw) == "null" {
			next.ScaleToZero = nil
		} else {
			if len(raw) == 0 || raw[0] != '{' {
				s.writeError(w, r, invalid("scale_to_zero", "scale_to_zero must be a JSON object or null"))
				return
			}
			// Partially merge onto stored scale_to_zero with strict unknown-field checking so
			// CLI partial flags (e.g. --scale-to-zero-idle-minutes) preserve enabled/timeouts.
			base := &core.ScaleToZero{}
			if cur.ScaleToZero != nil {
				cp := *cur.ScaleToZero
				base = &cp
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(base); err != nil {
				if strings.HasPrefix(err.Error(), "json: unknown field ") {
					s.writeError(w, r, invalid("scale_to_zero", "unknown field "+strings.TrimPrefix(err.Error(), "json: unknown field ")))
					return
				}
				s.writeError(w, r, invalid("scale_to_zero", "malformed scale_to_zero setting"))
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				s.writeError(w, r, invalid("scale_to_zero", "malformed scale_to_zero setting"))
				return
			}
			next.ScaleToZero = base
		}
	}
	// While autoscaling is on the replica count is the autoscaler's: a settings form that
	// sends the count it loaded must not undo a scale that happened since.
	if cur.Autoscale != nil && next.Autoscale != nil {
		next.Replicas = cur.Replicas
	}
	// otel is partially merged onto the stored setting (null clears it) with strict
	// unknown-field checking on the otel object; normalization runs in normalize().
	var otelProbe struct {
		OTel json.RawMessage `json:"otel"`
	}
	if json.Unmarshal(body, &otelProbe) == nil && otelProbe.OTel != nil {
		raw := bytes.TrimSpace(otelProbe.OTel)
		if string(raw) == "null" {
			next.OTel = nil
		} else {
			if len(raw) == 0 || raw[0] != '{' {
				s.writeError(w, r, invalid("otel", "otel must be a JSON object or null"))
				return
			}
			base := cloneServiceOTel(cur.OTel)
			if base == nil {
				base = &core.ServiceOTel{}
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(base); err != nil {
				if strings.HasPrefix(err.Error(), "json: unknown field ") {
					s.writeError(w, r, invalid("otel", "unknown field "+strings.TrimPrefix(err.Error(), "json: unknown field ")))
					return
				}
				s.writeError(w, r, invalid("otel", "malformed otel setting"))
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				s.writeError(w, r, invalid("otel", "malformed otel setting"))
				return
			}
			next.OTel = base
		}
	}
	// A source type change replaces the source instead of merging stale fields.
	var probe struct {
		Source *core.Source `json:"source"`
	}
	_ = json.Unmarshal(body, &probe)
	if probe.Source != nil && probe.Source.Type != "" && probe.Source.Type != cur.Source.Type {
		next.Source = *probe.Source
	}
	next.ID, next.OrgID, next.ProjectID, next.CreatedAt, next.Slug = cur.ID, cur.OrgID, cur.ProjectID, cur.CreatedAt, cur.Slug
	// The pause is set by its own endpoints only (pause.go); the store ignores it here, so the
	// response must not echo one from the body either.
	next.Paused, next.PausedAt = cur.Paused, cur.PausedAt
	next.Sleeping, next.SleepingAt, next.LastActiveAt = cur.Sleeping, cur.SleepingAt, cur.LastActiveAt
	if (cur.Source.Type == core.SourceWorker) != (next.Source.Type == core.SourceWorker) {
		s.writeError(w, r, invalid("source.type", "Worker service type cannot be changed"))
		return
	}
	// The mode and its storage are fixed: an editor snapshot never becomes a Git app or back, and
	// a Git app keeps its repository (branch and subdir may change).
	if cur.Source.Type == core.SourceWorker && (cur.Source.WorkerApp() != next.Source.WorkerApp() || next.Source.WorkerApp() && next.Source.RepoURL != cur.Source.RepoURL) {
		s.writeError(w, r, invalid("source", "a Worker's source mode and repository cannot be changed"))
		return
	}
	if cur.Source.Type == core.SourceWorker && (next.Stateful != cur.Stateful || !slices.Equal(next.Volumes, cur.Volumes)) {
		// Workers keep no local data; one created before they ran volume-free may only drop the
		// /data volume it still carries, never gain one.
		if !cur.Stateful || len(cur.Volumes) == 0 || next.Stateful || len(next.Volumes) != 0 {
			s.writeError(w, r, invalid("volumes", "Workers run without volumes"))
			return
		}
	}
	// A database is a database for life: its credential variables can be revealed (AGENTS.md
	// rule 3), so an app must never become one (its own secrets would become revealable), and a
	// database never becomes an app or another engine (its data volume belongs to its engine).
	if (cur.Source.Type == core.SourceDatabase) != (next.Source.Type == core.SourceDatabase) {
		s.writeError(w, r, invalid("source.type", "a service cannot be turned into a database, or a database into another kind of service: create a new service instead"))
		return
	}
	if cur.Source.Type == core.SourceDatabase && next.Source.DatabaseKind != cur.Source.DatabaseKind {
		s.writeError(w, r, invalid("source.database_kind", "the engine of a database cannot be changed: create a new database instead"))
		return
	}
	next.Source.GitHubRepoID = cur.Source.GitHubRepoID
	afterGit, err := s.checkGitConnRepo(ctx, os, &next, cur)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	next.Source.DatabaseDataDir = cur.Source.DatabaseDataDir // server-owned (databases.Manager.Create)
	// The repository of a GitHub App service is its repository id; its URL is GitHub's. A
	// different URL would send the installation token elsewhere, so it is refused (create a
	// new service, or disconnect the repository, to change it).
	if cur.Source.GitHubRepoID != 0 && next.Source.GitConnectionID == "" && next.Source.Type == core.SourceGit && next.Source.RepoURL != cur.Source.RepoURL &&
		!github.SameRepoURL(next.Source.RepoURL, cur.Source.RepoURL) {
		s.writeError(w, r, invalid("source.repo_url", "this service is connected to a GitHub repository through the GitHub App; its repository URL cannot be changed"))
		return
	}
	if cur.Source.GitHubRepoID != 0 && next.Source.GitConnectionID == "" && next.Source.Type == core.SourceGit {
		next.Source.RepoURL = cur.Source.RepoURL // GitHub's spelling
	}
	overlapTransition(cur, &next, body)
	next.Defaults()
	if err := s.validateArtifact(ctx, os, &next); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.normalize(&next); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkDemoService(r, &next); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := checkMembers(cur, &next); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := checkKindChange(ctx, os, cur, &next); err != nil {
		s.writeError(w, r, err)
		return
	}
	if pubPorts, err := os.ServicePublicPorts(ctx, cur.ID); err != nil {
		s.writeError(w, r, err)
		return
	} else if len(pubPorts) > 0 {
		if next.Kind == core.ServiceGRPC {
			s.writeError(w, r, invalid("kind", "remove public TCP/UDP ports before changing this service to gRPC"))
			return
		}
		if next.Kind == core.ServiceKindStatic {
			s.writeError(w, r, invalid("kind", "remove public TCP/UDP ports before changing this service to a static site"))
			return
		}
		if err := directPortExtraConflict("extra_ports", &next, pubPorts); err != nil {
			s.writeError(w, r, err)
			return
		}
		if dbexternal.HasDirectPorts(pubPorts) {
			if next.Replicas > 1 {
				s.writeError(w, r, invalid("replicas", "services with direct public ports require replicas = 1; switch ports to forwarded mode first"))
				return
			}
			if next.Autoscale != nil {
				s.writeError(w, r, invalid("autoscale", "services with direct public ports cannot use autoscaling; switch ports to forwarded mode first"))
				return
			}
		}
	}
	if err := databases.CheckChange(cur, &next); err != nil {
		s.writeError(w, r, databaseFieldError(err))
		return
	}
	if next.DeploymentRegions, err = s.normalizeRegions(ctx, cur.DeploymentRegions, next.DeploymentRegions); err != nil {
		s.writeError(w, r, err)
		return
	}
	regionsChanged := !slices.Equal(cur.DeploymentRegions, next.DeploymentRegions)
	if regionsChanged {
		// A list that would leave node-local data outside is refused before anything is saved;
		// the service as it will be saved decides (volumes, replicas and engine included).
		p, err := placement.Evaluate(ctx, s.placementDeps(s.d.Store, os), &next, next.DeploymentRegions, "")
		if err == nil {
			err = p.Refuse()
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	var confirm struct {
		Migrated bool `json:"confirm_migrated"`
	}
	_ = json.Unmarshal(body, &confirm)
	// Moving to lease-v1 moves the data to the bucket; the caller confirms it is already there
	// (the app migrated it, or it was in this bucket and prefix before).
	leaseUpgrade := confirm.Migrated && duckdb.LeaseUpgrade(cur.DuckDB, next.DuckDB)
	if !leaseUpgrade && (duckdb.Locked(cur.DuckDB, next.DuckDB) || duckdb.VolumeChanged(cur, &next)) {
		deployed, err := hasDeployments(ctx, os, cur)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if deployed {
			s.writeError(w, r, invalid("duckdb", "the service has deployed, so its DuckDB volume, mount path, storage, bucket, endpoint and prefix are fixed: a change would open an empty database"))
			return
		}
	}
	if cur.DuckDB == nil && next.DuckDB != nil {
		if err := s.checkDuckDBAdded(ctx, os, cur, &next); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if err := s.checkBuildChange(ctx, os, cur, &next, membership(r).Role); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.validateServiceOTelScripts(ctx, r, os, cur.ProjectID, cur.OTel, next.OTel); err != nil {
		s.writeError(w, r, err)
		return
	}
	if next.Kind == core.ServiceKindStatic && next.Static != nil && next.Static.StorageBackend == core.StaticStorageInternalS3 {
		changed := cur.Static == nil ||
			cur.Static.StorageBackend != next.Static.StorageBackend ||
			cur.Static.StorageBucket != next.Static.StorageBucket ||
			next.Static.AutoEnableStorage
		if changed {
			if err := s.prepareServiceStaticStorage(r, os, cur.ProjectID, next.Static); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		next.Static.AutoEnableStorage = false
	}
	// The check compares against the stored version, so it and the write are one step per
	// org: two concurrent edits cannot both pass against the same totals.
	unlock := lockQuota(os.OrgID())
	// Everything above validated cur; a write under the lock since (adoption, an upgrade step,
	// another edit) would otherwise be undone by this merge.
	if again, lerr := os.Service(ctx, cur.ID); lerr != nil {
		err = lerr
	} else if !reflect.DeepEqual(again, cur) {
		err = conflict("the service changed while this edit was prepared; reload it and try again")
	}
	if err == nil {
		err = s.checkQuota(ctx, os, &next, false)
	}
	if err == nil {
		// Under the per-org lock, so an owner and a follower edited at once are judged one
		// after the other.
		err = checkVolumeShares(ctx, os, &next)
	}
	if err == nil && !slices.Equal(cur.Volumes, next.Volumes) && len(next.Volumes) > 0 {
		// Serialized under the per-org lock with putServiceFile so a new volume and a new
		// config file cannot race into overlapping paths.
		err = checkServiceFileVolumeOverlap(ctx, os, &next)
	}
	if err == nil {
		err = os.UpdateService(ctx, &next)
	}
	unlock()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var meta map[string]any
	changes := map[string]any{}
	if next.VolumeOverlap != cur.VolumeOverlap {
		// a data-safety setting: say who turned it on or off (same shape as org.update)
		changes["volume_overlap"] = map[string]any{"old": cur.VolumeOverlap, "new": next.VolumeOverlap}
	}
	// where code runs and whether pushes reach production: recorded like volume_overlap
	if !sameBuild(cur.Build, next.Build) {
		changes["build"] = map[string]any{"old": cur.Build, "new": next.Build}
	}
	if !reflect.DeepEqual(next.DuckDB, cur.DuckDB) {
		// where the database lives and who may write it
		changes["duckdb"] = map[string]any{"old": cur.DuckDB, "new": next.DuckDB, "confirm_migrated": leaseUpgrade}
	}
	if next.InstanceAddressing != cur.InstanceAddressing {
		changes["instance_addressing"] = map[string]any{"old": cur.InstanceAddressing, "new": next.InstanceAddressing}
	}
	if regionsChanged {
		changes["deployment_regions"] = map[string]any{"old": nonNil(cur.DeploymentRegions), "new": next.DeploymentRegions}
	}
	if next.Kind != cur.Kind {
		changes["kind"] = map[string]any{"old": cur.Kind, "new": next.Kind}
	}
	if next.ProductionDeploy != cur.ProductionDeploy {
		changes["production_deploy"] = map[string]any{"old": cur.ProductionDeploy, "new": next.ProductionDeploy}
	}
	if !reflect.DeepEqual(next.OTel, cur.OTel) {
		changes["otel"] = map[string]any{"old": cur.OTel != nil, "new": next.OTel != nil}
		if s.d.OTel != nil {
			s.d.OTel.NotifyConfigChanged()
		}
	}
	if len(changes) > 0 {
		meta = map[string]any{"changes": changes}
	}
	afterGit()
	// Handle Scale-to-Zero state transitions safely:
	// - Newly enabled: seed last_active_at so an existing running service gets a full idle window.
	// - Disabled (or made ineligible) while sleeping: clear sleeping_at, refresh routes, and wake
	//   if still public and unpaused so the service is never stranded sleeping or routed to panel UI.
	s2zWasActive := cur.ScaleToZeroActive()
	s2zNowActive := next.ScaleToZeroActive()
	if !s2zWasActive && s2zNowActive {
		now := s.now()
		_ = os.UpdateServiceLastActive(ctx, next.ID, now)
		next.LastActiveAt = now
	}
	if cur.Sleeping && !s2zNowActive {
		_ = os.SetServiceSleeping(ctx, next.ID, time.Time{})
		next.Sleeping, next.SleepingAt = false, time.Time{}
		s.routesChanged(ctx)
		if next.Public && !next.Paused {
			if sleeper, ok := s.d.Pauser.(serviceSleeper); ok && sleeper != nil {
				if woken, _, werr := sleeper.WakeService(ctx, os.OrgID(), next.ID, s.user(r).ID); werr == nil && woken != nil {
					next = *woken
				}
			}
		}
	} else if s2zWasActive != s2zNowActive || next.Public != cur.Public {
		s.routesChanged(ctx)
	}
	if (next.Kind == core.ServiceKindStatic || cur.Kind == core.ServiceKindStatic) &&
		(next.Public != cur.Public || next.Kind != cur.Kind || !reflect.DeepEqual(next.Static, cur.Static)) {
		s.routesChanged(ctx)
	}
	if next.Kind == core.ServiceKindStatic && (cur.Kind != next.Kind || cur.Public != next.Public || staticAnalyticsChanged(cur.Static, next.Static)) {
		s.scheduleStaticAnalytics(r, &next)
	}
	s.audit(r, os, "service.update", "service:"+next.ID, meta)
	writeJSON(w, http.StatusOK, outService(&next))
}

func staticAnalyticsChanged(before, after *core.StaticConfig) bool {
	if before == nil || after == nil {
		return before != after
	}
	return !reflect.DeepEqual(before.AutoEvumi, after.AutoEvumi) || !reflect.DeepEqual(before.ExpiresAt, after.ExpiresAt)
}

func cloneServiceOTel(in *core.ServiceOTel) *core.ServiceOTel {
	if in == nil {
		return nil
	}
	out := *in
	if in.TracesSamplerRatio != nil {
		v := *in.TracesSamplerRatio
		out.TracesSamplerRatio = &v
	}
	if in.StoreNormalRatio != nil {
		v := *in.StoreNormalRatio
		out.StoreNormalRatio = &v
	}
	out.Signals = slices.Clone(in.Signals)
	out.BrowserAllowedOrigins = slices.Clone(in.BrowserAllowedOrigins)
	return &out
}

func otelScripts(o *core.ServiceOTel) (sampling, alert, errorGroup string) {
	if o == nil {
		return "", "", ""
	}
	return o.SamplingScript, o.AlertScript, o.ErrorGroupScript
}

// validateServiceOTelScripts enforces that only organization owners (with org:admin on bearer
// tokens) can set, change or clear OTel script references, and that every non-empty script
// reference names a saved ScriptVersion of the expected kind in projectID.
func (s *server) validateServiceOTelScripts(ctx context.Context, r *http.Request, os store.OrgStore, projectID string, curOTel, nextOTel *core.ServiceOTel) error {
	curS, curA, curE := otelScripts(curOTel)
	nextS, nextA, nextE := otelScripts(nextOTel)
	if curS == nextS && curA == nextA && curE == nextE {
		return nil
	}
	m := auth.MembershipFrom(r.Context())
	if m == nil || m.Role != core.RoleOwner {
		return forbidden("only organization owners can configure OpenTelemetry scripts")
	}
	if err := s.bearerNeeds(r, oauth.ScopeOrgAdmin); err != nil {
		return err
	}
	for _, f := range []struct {
		field, kind, id string
	}{
		{"sampling_script", "otel_sampling", nextS},
		{"alert_script", "otel_alert", nextA},
		{"error_group_script", "otel_error_group", nextE},
	} {
		if f.id == "" {
			continue
		}
		ver, err := os.ScriptVersion(ctx, f.id)
		if errors.Is(err, core.ErrNotFound) {
			return invalid("otel."+f.field, "must reference a saved "+f.kind+" script version of this project")
		}
		if err != nil {
			return err
		}
		if ver.ProjectID != projectID || ver.Kind != f.kind {
			return invalid("otel."+f.field, "must reference a saved "+f.kind+" script version of this project")
		}
	}
	return nil
}

// checkDuckDBAdded refuses DuckDB on a deployed service unless it keeps the database where the
// service already opens it: the mount path is an existing volume, and in every environment the
// variables Berth sets (they win over the service's own) equal the current ones. Without that a
// running app would move to an empty database.
func (s *server) checkDuckDBAdded(ctx context.Context, os store.OrgStore, cur, next *core.Service) error {
	deployed, err := hasDeployments(ctx, os, cur)
	if err != nil || !deployed {
		return err
	}
	if len(next.Volumes) != len(cur.Volumes) {
		return invalid("duckdb.mount_path", "the service has deployed and no volume is mounted at this path: a new volume would open an empty database. Set the mount path to the volume that holds the database")
	}
	rs, ok := s.d.Secrets.(settingsResolver)
	if !ok {
		return unavailable("reading service settings")
	}
	envs, err := os.Environments(ctx, cur.ProjectID)
	if err != nil {
		return err
	}
	probe := map[string]string{duckdb.AccessKeyIDKey: "set", duckdb.SecretAccessKeyKey: "set"}
	for i := range envs {
		if ds, err := os.Deployments(ctx, cur.ID, envs[i].ID, 1); err != nil {
			return err
		} else if len(ds) == 0 {
			continue
		}
		vars, err := rs.ResolveSettings(ctx, os, envs[i].ID, cur.ID)
		if err != nil {
			return err
		}
		// Unset storage settings mean a local database to the app; Berth's values must match that.
		for _, k := range []string{duckdb.StorageKey, duckdb.BucketKey, duckdb.EndpointKey, duckdb.PrefixKey} {
			if _, ok := vars[k]; !ok {
				vars[k] = ""
			}
		}
		out, _, err := duckdb.Env(next.DuckDB, &envs[i], probe)
		if err != nil {
			return err
		}
		if vars[duckdb.DataDirKey] == "" {
			return invalid("duckdb.mount_path", "the service has deployed and does not set "+duckdb.DataDirKey+" in "+envs[i].Name+", so Berth cannot tell its database is at this path. Set it to the mount path first")
		}
		if keys := duckdb.EnvMismatch(out, vars); len(keys) > 0 {
			return invalid("duckdb", "the service has deployed and "+strings.Join(keys, ", ")+" in "+envs[i].Name+" would change, which would open another database")
		}
	}
	return nil
}

// settingsResolver reads the storage settings a service sees (*secrets.Box).
type settingsResolver interface {
	ResolveSettings(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, error)
}

// hasDeployments reports whether svc was ever deployed in any environment of its project.
func hasDeployments(ctx context.Context, os store.OrgStore, svc *core.Service) (bool, error) {
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return false, err
	}
	for _, e := range envs {
		ds, err := os.Deployments(ctx, svc.ID, e.ID, 1)
		if err != nil {
			return false, err
		}
		if len(ds) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// overlapTransition keeps a PATCH that only flips volume_overlap coherent: turning it on moves
// a stateful service off the forced recreate strategy (to bluegreen) unless the body names a
// strategy; turning it off makes a service with volumes stateful again (recreate, one replica)
// unless the body says otherwise.
func overlapTransition(cur *core.Service, next *core.Service, body []byte) {
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(body, &keys)
	_, hasStrategy := keys["strategy"]
	_, hasStateful := keys["stateful"]
	_, hasReplicas := keys["replicas"]
	switch {
	case next.VolumeOverlap && !cur.VolumeOverlap:
		if !hasStrategy && next.Strategy == core.StrategyRecreate {
			next.Strategy = core.StrategyBlueGreen
		}
	case !next.VolumeOverlap && cur.VolumeOverlap && len(next.Volumes) > 0:
		if !hasStateful {
			next.Stateful = true
		}
		if next.Stateful && !hasReplicas {
			next.Replicas = 1
		}
	}
}

func (s *server) stopService(r *http.Request, serviceID string) error {
	if s.d.Stopper == nil {
		return nil
	}
	return s.d.Stopper.StopService(r.Context(), membership(r).OrgID, serviceID)
}

// deleteService deletes the service with everything it runs and stores (ARCHITECTURE §17):
// deployments in progress are cancelled, every container in every environment is stopped and
// removed (queued for a node that cannot be reached), its domains and routes go, its volumes are
// removed once the containers are gone, link variables it gave other services are removed, and
// its backups in S3 are kept. The response is what was done.
func (s *server) deleteService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// A resource created with its service goes when that service is deleted, never on its own.
	if svc.OwnerServiceID != "" {
		s.writeError(w, r, fmt.Errorf("%s was created with another service and is deleted with it: %w", svc.Name, core.ErrConflict))
		return
	}
	// A template bound this service to an existing database and created a dedicated database
	// and role for it alone; deleting it drops that too (never the bound database itself), so
	// it needs the same explicit, typed confirmation as other destructive one-way actions
	// (api.putNodeOffline, api.resetPreview): ?confirm=<service slug>.
	if databases.IsDatabase(svc) {
		inUse, err := databases.SharedInUse(ctx, os, svc.ProjectID, svc.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if inUse {
			s.writeError(w, r, conflict("services of other projects use this shared database; unlink them first"))
			return
		}
	}
	if s.d.P2.Databases != nil {
		isolated, err := s.d.P2.Databases.HasIsolatedLinks(ctx, os, svc.ProjectID, svc.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if isolated && r.URL.Query().Get("confirm") != svc.Slug {
			s.writeError(w, r, invalid("confirm", "this service has a dedicated database/role created for it; confirm=<service slug> to delete it too"))
			return
		}
	}
	if svc.Platform == core.PlatformD2 {
		links, err := os.ServiceLinks(ctx, svc.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, link := range links {
			target, err := os.Service(ctx, link.ServiceID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if target.Source.Type == core.SourceWorker {
				s.writeError(w, r, core.ErrConflict)
				return
			}
		}
	}
	// Hold the per-org lock across volumeOwnerConflict and MarkServiceDeleting so a concurrent
	// createService or patchService cannot attach a new follower to svc after the check passes
	// (CheckVolumeShares rejects Deleting owners).
	unlock := lockQuota(os.OrgID())
	err = volumeOwnerConflict(ctx, os, svc)
	if err == nil {
		err = os.MarkServiceDeleting(ctx, svc.ID)
	}
	unlock()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Teardown != nil {
		rep, err := s.d.Teardown.DeleteService(ctx, os.OrgID(), svc.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.certsChanged()
		s.releaseGitHook(os.OrgID(), svc.Source.Repo())
		rep = teardownView(rep)
		s.audit(r, os, "service.delete", "service:"+svc.ID, teardownAudit(svc.Name, rep))
		writeJSON(w, http.StatusOK, rep)
		return
	}
	if err := s.stopService(r, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.DeleteService(ctx, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Telemetry != nil {
		_ = s.d.Telemetry.PurgeService(context.WithoutCancel(ctx), os.OrgID(), svc.ID)
	}
	s.routesChanged(ctx)
	s.releaseGitHook(os.OrgID(), svc.Source.Repo())
	s.audit(r, os, "service.delete", "service:"+svc.ID, map[string]any{"name": svc.Name})
	noContent(w)
}

// Hint is a zero-downtime readiness hint. The web app localizes by Code.
type Hint struct {
	Level   string `json:"level"` // warn | info
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Hints returns zero-downtime readiness hints for a service configuration.
func Hints(svc *core.Service) []Hint {
	var hs []Hint
	add := func(level, code, msg string) { hs = append(hs, Hint{level, code, msg}) }
	if svc.Public && svc.Port == 0 && svc.Kind != core.ServiceKindStatic {
		add("warn", "public_without_port", "The service is public but exposes no port, so it cannot receive traffic. Set the container port.")
	}
	// Databases speak their own protocol, so a TCP check is the right one for them.
	// grpc services are checked with grpc.health.v1 instead of a path.
	if svc.Port > 0 && svc.Health.Path == "" && svc.Source.Type != core.SourceDatabase && svc.Kind != core.ServiceGRPC {
		add("warn", "no_health_path", "No HTTP health check path is set; readiness is only a TCP connect, so traffic may switch before the app can serve requests.")
	}
	if svc.Kind == core.ServiceGRPC && svc.Public {
		add("info", "grpc_edge_bypass", "gRPC traffic skips the edge proxy: a domain with preview protection, a blocking WAF or a script answers EDGE_UNAVAILABLE, and the toolbar, analytics, geo routing and response cache do not apply.")
	}
	if svc.Kind == core.ServiceBackground && len(svc.Health.Command) == 0 {
		add("info", "background_no_health_command", "No health command is set; a running container counts as healthy, so a hung process is not detected. Set health.command to check it.")
	}
	if databases.IsCluster(svc) || databases.ReplicatedD2(svc) {
		if svc.Replicas == 1 {
			add("info", "database_single_member", "One member: reads stay available during a deploy, but writes pause while the database restarts. Add a replica to switch over without a pause.")
		}
	} else if svc.Stateful {
		add("warn", "stateful_recreate", "Stateful services are deployed with the recreate strategy: the service is briefly unavailable on every deploy, from stopping the old instance until the new one passes its health check.")
	} else if svc.Strategy == core.StrategyRecreate {
		add("warn", "recreate_downtime", "The recreate strategy stops the old instance before starting the new one, so every deploy has downtime. Use bluegreen for zero downtime.")
	}
	if svc.Replicas == 1 && svc.Strategy == core.StrategyRecreate && !svc.Stateful {
		add("info", "single_replica_recreate", "One replica with recreate means the service is unavailable during each deploy and while its node restarts.")
	} else if svc.Replicas == 1 && svc.Port > 0 && !svc.Stateful {
		add("info", "single_replica", "One replica: deploys are zero-downtime, but a crash or node failure makes the service unavailable until it restarts.")
	}
	if len(svc.Volumes) > 0 && svc.VolumeOverlap {
		add("info", "volume_overlap", "Two copies of the service may mount its volumes at the same time during a deploy (volume_overlap). Every copy runs on the node that holds the volumes.")
	} else if len(svc.Volumes) > 0 && !svc.Stateful {
		add("warn", "volumes_not_stateful", "The service has volumes but is not marked stateful; during a bluegreen deploy two instances share the same volumes.")
	}
	if svc.DrainSecs < 5 && svc.Port > 0 {
		add("info", "short_drain", "The drain period is under 5 seconds; in-flight requests to the old version may be cut off.")
	}
	if svc.StopGrace < 2 {
		add("info", "short_stop_grace", "The stop grace period is under 2 seconds; the app may be killed before it shuts down cleanly.")
	}
	if svc.Health.StartTimeoutSecs < svc.Health.IntervalSeconds*svc.Health.HealthyThreshold {
		add("warn", "start_timeout_too_short", "The start timeout is shorter than the health interval times the healthy threshold, so a deploy fails unless the app is ready almost at once.")
	}
	return hs
}

func (s *server) checkService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	hs := Hints(svc)
	// The owner's side of a share is only visible in the project's other services.
	shared := svc.SharesVolumes()
	if !shared && svc.HasOwnVolumes() {
		all, err := s.org(r).Services(r.Context(), svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		shared = len(core.VolumeFollowers(svc.ID, all)) > 0
	}
	if shared {
		hs = append(hs, Hint{"warn", "shared_volume_locks", "A volume is shared with another service: " + core.SharedVolumeLocks + "."})
	}
	writeJSON(w, http.StatusOK, items(hs))
}

// nonNil makes an Auto list read [] in JSON (audit, responses).
func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
