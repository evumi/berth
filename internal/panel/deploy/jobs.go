package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// One-off job containers (ARCHITECTURE "Cron"): the predeploy command of berth.json, and the
// container template the cron scheduler runs command jobs with. Both are made like an
// instance of the service (same image, variables, resources, runtime, network, redaction) but
// without port, aliases, volumes or routes.

// predeployTimeout bounds a predeploy command.
const predeployTimeout = berthjson.DefaultPredeployTimeout

// recordJobConfig parses the berth.json / vercel.json a build returned and stores it with the
// deployment; an invalid file fails the deployment with the parse error. An agent that did
// not look for the files (older) records nothing, so the file jobs stay as they are.
func (r *run) recordJobConfig(ctx context.Context, br *agentpb.BuildResult) error {
	if !br.GetFilesChecked() {
		return nil
	}
	cfg, err := berthjson.Parse(br.GetBerthJson(), br.GetVercelJson(), br.GetFoundBerthJson(), br.GetFoundVercelJson())
	if err != nil {
		return fmt.Errorf("invalid %w", err) // "invalid berth.json: crons[0].schedule: ..."
	}
	if cfg.Source != "" {
		r.event(ctx, "", fmt.Sprintf("Read %s: %d cron job(s)%s.", cfg.Source, len(cfg.Crons), predeployNote(cfg)))
	}
	return r.storeJobConfig(ctx, cfg)
}

func predeployNote(c *berthjson.Config) string {
	if len(c.Predeploy) == 0 {
		return ""
	}
	return ", a predeploy command"
}

func (r *run) storeJobConfig(ctx context.Context, cfg *berthjson.Config) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := r.os.SetDeploymentJobConfig(ctx, r.dep.ID, b); err != nil {
		return fmt.Errorf("could not record the deployment's berth.json: %w", err)
	}
	r.jobCfg = cfg
	return nil
}

// inheritJobConfig copies what deployment srcID declared (a rollback or a reused image runs
// the jobs and predeploy of the version it restores).
func (r *run) inheritJobConfig(ctx context.Context, srcID string) error {
	b, err := r.os.DeploymentJobConfig(ctx, srcID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not load the berth.json of deployment %s: %w", srcID, err)
	}
	var cfg berthjson.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("could not read the berth.json of deployment %s: %w", srcID, err)
	}
	return r.storeJobConfig(ctx, &cfg)
}

// jobContainer is the RunJob container of this run's service in its environment.
func (r *run) jobContainer(ctx context.Context, node core.Node, env map[string]string, argv []string) *agentpb.RunContainer {
	return &agentpb.RunContainer{
		Image: r.image, Network: networkName(r.env.ID), Env: env,
		Labels: map[string]string{
			"berth.org": r.dep.OrgID, "berth.project": r.svc.ProjectID, "berth.env": r.env.ID,
			"berth.service": r.svc.ID, "berth.deployment": r.dep.ID,
		},
		CpuMilli: int32(r.svc.Resources.CPUMilli), MemoryMb: int32(r.svc.Resources.MemoryMB),
		CpuRequestMilli: int32(r.svc.Resources.CPURequest()),
		UseRunsc:        node.Runsc, Command: argv, Redact: r.red.Values(), RegistryAuth: r.registryAuth(),
		LogMaxBytes: r.o.logMaxBytes(ctx), User: r.svc.User,
		// As `docker compose run`: the service's entrypoint with the job's command as its
		// arguments, and its config files.
		Entrypoint: r.svc.Entrypoint, ConfigFiles: r.configFiles,
	}
}

