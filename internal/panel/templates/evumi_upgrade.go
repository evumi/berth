package templates

import (
	"context"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/store"
)

// An installed Evumi project moves to multi-node mode (Redis writer lease, control database
// replicated by Litestream, DuckDB in object storage) one step at a time. Each step changes one
// service and deploys it; the next step is offered only once that deployment is live, so a
// failure stops with the previous version still serving. The state is read from the services
// themselves, so projects installed before this existed need no record of their template.

// EvumiRelease pairs the reviewed app and analytics image digests of a multi-node release.
type EvumiRelease struct {
	Version   string `json:"version"`
	App       string `json:"app_image"`
	Analytics string `json:"analytics_image"`
}

// EvumiMultiNodeReleases are the reviewed multi-node releases, newest last. Every Analytics
// digest is also in duckdb.ReviewedLeaseImages and both digests in duckdb.InstanceAliasImages:
// without the alias a holder on another node is unreachable.
var EvumiMultiNodeReleases = []EvumiRelease{
	{Version: "0.2.22", App: "ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d", Analytics: "ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4"},
	// 0.2.22's server unchanged (only the React SDK build differs).
	{Version: "0.2.23", App: "ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2", Analytics: "ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af"},
}

// Upgrade steps, in order. StepRedis is optional and outside the order: the others never wait
// for it, so a project with one or two Redis members upgrades as it is.
const (
	StepVariables = "variables"  // add the object storage and ownership settings
	StepAppSeed   = "app-seed"   // app on the lease image, still on its volume: seeds the replica
	StepAppSpread = "app-spread" // app without volumes on two replicas
	StepAnalytics = "analytics"  // analytics on the lease with DuckDB in object storage
	StepRedis     = "redis"      // optional: Redis on three members, so a cut-off primary refuses writes
)

// Step states. Reasons say why a step cannot run yet.
const (
	StepDone    = "done"
	StepNext    = "next"
	StepPending = "pending"
	StepBlocked = "blocked"

	ReasonNoRelease = "no_reviewed_release" // no multi-node release is reviewed yet
	ReasonDeploying = "deploying"           // the previous step's deployment is not live yet
	ReasonMigrate   = "needs_migration"     // analytics DuckDB is on a volume: migrate it first
	ReasonFailed    = "deploy_failed"       // this step's deployment failed: running it again redeploys
)

// LeaseVariables are the project-scope production settings multi-node mode needs, with the
// values the upgrade fills in itself; the others come from the request.
// EVUMI_OWNERSHIP is not one of them: the app-seed step adds it with the app's first lease
// deployment, so no service on an older image ever starts with it.
var LeaseVariables = []struct {
	Key, Default string
}{
	{"EVUMI_S3_BUCKET", ""},
	{"EVUMI_S3_ENDPOINT", ""},
	{"EVUMI_S3_REGION", "auto"},
	{"EVUMI_S3_PREFIX", "evumi"},
	{"EVUMI_S3_ACCESS_KEY_ID", ""},
	{"EVUMI_S3_SECRET_ACCESS_KEY", ""},
}

// AnalyticsCredentials maps the analytics service's DuckDB credentials to the project-scope
// object storage credentials they are copied from when DuckDB leaves its volume.
var AnalyticsCredentials = map[string]string{
	duckdb.AccessKeyIDKey:     "EVUMI_S3_ACCESS_KEY_ID",
	duckdb.SecretAccessKeyKey: "EVUMI_S3_SECRET_ACCESS_KEY",
}

type UpgradeStep struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Optional steps can run whenever they are next-state; nothing waits for them.
	Optional bool `json:"optional,omitempty"`
}

// EvumiUpgrade is the upgrade state of one project. It never holds variable values.
type EvumiUpgrade struct {
	Release *EvumiRelease `json:"release,omitempty"`
	Steps   []UpgradeStep `json:"steps"`
	// Next is the step that can run now; empty when none can. A required step comes before
	// an optional one.
	Next string `json:"next"`
	// MissingVariables are the LeaseVariables keys the variables step adds.
	MissingVariables []string `json:"missing_variables"`
	// AnalyticsStorage is where analytics keeps DuckDB now: local or r2.
	AnalyticsStorage string `json:"analytics_storage"`
	// Ownership: the project already has EVUMI_OWNERSHIP (added by the app-seed step).
	Ownership bool `json:"-"`

	Environment *core.Environment `json:"-"`
	App         *core.Service     `json:"-"`
	Analytics   *core.Service     `json:"-"`
	// Redis is the project's managed Redis cluster; nil when Evumi uses another Redis.
	Redis *core.Service `json:"-"`
}

// RedisMembers is the member count the lease needs: with three or more, a primary cut off from
// every replica refuses writes (databases.QuorumEnv), so a lease holder on its side of a
// partition stops renewing instead of writing alongside the holder chosen by the promoted one.
const RedisMembers = 3

