// Package placement evaluates a service against a deployment region list (saved or proposed)
// for the API: where its instances, volumes, database members and external-access pins are
// now, and what applying the list needs (ARCHITECTURE §10 "Deployment regions"). It reads,
// never writes, and reports only this org's own placement: node names and regions of nodes
// that hold the service's instances, volumes or members, never node ids or other tenants' data.
package placement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/store"
)

// Requirement is what applying a region list to running workloads needs.
type Requirement string

const (
	// None: everything already runs inside the list, or the list is Auto.
	None Requirement = "none"
	// Redeploy: stateless instances run outside; the next deployment replaces them in-region.
	Redeploy Requirement = "redeploy"
	// Replication: members of a database that replication can move run outside.
	Replication Requirement = "replication"
	// DataMigrationRequired: node-local data or a port pin is outside; the list is refused.
	DataMigrationRequired Requirement = "data_migration_required"
)

func (r Requirement) rank() int {
	switch r {
	case Redeploy:
		return 1
	case Replication:
		return 2
	case DataMigrationRequired:
		return 3
	}
	return 0
}

// Conflict kinds.
const (
	ConflictVolume          = "volume"
	ConflictExternalAccess  = "external_access"
	ConflictDatabaseMembers = "database_members"
)

// Warning codes.
const (
	WarnReplicasBelowRegions = "replicas_below_regions"
	WarnVolumeSingleRegion   = "volume_single_region"
	// WarnDNSCrossRegion: hostnames listed in Plan.DNS point to ingress nodes in other regions.
	WarnDNSCrossRegion      = "dns_cross_region"
	WarnRegionUnschedulable = "region_unschedulable"
	// WarnRegionArchMismatch: a selected region has schedulable workers, none of the image's
	// architecture (RegionView.ArchMismatch).
	WarnRegionArchMismatch     = "region_arch_mismatch"
	WarnReplicationMemberLimit = "replication_member_limit"
)

// OrgStore is the org-scoped store slice the evaluator reads (store.OrgStore).
type OrgStore interface {
	Environment(ctx context.Context, id string) (*core.Environment, error)
	Environments(ctx context.Context, projectID string) ([]core.Environment, error)
	ServiceInstances(ctx context.Context, serviceID, environmentID string) ([]core.Instance, error)
	VolumeNode(ctx context.Context, serviceID, environmentID string) (string, error)
	DBMembers(ctx context.Context, serviceID, environmentID string) ([]core.DBMember, error)
	ExternalAccess(ctx context.Context, serviceID string) (*store.ExternalAccess, error)
	DeploymentPage(ctx context.Context, serviceID string, f store.DeploymentFilter) ([]core.Deployment, error)
	Instances(ctx context.Context, deploymentID string) ([]core.Instance, error)
	LiveDeployment(ctx context.Context, serviceID, environmentID string) (*core.Deployment, error)
}

// Nodes lists every node (store.System).
type Nodes interface {
	ListNodes(ctx context.Context) ([]core.Node, error)
}

// Scheduler is the worker eligibility policy (*scheduler.Scheduler).
type Scheduler interface {
	Schedulable(n core.Node) bool
}

// Deps are what Evaluate reads.
type Deps struct {
	Store     OrgStore
	Nodes     Nodes
	Scheduler Scheduler
	// Domains lists the service's hostnames in an environment with their last DNS check (nil:
	// the plan carries no DNS findings).
	Domains func(ctx context.Context, serviceID, environmentID string) ([]core.Domain, error)
}

// DNSFinding is a hostname of the service whose DNS points to ingress nodes away from where
// the service runs (or, for a selected region list, is to run): it is served across regions
// on every request. PointsTo and Recommended name ingress nodes with their region.
type DNSFinding struct {
	Host        string   `json:"host"`
	PointsTo    []string `json:"points_to"`
	Recommended []string `json:"recommended"`
}

// Plan is the placement plan of one environment, with the requirement and conflicts over all
// environments of the service (docs/API.md "Deployment regions").
type Plan struct {
	EnvironmentID     string      `json:"environment_id"`
	Mode              string      `json:"mode"` // auto | selected
	DeploymentRegions []string    `json:"deployment_regions"`
	Replicas          int         `json:"replicas"`
	Requirement       Requirement `json:"requirement"`
	// ImageArch is the architecture of the environment's live image (amd64, arm64), which a
	// redeploy without a build reuses; "" when unknown (a registry image, nothing live).
	ImageArch string       `json:"image_arch"`
	Regions   []RegionView `json:"regions"`
	// DNS lists the hostnames whose DNS points away from where the service runs (WarnDNSCrossRegion).
	DNS       []DNSFinding   `json:"dns"`
	Instances []InstanceView `json:"instances"`
	Volume    *VolumeView    `json:"volume"`
	Conflicts []Conflict     `json:"conflicts"`
	Warnings  []Warning      `json:"warnings"`
}