// predeploy runs berth.json's predeploy command with the new image before any new instance
// starts. A failure fails the deployment; the old version is untouched.
func (r *run) predeploy(ctx context.Context) error {
	if r.jobCfg == nil || len(r.jobCfg.Predeploy) == 0 {
		return nil
	}
	if r.predeployDone() {
		r.event(ctx, "", "The predeploy command already ran for this version; waking without it.")
		return nil
	}
	if r.svc.Stateful && len(r.svc.Volumes) > 0 {
		return errors.New("predeploy commands are not supported for stateful services with volumes (they would run next to the copy that owns the volumes)")
	}
	// Predeploy overlaps the old containers even when the eventual rollout uses recreate.
	nodes, err := r.placeWithReplacement(ctx, 1, false)
	if err != nil {
		return err
	}
	defer r.releaseReservations()
	node := nodes[0]
	if err := r.prepare(ctx, node); err != nil {
		return err
	}
	runID := strings.ToLower(newID("pre_"))
	argv := r.jobCfg.Predeploy
	r.logf(ctx, "Running the predeploy command %s on node %s…", quoteArgv(argv), nodeName(node))
	r.event(ctx, "", "Running the predeploy command.")
	start := time.Now()
	r.o.predeploys.Store(runID, true)
	defer r.o.predeploys.Delete(runID)
	cctx, cancel := context.WithTimeout(ctx, predeployTimeout+2*time.Minute)
	defer cancel()
	res, err := r.callLogged(cctx, node.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{
		JobId: "predeploy", RunId: runID, Container: r.jobContainer(ctx, node, r.env_(), argv),
		TimeoutSeconds: int32(predeployTimeout / time.Second),
	}}}, "[predeploy] ")
	if err != nil {
		if ctx.Err() != nil || cctx.Err() != nil {
			go func() { _ = r.o.RemoveJob(node.ID, r.dep.OrgID, runID) }()
		}
		if res != nil && strings.Contains(res.GetError(), "unsupported command") {
			return fmt.Errorf("node %s runs an agent too old for predeploy commands; update it", node.ID)
		}
		return fmt.Errorf("the predeploy command could not run: %w", err)
	}
	jr := res.GetRunJob()
	switch {
	case jr.GetTimedOut():
		r.logf(ctx, "The predeploy command did not finish within %s.", predeployTimeout)
		return fmt.Errorf("the predeploy command did not finish within %s", predeployTimeout)
	case jr.GetCancelled():
		return errors.New("the predeploy command was cancelled")
	case jr.GetExitCode() != 0:
		why := fmt.Sprintf("the predeploy command failed with exit code %d", jr.GetExitCode())
		if jr.GetOomKilled() {
			why += " (out of memory)"
		}
		r.logf(ctx, "The predeploy command failed after %s (exit code %d).", since(start), jr.GetExitCode())
		return errors.New(why)
	}
	r.o.predeployed.Store(r.predeployKey(), predeployRun{r.image, r.varState})
	r.logf(ctx, "The predeploy command finished in %s.", since(start))
	r.event(ctx, "", "The predeploy command succeeded.")
	return nil
}

// predeployRun is what a predeploy command ran with.
type predeployRun struct{ image, variables string }

func (r *run) predeployKey() [2]string { return [2]string{r.svc.ID, r.env.ID} }

// predeployDone reports whether this run only starts again what already went live with its
// predeploy command: a wake from scale to zero runs the live deployment's image while a visitor
// waits for the answer. The command runs after all when someone set or deleted a variable that
// reaches the service since (the database it names now may be one this version never prepared),
// and when that is not known. Resuming a paused service is not included: someone chose to start
// it, possibly with new settings.
func (r *run) predeployDone() bool {
	if r.dep.Trigger != core.TriggerWake || r.dep.RollbackOf == "" {
		return false
	}
	last, ok := r.o.predeployed.Load(r.predeployKey())
	return ok && last == predeployRun{r.image, r.varState}
}