// PlanEvumiUpgrade reads the upgrade state of an Evumi project. core.ErrNotFound means the
// project has no Evumi installation.
func PlanEvumiUpgrade(ctx context.Context, os store.OrgStore, projectID string) (*EvumiUpgrade, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	u := &EvumiUpgrade{MissingVariables: []string{}}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			u.Environment = &envs[i]
		}
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var redis []*core.Service
	for i := range svcs {
		s := &svcs[i]
		switch {
		case s.Deleting:
		case s.Integration == "evumi":
			u.App = s
		case s.DuckDB != nil && (s.DuckDB.Handoff == "evumi-v1" || s.DuckDB.Handoff == duckdb.LeaseHandoff),
			// Adopted single-writer analytics (evumi_adopt.go).
			s.DuckDB != nil && s.DuckDB.Handoff == "" && EvumiImage(s.Source.Image) && slices.Equal(s.Command, duckdb.AnalyticsCommand):
			u.Analytics = s
		case s.Source.Type == core.SourceDatabase && s.Source.DatabaseKind == "redis" && s.Platform == "":
			redis = append(redis, s)
		}
	}
	// The template's own Redis, or the project's only one; with several, none is guessed.
	if i := slices.IndexFunc(redis, func(s *core.Service) bool { return s.Slug == "evumi-redis" }); i >= 0 {
		u.Redis = redis[i]
	} else if len(redis) == 1 {
		u.Redis = redis[0]
	}
	if u.Environment == nil || u.App == nil || u.Analytics == nil {
		return nil, fmt.Errorf("evumi installation: %w", core.ErrNotFound)
	}
	if n := len(EvumiMultiNodeReleases); n > 0 {
		r := EvumiMultiNodeReleases[n-1]
		u.Release = &r
	}
	u.AnalyticsStorage = u.Analytics.DuckDB.Storage
	if u.AnalyticsStorage == "" {
		u.AnalyticsStorage = core.DuckDBStorageLocal
	}

	vars, err := os.Variables(ctx, u.Environment.ID)
	if err != nil {
		return nil, err
	}
	u.Ownership = slices.ContainsFunc(vars, func(v core.Variable) bool { return v.ServiceID == "" && v.Key == duckdb.OwnershipKey })
	for _, lv := range LeaseVariables {
		if !slices.ContainsFunc(vars, func(v core.Variable) bool { return v.ServiceID == "" && v.Key == lv.Key }) {
			u.MissingVariables = append(u.MissingVariables, lv.Key)
		}
	}

	appImages, analyticsImages := []string{}, []string{}
	for _, r := range EvumiMultiNodeReleases {
		appImages, analyticsImages = append(appImages, r.App), append(analyticsImages, r.Analytics)
	}
	appLease := slices.Contains(appImages, u.App.Source.Image)
	appState, err := deployState(ctx, os, u.App, u.Environment.ID)
	if err != nil {
		return nil, err
	}
	analyticsState, err := deployState(ctx, os, u.Analytics, u.Environment.ID)
	if err != nil {
		return nil, err
	}
	// Without a managed Redis there is nothing Berth can resize.
	redisApplied, redisState := true, deployLive
	if u.Redis != nil {
		redisApplied = u.Redis.Replicas >= RedisMembers
		if redisState, err = deployState(ctx, os, u.Redis, u.Environment.ID); err != nil {
			return nil, err
		}
	}
	// A step is applied once the service has its configuration, and done only once that
	// deployment is live: a failed one leaves the step to run again.
	applied := map[string]bool{
		StepRedis:     redisApplied,
		StepVariables: len(u.MissingVariables) == 0,
		// A multi-node image alone is not the seed: a single-node app may run the latest release
		// on its volume, and the seed is the step that turns the lease on.
		StepAppSeed:   appLease && u.Ownership,
		StepAppSpread: appLease && len(u.App.Volumes) == 0,
		StepAnalytics: u.Analytics.DuckDB.Handoff == duckdb.LeaseHandoff,
	}
	state := map[string]string{StepRedis: redisState, StepVariables: deployLive, StepAppSeed: appState, StepAppSpread: appState, StepAnalytics: analyticsState}
	done := map[string]bool{}
	for id, a := range applied {
		done[id] = a && state[id] == deployLive
	}
	// The seed is behind the spread: once the volumes are gone the seed has served its purpose.
	done[StepAppSeed] = done[StepAppSeed] || applied[StepAppSpread]
	// What each step waits for besides the steps before it.
	ready := map[string]string{
		StepRedis:     "",
		StepAppSeed:   "",
		StepAppSpread: "",
		StepAnalytics: "",
	}
	for _, id := range []string{StepRedis, StepAppSeed, StepAppSpread, StepAnalytics} {
		switch {
		case applied[id] && state[id] == deployRunning:
			ready[id] = ReasonDeploying
		case applied[id]:
			ready[id] = ReasonFailed
		}
	}
	if !applied[StepAnalytics] && analyticsState != deployLive {
		ready[StepAnalytics] = ReasonDeploying
	}
	if u.AnalyticsStorage != core.DuckDBStorageR2 && ready[StepAnalytics] == "" {
		ready[StepAnalytics] = ReasonMigrate
	}
	prevDone := true
	for _, id := range []string{StepVariables, StepAppSeed, StepAppSpread, StepAnalytics, StepRedis} {
		optional := id == StepRedis
		st := UpgradeStep{ID: id, Optional: optional}
		switch {
		case done[id]:
			st.State = StepDone
		case u.Release == nil:
			st.State, st.Reason = StepBlocked, ReasonNoRelease
		case !prevDone && !optional:
			st.State = StepPending
		case ready[id] == ReasonMigrate || ready[id] == ReasonFailed:
			// Runnable: with the owner's confirmation that the data has moved, or again.
			st.State, st.Reason = StepNext, ready[id]
		case ready[id] != "":
			st.State, st.Reason = StepBlocked, ready[id]
		default:
			st.State = StepNext
		}
		if st.State == StepNext && u.Next == "" {
			u.Next = id
		}
		if !optional {
			prevDone = prevDone && done[id]
		}
		u.Steps = append(u.Steps, st)
	}
	return u, nil
}