// RegionView is one region of the plan.
type RegionView struct {
	Region    string `json:"region"`
	Selected  bool   `json:"selected"`
	Available bool   `json:"available"` // at least one schedulable worker
	Instances int    `json:"instances"` // live instances of this environment there
	// ArchMismatch: the region has schedulable workers, and every one has a known
	// architecture other than Plan.ImageArch. Unknown on either side is no mismatch.
	ArchMismatch bool `json:"arch_mismatch"`
}

// InstanceView is one live (starting, healthy, draining) instance of the environment.
type InstanceView struct {
	ID          string             `json:"id"`
	State       core.InstanceState `json:"state"`
	NodeName    string             `json:"node_name"`
	Region      string             `json:"region"`
	InSelection bool               `json:"in_selection"`
	// Member and Role are set for database members; proxies have Role "proxy" only.
	Member *int   `json:"member,omitempty"`
	Role   string `json:"role,omitempty"`
}

// VolumeView is the node holding a non-replicated service's volumes.
type VolumeView struct {
	NodeName        string `json:"node_name"`
	Region          string `json:"region"`
	InSelection     bool   `json:"in_selection"`
	ContainerEngine string `json:"container_engine,omitempty"`
}

// Conflict is why a list needs a data migration.
type Conflict struct {
	EnvironmentID   string `json:"environment_id"`
	EnvironmentName string `json:"environment_name"`
	Kind            string `json:"kind"`
	NodeName        string `json:"node_name"`
	Region          string `json:"region"`
	Message         string `json:"message"`
}

// Warning is advice that does not block the list.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// MigrationError refuses a region list whose requirement is data_migration_required; the API
// answers 409 data_migration_required with the conflicts.
type MigrationError struct {
	Conflicts []Conflict
}

func (e *MigrationError) Error() string {
	return "the service's data is on a node outside the selected regions"
}

// Refuse returns a *MigrationError when the plan needs a data migration, else nil.
func (p *Plan) Refuse() error {
	if p.Requirement != DataMigrationRequired {
		return nil
	}
	return &MigrationError{Conflicts: slices.Clone(p.Conflicts)}
}

func live(s core.InstanceState) bool {
	return s == core.InstanceStarting || s == core.InstanceHealthy || s == core.InstanceDraining
}