// variableState names the variables that reach the service, with the time someone last set each.
// The platform writes its own link variables again now and then (no UpdatedBy), for the same
// database: of those only which there are counts.
func (r *run) variableState(ctx context.Context) (string, error) {
	vars, err := r.os.Variables(ctx, r.env.ID)
	if err != nil {
		return "", err
	}
	org, err := r.os.OrgVariables(ctx)
	if err != nil {
		return "", err
	}
	var all []string
	for _, v := range vars {
		if v.ServiceID != "" && v.ServiceID != r.svc.ID {
			continue
		}
		set := ""
		if v.UpdatedBy != "" {
			set = v.UpdatedAt.UTC().Format(time.RFC3339Nano)
		}
		all = append(all, v.ID+" "+set)
	}
	for i := range org {
		if org[i].AppliesTo(r.env, r.svc) {
			all = append(all, org[i].ID+" "+org[i].UpdatedAt.UTC().Format(time.RFC3339Nano))
		}
	}
	slices.Sort(all)
	sum := sha256.Sum256([]byte(strings.Join(all, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

func quoteArgv(argv []string) string {
	b, _ := json.Marshal(argv)
	return string(b)
}

// JobTarget is where and how a command job of a service runs in an environment: the node of a
// healthy instance of its live deployment (which has the image and the environment's network
// and east-west proxies) and the container, made like that deployment's instances.
type JobTarget struct {
	Node       core.Node
	Container  *agentpb.RunContainer
	Deployment *core.Deployment
	Redact     []string // the values the container's output is redacted with (panel side too)
}

// Errors of JobContainer the scheduler turns into a paused reason.
var (
	ErrNoLiveDeployment = errors.New("the service has no running deployment in this environment")
	ErrStatefulVolumes  = errors.New("a stateful service with volumes cannot run command jobs; use an HTTP job")
)

// JobContainer builds the RunJob container (command argv) for a command job of the service in
// the environment.
func (o *Orchestrator) JobContainer(ctx context.Context, orgID, serviceID, envID string, argv []string) (*JobTarget, error) {
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	svc.Defaults()
	if svc.Stateful && len(svc.Volumes) > 0 {
		return nil, ErrStatefulVolumes
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
	if errors.Is(err, core.ErrNotFound) || err == nil && live.Image == "" {
		return nil, ErrNoLiveDeployment
	}
	if err != nil {
		return nil, err
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, err
	}
	// The first healthy live instance on a node that can take a command job: a replica on a
	// cordoned, offline or moving node is skipped, not the end of the search.
	var node *core.Node
	unavailable := ""
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.NodeID == "" || i.DeploymentID != live.ID {
			continue
		}
		n, err := o.store.System().Node(ctx, i.NodeID)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", i.NodeID, err)
		}
		if n.Status != core.NodeOnline || n.Cordoned || n.OfflineState != core.NodeInService {
			if unavailable == "" {
				unavailable = i.NodeID
			}
			continue
		}
		node = n
		break
	}
	if node == nil {
		if unavailable != "" {
			return nil, fmt.Errorf("node %s is unavailable for command jobs: %w", unavailable, core.ErrConflict)
		}
		return nil, ErrNoLiveDeployment
	}
	r := &run{o: o, os: os, dep: live, svc: svc, env: env, red: NewRedactor(), image: live.Image}
	r.serviceHost, err = serviceaddress.Hostname(ctx, os, o.store.System(), svc.ID, env)
	if err != nil {
		return nil, fmt.Errorf("resolve job service DNS identity: %w", err)
	}
	r.ownImage = r.builtHere(ctx, live.Image)
	vars, red, err := o.secrets.Resolve(ctx, os, env.ID, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("could not load the service's variables: %w", err)
	}
	r.red = r.red.AddFromEnv(red, vars)
	r.vars = vars
	if r.configFiles, err = r.decryptConfigFiles(ctx, svc, env); err != nil {
		return nil, err
	}
	return &JobTarget{Node: *node, Container: r.jobContainer(ctx, *node, r.env_(), argv), Deployment: live, Redact: r.red.Values()}, nil
}

// PredeployActive reports whether a predeploy job with this run id is in progress (Hello
// reconciliation keeps its container).
func (o *Orchestrator) PredeployActive(runID string) bool {
	_, ok := o.predeploys.Load(runID)
	return ok
}

// Agents is the orchestrator's (wrapped) agent connection, for packages that send commands
// the same way deployments do (the cron scheduler's RunJob gets the same platform variables).
func (o *Orchestrator) Agents() Agents { return o.agents }

// DeploymentJobConfig is what a deployment declared (nil when nothing: image sources, older
// agents, deployments from before Cron).
func DeploymentJobConfig(ctx context.Context, os store.OrgStore, deploymentID string) (*berthjson.Config, error) {
	b, err := os.DeploymentJobConfig(ctx, deploymentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg berthjson.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}