const (
	deployLive    = "live"
	deployRunning = "running"
	deployFailed  = "failed"
)

// deployState is live when svc's latest deployment in env is live with its configured image,
// running while one is in progress, and failed otherwise (failed, rolled back, or never deployed).
func deployState(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (string, error) {
	ds, err := os.Deployments(ctx, svc.ID, envID, 1)
	if err != nil {
		return "", err
	}
	if len(ds) == 0 {
		return deployFailed, nil
	}
	switch ds[0].Status {
	case core.DeployLive:
		if svc.Source.Type != core.SourceImage || duckdb.SameRelease(ds[0].Image, svc.Source.Image) {
			return deployLive, nil
		}
		return deployFailed, nil
	case core.DeployFailed, core.DeployRolledBack, core.DeployCancelled, core.DeploySuperseded:
		return deployFailed, nil
	}
	return deployRunning, nil
}

// LeaseApp is the app service configured for the given step. The seed keeps the volume so the
// first lease holder replicates the existing SQLite file, and recreates so the file-handoff
// writer stops before it; the spread drops the volumes and runs two replicas side by side.
func LeaseApp(cur *core.Service, r *EvumiRelease, step string) core.Service {
	next := *cur
	next.Source.Image = r.App
	switch step {
	case StepAppSeed:
		// One writer seeds the replica from the volume; replicas sharing it would each restore
		// into the same file, and a stateful service runs one.
		next.Strategy, next.VolumeOverlap, next.Replicas = core.StrategyRecreate, false, 1
	case StepAppSpread:
		next.Volumes, next.VolumeOverlap, next.Stateful = nil, false, false
		next.Strategy, next.Replicas = core.StrategyBlueGreen, max(cur.Replicas, 2)
	}
	return next
}

// OwnershipVariable is the lease setting the app-seed step adds when the project lacks it.
const OwnershipVariable = "redis"

// LeaseAnalytics is the analytics service on the lease with its databases at r2.
func LeaseAnalytics(cur *core.Service, r *EvumiRelease, r2 *core.DuckDBR2) core.Service {
	next := *cur
	next.Source.Image = r.Analytics
	next.Command = slices.Clone(duckdb.AnalyticsCommand)
	d := duckdb.Clone(cur.DuckDB)
	d.Handoff, d.Storage, d.R2 = duckdb.LeaseHandoff, core.DuckDBStorageR2, r2
	next.DuckDB = d
	next.Volumes, next.VolumeOverlap, next.Stateful = nil, false, false
	next.Strategy, next.Replicas = core.StrategyBlueGreen, max(cur.Replicas, 2)
	return next
}

// LeaseRedis is the Redis service with at least RedisMembers members.
func LeaseRedis(cur *core.Service) core.Service {
	next := *cur
	next.Replicas = max(cur.Replicas, RedisMembers)
	return next
}

// Runnable reports whether step id may run now: Next, or an optional step that is next-state.
func (u *EvumiUpgrade) Runnable(id string) bool {
	if id != "" && id == u.Next {
		return true
	}
	for _, st := range u.Steps {
		if st.ID == id {
			return st.Optional && st.State == StepNext
		}
	}
	return false
}