// Evaluate evaluates svc (loaded through d.Store) against regions (already normalized; empty is
// Auto) and returns the plan of environment envID ("" = production). envID is loaded through
// the org-scoped store, so an environment of another org or project is core.ErrNotFound.
func Evaluate(ctx context.Context, d Deps, svc *core.Service, regions []string, envID string) (*Plan, error) {
	if regions == nil {
		regions = []string{}
	}
	envs, err := d.Store.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	var target *core.Environment
	if envID != "" {
		e, err := d.Store.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != svc.ProjectID || e.Status == core.EnvDeleted {
			return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
		}
		target = e
	} else {
		for i := range envs {
			if envs[i].Kind == core.EnvProduction && envs[i].Status != core.EnvDeleted {
				target = &envs[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("production environment of %s: %w", svc.ProjectID, core.ErrNotFound)
		}
	}
	list, err := d.Nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	imageArch := ""
	switch live, err := d.Store.LiveDeployment(ctx, svc.ID, target.ID); {
	case errors.Is(err, core.ErrNotFound):
	case err != nil:
		return nil, err
	case live != nil:
		imageArch = live.ImageArch
	}
	nodes := map[string]core.Node{}
	workers := map[string]int{}
	runs := map[string]int{} // schedulable workers per region that can run the live image
	for _, n := range list {
		nodes[n.ID] = n
		if n.Region != "" && d.Scheduler != nil && d.Scheduler.Schedulable(n) {
			workers[n.Region]++
			if !core.ArchMismatch(imageArch, n.Arch) {
				runs[n.Region]++
			}
		}
	}
	e := &evaluator{d: d, svc: svc, regions: regions, nodes: nodes}
	p := &Plan{EnvironmentID: target.ID, Mode: "auto", DeploymentRegions: slices.Clone(regions), Replicas: svc.Replicas, ImageArch: imageArch,
		Requirement: None, Regions: []RegionView{}, Instances: []InstanceView{}, Conflicts: []Conflict{}, Warnings: []Warning{}}
	if len(regions) > 0 {
		p.Mode = "selected"
	}
	memberLimit := false
	for i := range envs {
		env := &envs[i]
		if env.Status == core.EnvDeleted {
			continue
		}
		r, err := e.env(ctx, env)
		if err != nil {
			return nil, err
		}
		if r.requirement.rank() > p.Requirement.rank() {
			p.Requirement = r.requirement
		}
		p.Conflicts = append(p.Conflicts, r.conflicts...)
		memberLimit = memberLimit || r.memberLimit
		if env.ID == target.ID {
			p.Instances, p.Volume = r.instances, r.volume
		}
	}
	if p.Requirement == DataMigrationRequired {
		// a refused list moves nothing, so the member limit is moot
		memberLimit = false
	}
	p.Regions = regionViews(regions, p.Instances, workers)
	for i := range p.Regions {
		r := &p.Regions[i]
		r.ArchMismatch = workers[r.Region] > 0 && runs[r.Region] == 0
	}
	p.Warnings = e.warnings(regions, workers, memberLimit)
	for _, r := range p.Regions {
		if r.Selected && r.ArchMismatch {
			p.Warnings = append(p.Warnings, Warning{Code: WarnRegionArchMismatch,
				Message: fmt.Sprintf("no schedulable worker in region %s runs %s images, which the current image is built for: a redeploy of that image fails there until the service is built again from source or such a worker is added", r.Region, imageArch)})
		}
	}
	if p.DNS, err = dnsFindings(ctx, d, svc, target.ID, regions, list); err != nil {
		return nil, err
	}
	if len(p.DNS) > 0 {
		hosts := make([]string, len(p.DNS))
		for i, f := range p.DNS {
			hosts[i] = f.Host
		}
		p.Warnings = append(p.Warnings, Warning{Code: WarnDNSCrossRegion,
			Message: "DNS of " + strings.Join(hosts, ", ") + " points to an ingress node in another region than the service; requests cross regions until the records point to an ingress near it"})
	}
	return p, nil
}

// dnsFindings relates the DNS of the service's hostnames to where it runs. For a selected
// region list that is where it is to run: the list itself, with the nodes it runs on already
// inside it. The answers are those of each domain's last DNS check; nothing is looked up.
func dnsFindings(ctx context.Context, d Deps, svc *core.Service, envID string, regions []string, nodes []core.Node) ([]DNSFinding, error) {
	out := []DNSFinding{}
	if d.Domains == nil || !svc.Public {
		return out, nil
	}
	domains, err := d.Domains(ctx, svc.ID, envID)
	if err != nil || len(domains) == 0 {
		return out, err
	}
	instances, err := d.Store.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	where := dnscheck.PlacementOf(instances, nodes)
	if len(regions) > 0 {
		region := map[string]string{}
		for _, n := range nodes {
			region[n.ID] = n.Region
		}
		where.Nodes = slices.DeleteFunc(where.Nodes, func(id string) bool { return !core.InRegions(region[id], regions) })
		where.Regions = slices.Clone(regions)
	}
	ingresses := dnscheck.Ingresses(nodes)
	label := func(xs []dnscheck.Ingress) []string {
		names := make([]string, len(xs))
		for i, x := range xs {
			names[i] = x.Name
			if x.Region != "" {
				names[i] += " (" + x.Region + ")"
			}
		}
		return names
	}
	for _, dm := range domains {
		a := dnscheck.Assess(dnscheck.Answers(dm), ingresses, where)
		if a.CrossRegion {
			out = append(out, DNSFinding{Host: dm.Hostname, PointsTo: label(a.PointsTo), Recommended: label(a.Recommended)})
		}
	}
	return out, nil
}

type evaluator struct {
	d       Deps
	svc     *core.Service
	regions []string
	nodes   map[string]core.Node
}

type envResult struct {
	requirement Requirement
	instances   []InstanceView
	volume      *VolumeView
	conflicts   []Conflict
	memberLimit bool
}

func (e *evaluator) in(nodeID string) bool {
	n, ok := e.nodes[nodeID]
	return ok && core.InRegions(n.Region, e.regions)
}

func where(n core.Node) string {
	if n.Region == "" {
		return "node " + n.Name + " (no region)"
	}
	return "node " + n.Name + " (region " + n.Region + ")"
}

func (e *evaluator) env(ctx context.Context, env *core.Environment) (*envResult, error) {
	svc := e.svc
	r := &envResult{requirement: None, instances: []InstanceView{}}
	insts, err := e.d.Store.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, err
	}
	replicated := databases.Replicated(svc)
	var roles map[int]core.DBRole
	var members []core.DBMember
	if replicated {
		if members, err = e.d.Store.DBMembers(ctx, svc.ID, env.ID); err != nil {
			return nil, err
		}
		roles = map[int]core.DBRole{}
		if len(members) == 0 {
			roles[0] = core.DBPrimary // not yet deployed as a cluster: the single copy is member 0
		}
		for _, m := range members {
			roles[m.Ordinal] = m.Role
		}
	}
	sort.Slice(insts, func(i, j int) bool {
		if insts[i].Member != insts[j].Member {
			return insts[i].Member < insts[j].Member
		}
		return insts[i].ID < insts[j].ID
	})
	var liveNodes []string // non-proxy live instance nodes, for a service without a recorded volume node
	need := func(q Requirement) {
		if q.rank() > r.requirement.rank() {
			r.requirement = q
		}
	}
	conflict := func(kind string, n core.Node, msg string) {
		r.conflicts = append(r.conflicts, Conflict{EnvironmentID: env.ID, EnvironmentName: env.Name, Kind: kind,
			NodeName: n.Name, Region: n.Region, Message: msg})
		need(DataMigrationRequired)
	}
	stateful := len(svc.Volumes) > 0 && !replicated
	for _, in := range insts {
		if !live(in.State) {
			continue
		}
		n, known := e.nodes[in.NodeID]
		v := InstanceView{ID: in.ID, State: in.State, NodeName: n.Name, Region: n.Region, InSelection: known && core.InRegions(n.Region, e.regions)}
		proxy := replicated && in.Member == databases.ProxyMember
		if replicated {
			if proxy {
				v.Role = "proxy"
			} else {
				m := in.Member
				v.Member = &m
				v.Role = string(roles[in.Member])
			}
		}
		r.instances = append(r.instances, v)
		if !proxy && in.NodeID != "" && !slices.Contains(liveNodes, in.NodeID) {
			liveNodes = append(liveNodes, in.NodeID)
		}
		// Stateless copies (and database proxies) move with the next deployment; members and
		// volume-bound copies are judged by their data below.
		if len(e.regions) > 0 && known && !v.InSelection && (proxy || !replicated && !stateful) {
			need(Redeploy)
		}
	}
	if stateful {
		vn, err := e.d.Store.VolumeNode(ctx, svc.ID, env.ID)
		if err != nil {
			return nil, err
		}
		held := liveNodes
		if vn == "" && len(held) == 0 {
			// deployed before the pin was recorded and not running now (a sleeping preview):
			// the deploy path pins the newest copy's node, so judge that one
			if vn, err = e.legacyVolumeNode(ctx, env.ID); err != nil {
				return nil, err
			}
		}
		if vn != "" {
			held = []string{vn}
		}
		for i, id := range held {
			n, ok := e.nodes[id]
			if !ok {
				continue // the node is gone, and its volume with it
			}
			if i == 0 {
				r.volume = &VolumeView{NodeName: n.Name, Region: n.Region, InSelection: core.InRegions(n.Region, e.regions), ContainerEngine: n.ContainerEngine}
			}
			if len(e.regions) > 0 && !core.InRegions(n.Region, e.regions) {
				conflict(ConflictVolume, n, "volumes are on "+where(n))
			}
		}
	}
	if replicated && len(e.regions) > 0 {
		memberNodes := map[int]string{}
		for _, m := range members {
			memberNodes[m.Ordinal] = m.NodeID
		}
		if len(members) == 0 {
			// Not yet deployed as members: the single copy (member 0 in place) is where it runs,
			// else where its volume is recorded.
			for _, in := range insts {
				if live(in.State) && in.Member != databases.ProxyMember && in.NodeID != "" {
					memberNodes[in.Member] = in.NodeID
				}
			}
			if len(memberNodes) == 0 {
				// No member and no running copy: replication has nothing to copy from, so the
				// deployment refuses a volume outside the list (data migration) instead of
				// bootstrapping member 0 on an empty in-region volume.
				vn, err := e.d.Store.VolumeNode(ctx, svc.ID, env.ID)
				if err != nil {
					return nil, err
				}
				if vn == "" {
					if vn, err = e.legacyVolumeNode(ctx, env.ID); err != nil {
						return nil, err
					}
				}
				if n, ok := e.nodes[vn]; ok && !core.InRegions(n.Region, e.regions) {
					conflict(ConflictVolume, n, "the database is not running and its volumes are on "+where(n))
				}
			}
		}
		ords := make([]int, 0, len(memberNodes))
		for o := range memberNodes {
			ords = append(ords, o)
		}
		sort.Ints(ords)
		outside := 0
		movable := databases.RegionMovable(svc)
		for _, o := range ords {
			n, ok := e.nodes[memberNodes[o]]
			if !ok || core.InRegions(n.Region, e.regions) {
				continue
			}
			outside++
			if !movable {
				conflict(ConflictDatabaseMembers, n, fmt.Sprintf("member %d runs on %s; this database's members cannot be moved by replication", o, where(n)))
			}
		}
		if outside > 0 && movable {
			need(Replication)
			if svc.Replicas+outside > databases.MaxMembers {
				r.memberLimit = true
			}
		}
	}
	if len(e.regions) > 0 && svc.Source.Type == core.SourceDatabase && env.Kind == core.EnvProduction {
		a, err := e.d.Store.ExternalAccess(ctx, svc.ID)
		switch {
		case errors.Is(err, core.ErrNotFound):
		case err != nil:
			return nil, err
		case a.Enabled && a.NodeID != "":
			if n, ok := e.nodes[a.NodeID]; ok && !core.InRegions(n.Region, e.regions) {
				conflict(ConflictExternalAccess, n, "the external access port is reserved on "+where(n))
			}
		}
	}
	return r, nil
}

// legacyVolumeNode mirrors the deploy path's fallback for a volume pin that was never
// recorded: the newest instance with a container that did not fail, across deployments.
func (e *evaluator) legacyVolumeNode(ctx context.Context, envID string) (string, error) {
	f := store.DeploymentFilter{EnvironmentID: envID, Limit: 100}
	for {
		ds, err := e.d.Store.DeploymentPage(ctx, e.svc.ID, f)
		if err != nil {
			return "", err
		}
		for _, d := range ds {
			insts, err := e.d.Store.Instances(ctx, d.ID)
			if err != nil {
				return "", err
			}
			for _, inst := range slices.Backward(insts) {
				if inst.ContainerID != "" && inst.NodeID != "" && inst.State != core.InstanceFailed {
					return inst.NodeID, nil
				}
			}
		}
		if len(ds) < f.Limit {
			return "", nil
		}
		last := ds[len(ds)-1]
		f.Before = store.DeploymentCursor{At: last.CreatedAt, ID: last.ID}
	}
}

func regionViews(regions []string, insts []InstanceView, workers map[string]int) []RegionView {
	count := map[string]int{}
	for _, in := range insts {
		count[in.Region]++
	}
	out := make([]RegionView, 0, len(regions)+len(count))
	for _, r := range regions {
		out = append(out, RegionView{Region: r, Selected: true, Available: workers[r] > 0, Instances: count[r]})
	}
	var other []string
	for r := range count {
		if !slices.Contains(regions, r) {
			other = append(other, r)
		}
	}
	sort.Strings(other)
	for _, r := range other {
		out = append(out, RegionView{Region: r, Available: workers[r] > 0, Instances: count[r]})
	}
	return out
}

func (e *evaluator) warnings(regions []string, workers map[string]int, memberLimit bool) []Warning {
	out := []Warning{}
	if len(regions) == 0 {
		return out
	}
	svc := e.svc
	replicated := databases.Replicated(svc)
	if len(svc.Volumes) > 0 && !replicated && len(regions) > 1 {
		out = append(out, Warning{Code: WarnVolumeSingleRegion,
			Message: "the service keeps its data on one node's volumes, so every copy runs on that node whatever regions are selected"})
	}
	if svc.Replicas < len(regions) {
		out = append(out, Warning{Code: WarnReplicasBelowRegions,
			Message: fmt.Sprintf("%d replica(s) for %d selected regions: some regions run no copy", svc.Replicas, len(regions))})
	}
	for _, r := range regions {
		if workers[r] == 0 {
			out = append(out, Warning{Code: WarnRegionUnschedulable, Message: fmt.Sprintf("region %s has no schedulable worker now: deployments there fail until one is available", r)})
		}
	}
	if memberLimit {
		out = append(out, Warning{Code: WarnReplicationMemberLimit,
			Message: fmt.Sprintf("moving the members needs more than %d members at once; lower replicas first, or the deployment fails before changing anything", databases.MaxMembers)})
	}
	return out
}
