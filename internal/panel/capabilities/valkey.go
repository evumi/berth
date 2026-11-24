package capabilities

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Image is the pinned Valkey image (BSD-3-Clause). Its redis-cli symlink is what the Redis
// backup path runs.
const Image = "valkey/valkey:9.0.6-alpine"

// Port is Valkey's port in the container.
const Port = 6379

// ReadinessTimeout bounds initialization after the container becomes healthy. Each agent
// command also has its own 30-second deadline. Failures remain visible until a retry succeeds.
const ReadinessTimeout = time.Minute

// LabelPlatform marks the Valkey container; the agent's ValkeyExec accepts no other.
const LabelPlatform = "berth.platform"

// passwordEnv holds the admin (default user) password inside the container. It is the Redis
// database credential variable, so the readiness probe and backups work unchanged.
const passwordEnv = "REDIS_PASSWORD"

// startScript writes the admin user (the default user, password from REDIS_PASSWORD, stored as
// its SHA-256) at the top of the ACL file and starts Valkey with it. The ACL file is on the
// data volume, so environment users survive restarts (ACL SAVE after every change). With an
// aclfile Valkey ignores requirepass, which is why the default user is written here. The
// script is constant apart from the panel's own maxmemory number; it never contains user
// input. It re-enters the image entrypoint so Valkey drops root and owns its data directory.
//
// As a cluster member (databases.Replicated: BERTH_ROLE is set) it also writes a config file
// with the replication settings, as the Redis member script does: the password stays out of
// argv, a replica follows the primary from its first start, and BERTH_MIN_REPLICAS stops a
// primary cut off from every replica from accepting writes. ACLs do not replicate, so each
// member keeps its own ACL file and the panel applies users to every member.
//
// The agents' forwarder probe user (core.RedisProbeUser, ROLE and PING only) follows the default
// user, its password derived from REDIS_PASSWORD like core.RedisProbePassword and stored as its
// SHA-256; an older berth-probe line is replaced.
//
// BERTH_RESEED is one-shot (databases.ReseedGuard): a Docker restart of a reseeded replica that
// was promoted since keeps its data.
//
// A member promoted in place (FAILOVER) keeps its replica container; the panel writes this
// container's start token to core.RedisPromotedFile (control op mark_promoted), so a Docker
// restart of the same container (an OOM kill) starts it as the primary instead of following the
// old primary, which is its replica now. A new container (another token) drops the file, and
// repointing the member (follow) clears it, as in the Redis member script.
var startScript = `set -e
umask 077
[ -n "$REDIS_PASSWORD" ] || { echo "REDIS_PASSWORD is empty" >&2; exit 1; }
` + databases.ReseedGuard("/data") + `if [ "$reseed" = 1 ]; then echo "berth: discarding this replica's data to copy the primary again"; rm -rf /data/*; fi
` + databases.RecordStartToken + `
f=/data/users.acl
h=$(printf %s "$REDIS_PASSWORD" | sha256sum | cut -c1-64)
p=$(printf 'berth-probe:%s' "$REDIS_PASSWORD" | sha256sum | cut -c1-64)
ph=$(printf '%s' "$p" | sha256sum | cut -c1-64)
{ echo "user default on #$h ~* &* +@all"; echo "user berth-probe on #$ph -@all +role +ping"; grep -v -e '^user default ' -e '^user berth-probe ' "$f" 2>/dev/null || true; } > "$f.new"
mv "$f.new" "$f"
set -- --appendonly yes --appendfsync everysec --databases 1 --maxmemory MAXMEMORYmb --maxmemory-policy noeviction --aclfile "$f"
if [ -n "${BERTH_ROLE:-}" ]; then
	cfg=/data/berth-valkey.conf
	role=$BERTH_ROLE
	if [ -f ` + core.RedisPromotedFile + ` ]; then
		if [ -n "$token" ] && [ "$(cat ` + core.RedisPromotedFile + `)" = "$token" ]; then
			role=primary
			echo "berth: the panel promoted this member in place; starting it as the primary"
		else rm -f ` + core.RedisPromotedFile + `; fi
	fi
	esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
	printf 'masterauth "%s"\nreplica-announce-ip %s\n' "$(esc "$REDIS_PASSWORD")" "$BERTH_MEMBER_HOST" > "$cfg"
	if [ "$role" = replica ]; then printf 'replicaof %s 6379\n' "$BERTH_PRIMARY_HOST" >> "$cfg"; fi
	case "${BERTH_MIN_REPLICAS:-}" in
	'') ;;
	*[!0-9]*) echo "invalid BERTH_MIN_REPLICAS" >&2; exit 1 ;;
	*) printf 'min-replicas-to-write %s\nmin-replicas-max-lag 5\n' "$BERTH_MIN_REPLICAS" >> "$cfg" ;;
	esac
	set -- "$cfg" "$@"
fi
exec docker-entrypoint.sh valkey-server "$@"
`

// containerMemoryMB leaves room above maxmemory for Valkey itself and the copy-on-write pages
// of an AOF rewrite or backup snapshot (a fork).
func containerMemoryMB(maxmemory int) int {
	return maxmemory + max(64, maxmemory/2)
}

func startCommand(maxmemory int) []string {
	return []string{"sh", "-c", strings.Replace(startScript, "MAXMEMORY", strconv.Itoa(maxmemory), 1)}
}

// serviceSpec is the hidden service that runs the project's (home) Valkey.
func (m *Manager) serviceSpec(projectID string, maxmemory int) *core.Service {
	return m.cellSpec(projectID, maxmemory, 1, "")
}

// cellSpec is the hidden service of a Valkey cell. With a region the service is pinned to it
// (deployment_regions), so the scheduler places every member on a node of that region; the home
// cell of a single project has none (Auto), as before.
func (m *Manager) cellSpec(projectID string, maxmemory, members int, region string) *core.Service {
	img := Image
	if m.Image != "" {
		img = m.Image
	}
	name := "Valkey (project KV)"
	if region != "" {
		name = "Valkey (project KV, " + region + ")"
	}
	svc := &core.Service{
		ProjectID: projectID, Slug: "berth-valkey-" + ids.Random(6), Name: name,
		Source:   core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", DatabaseVersion: "valkey-9.0", Image: img},
		Port:     Port,
		Replicas: max(members, 1), Stateful: true, Strategy: core.StrategyRecreate,
		Health:    core.HealthCheck{StartTimeoutSecs: 120},
		Resources: core.Resources{CPUMilli: 500, MemoryMB: containerMemoryMB(maxmemory)},
		StopGrace: 30,
		Command:   startCommand(maxmemory),
		Volumes:   []core.Volume{{Name: "data", MountPath: "/data"}},
		Platform:  core.PlatformValkey,
		CreatedAt: time.Now().UTC(),
	}
	if region != "" {
		svc.DeploymentRegions = []string{region}
	}
	svc.Defaults()
	return svc
}

// provision creates the hidden service, the Valkey row and a production deployment, in one
// transaction, and wakes the orchestrator. The admin password is generated by the database
// credentials hook (databases.Manager.PrepareDeploy) on the first deploy, like any Redis.
func (m *Manager) provision(ctx context.Context, orgID string, p *core.Project, by string) error {
	maxmemory := m.memoryMB()
	svc := m.serviceSpec(p.ID, maxmemory)
	var dep *core.Deployment
	err := m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if err := os.CreateService(ctx, svc); err != nil {
			return err
		}
		if err := os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: p.ID, ServiceID: svc.ID, MemoryLimitMB: maxmemory, CreatedAt: m.now()}); err != nil {
			return err
		}
		if err := os.SetBackupSchedule(ctx, svc.ID, databases.BuiltinBackupHour); err != nil {
			return err
		}
		var err error
		dep, err = m.queue(ctx, os, p.ID, svc.ID, by, "Deployment queued: the project's KV store is being created")
		return err
	})
	if err != nil {
		return err
	}
	m.log().Info("project valkey provisioning", "org", orgID, "project", p.ID, "service", svc.ID, "deployment", dep.ID)
	if m.Deploys != nil {
		m.Deploys.Kick()
	}
	return nil
}

// ValidMembers reports whether n is a member count a project Valkey runs: one, or an odd number,
// so a primary cut off from its replicas stops accepting writes (databases.QuorumEnv).
func ValidMembers(n int) bool { return n == 1 || n == 3 || n == 5 }

// SetMembers changes how many members (the hidden service's replicas) the project's Valkey, or
// the cell in region ("" or the home region: the home cell), runs and queues a deployment; it
// returns the previous count. With more than one member it deploys
// as a replicated database (databases.Replicated): member 0 keeps the existing volume, the
// others copy the primary, and the panel promotes a replica when the primary's node goes
// offline. Going back to one member is refused: the remaining copy would be member 0's volume,
// which need not be the primary's data any more.
func (m *Manager) SetMembers(ctx context.Context, orgID, projectID, region string, members int, by string) (int, error) {
	if !ValidMembers(members) {
		return 0, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "members",
			Message: "members must be 1, 3 or 5: an odd count lets a primary cut off from its replicas stop accepting writes"}
	}
	unlock := m.lock(projectID)
	defer unlock()
	prev := 0
	err := m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if _, err := os.Project(ctx, projectID); err != nil {
			return err // another org's project is not found
		}
		pv, err := os.ProjectValkey(ctx, projectID)
		if errors.Is(err, core.ErrNotFound) {
			return &Error{Status: http.StatusConflict, Code: "conflict", Message: "the project has no KV store; turn on KV, queues or alarms first"}
		}
		if err != nil {
			return err
		}
		c, err := m.cellOf(ctx, os, pv, region)
		if err != nil {
			return err
		}
		if pv.Status == store.ValkeyDeleting || c.Status == store.ValkeyDeleting {
			return errDeleting
		}
		svc, err := os.Service(ctx, c.ServiceID)
		if err != nil {
			return err
		}
		if prev = svc.Replicas; prev == members {
			return nil
		}
		if prev > 1 && members == 1 {
			return &Error{Status: http.StatusConflict, Code: "conflict", Message: "a KV store with several members cannot go back to one; choose 3 or 5"}
		}
		next := *svc
		next.Replicas = members
		next.Command = startCommand(c.MemoryLimitMB) // older Valkeys started without member support
		if err := os.UpdateService(ctx, &next); err != nil {
			return err
		}
		_, err = m.queue(ctx, os, projectID, svc.ID, by, fmt.Sprintf("Deployment queued: the project's KV store moves to %d members", members))
		return err
	})
	if err != nil {
		return 0, err
	}
	if prev != members && m.Deploys != nil {
		m.Deploys.Kick()
	}
	return prev, nil
}

// RegionCheck validates and evaluates a deployment region list for the project's Valkey service
// (the API owns the rules: format, node labels, placement plan). It runs under the project lock
// inside the transaction with the stored service; it returns the list to save and whether
// applying it needs a deployment (requirement redeploy or replication). An error refuses the
// change and nothing is saved.
type RegionCheck func(ctx context.Context, st store.Store, svc *core.Service) (regions []string, deploy bool, err error)

// SetRegions changes the deployment regions of the project's Valkey (ARCHITECTURE §10
// "Deployment regions") and, when check says so, queues its deployment like a member change.
// It returns the previous and the saved list.
func (m *Manager) SetRegions(ctx context.Context, orgID, projectID string, check RegionCheck, by string) (prev, next []string, err error) {
	unlock := m.lock(projectID)
	defer unlock()
	queued := false
	err = m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if _, err := os.Project(ctx, projectID); err != nil {
			return err // another org's project is not found
		}
		pv, err := os.ProjectValkey(ctx, projectID)
		if errors.Is(err, core.ErrNotFound) {
			return &Error{Status: http.StatusConflict, Code: "conflict", Message: "the project has no KV store; turn on KV, queues or alarms first"}
		}
		if err != nil {
			return err
		}
		if pv.Status == store.ValkeyDeleting {
			return errDeleting
		}
		if pv.Mode == core.ValkeyRegional {
			return &Error{Status: http.StatusConflict, Code: "conflict", Message: "the regions of a regional KV store follow its mode and region list; change those instead"}
		}
		svc, err := os.Service(ctx, pv.ServiceID)
		if err != nil {
			return err
		}
		prev = slices.Clone(svc.DeploymentRegions)
		if prev == nil {
			prev = []string{}
		}
		regions, deploy, err := check(ctx, st, svc)
		if err != nil {
			return err
		}
		if next = regions; next == nil {
			next = []string{}
		}
		if slices.Equal(prev, next) {
			return nil
		}
		upd := *svc
		upd.DeploymentRegions = slices.Clone(next)
		if err := os.UpdateService(ctx, &upd); err != nil {
			return err
		}
		if !deploy {
			return nil
		}
		queued = true
		_, err = m.queue(ctx, os, projectID, svc.ID, by, "Deployment queued: the project's KV store moves into its deployment regions")
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if queued && m.Deploys != nil {
		m.Deploys.Kick()
	}
	return prev, next, nil
}

// redeploy retries a failed Valkey cell (the home cell, or a regional one).
func (m *Manager) redeploy(ctx context.Context, orgID string, c *cell, by string) error {
	os := m.Store.Org(orgID)
	if _, err := m.target(ctx, os, c.ProjectValkey); err == nil && !m.deploying(ctx, os, c) {
		// An ACL initialization failure does not need to replace a healthy stateful container.
		m.makeReady(ctx, os, c)
		return nil
	}
	err := m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if _, err := m.queue(ctx, os, c.ProjectID, c.ServiceID, by, "Deployment queued: retrying the project's KV store"+c.suffix()); err != nil {
			return err
		}
		return m.setStatus(ctx, os, c, []string{store.ValkeyFailed}, store.ValkeyProvisioning, "")
	})
	if err != nil {
		return err
	}
	if m.Deploys != nil {
		m.Deploys.Kick()
	}
	return nil
}

func prodEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return &envs[i], nil
		}
	}
	return nil, fmt.Errorf("production environment of %s: %w", projectID, core.ErrNotFound)
}

// queue stores a queued production deployment of the Valkey (cancelling an older queued one).
func (m *Manager) queue(ctx context.Context, os store.OrgStore, projectID, serviceID, by, msg string) (*core.Deployment, error) {
	env, err := prodEnv(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	older, err := os.Deployments(ctx, serviceID, env.ID, 20)
	if err != nil {
		return nil, err
	}
	d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: serviceID, EnvironmentID: env.ID, Trigger: "manual",
		Status: core.DeployQueued, CreatedBy: by, CreatedAt: m.now()}
	if err := os.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	for _, o := range older {
		if o.Status == core.DeployQueued {
			if err := os.UpdateDeploymentStatus(ctx, o.ID, core.DeployQueued, core.DeployCancelled, "superseded by "+d.ID, m.now()); err != nil && !errors.Is(err, core.ErrConflict) {
				return nil, err
			}
		}
	}
	return d, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: m.now(), Status: core.DeployQueued, Message: msg})
}

// target is where the project's Valkey runs now: the primary (admin commands, INFO, the KV
// browser and queue management), every running member (ACLs, which do not replicate) and the
// address agents send clients to (the HAProxy that follows the primary, for several members).
type target struct {
	nodeID, containerID, backend string
	members                      []member // the primary first
	replicated                   bool     // runs several members (databases.Replicated)
	acks                         int      // replicas a durable write waits for: a majority with the primary
	// proxied: a healthy HAProxy proxy serves the members (backend is one); without one the
	// agents' forwarders follow the primary themselves (forwarder mode).
	proxied bool
}

type member struct{ nodeID, containerID, addr string }

// forwarded lists the members for EnvKV/EnvQueues.members when the agents follow the primary
// themselves: several members and no proxy. nil otherwise (backend alone, as before).
func (t *target) forwarded() []*agentpb.DatabaseBackend {
	if !t.replicated || t.proxied || len(t.members) < 2 {
		return nil
	}
	var out []*agentpb.DatabaseBackend
	for _, mb := range t.members {
		if mb.addr != "" {
			out = append(out, &agentpb.DatabaseBackend{Addr: mb.addr, NodeId: mb.nodeID})
		}
	}
	return out
}

// key names the running members; a change means some member has not had the users applied.
func (t *target) key() string {
	ids := make([]string, len(t.members))
	for i, mb := range t.members {
		ids[i] = mb.containerID
	}
	sort.Strings(ids)
	return strings.Join(ids, "+")
}

// target finds the Valkey's serving instances: healthy, with a container, in production.
func (m *Manager) target(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey) (*target, error) {
	env, err := prodEnv(ctx, os, pv.ProjectID)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, pv.ServiceID)
	if err != nil {
		return nil, err
	}
	insts, err := os.ServiceInstances(ctx, pv.ServiceID, env.ID)
	if err != nil {
		return nil, err
	}
	sort.Slice(insts, func(i, j int) bool { return insts[i].CreatedAt.After(insts[j].CreatedAt) })
	if !databases.Replicated(svc) {
		for _, i := range insts {
			if i.State == core.InstanceHealthy && i.ContainerID != "" && i.NodeID != "" && i.BackendAddr != "" {
				return &target{nodeID: i.NodeID, containerID: i.ContainerID, backend: i.BackendAddr,
					members: []member{{i.NodeID, i.ContainerID, i.BackendAddr}}}, nil
			}
		}
		return nil, ErrNotReady
	}
	primary, err := databases.MemberInstance(ctx, os, svc, env.ID, core.DBPrimary)
	if err != nil {
		return nil, err
	}
	if primary == nil {
		return nil, ErrNotReady
	}
	t := &target{nodeID: primary.NodeID, containerID: primary.ContainerID, members: []member{{primary.NodeID, primary.ContainerID, primary.BackendAddr}}, replicated: true,
		acks: max(databases.WriteQuorum("redis", svc.Replicas), 1)}
	var stale string
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.ContainerID == "" || i.NodeID == "" {
			continue
		}
		switch {
		case i.Member == databases.ProxyMember:
			if t.backend != "" || i.BackendAddr == "" {
				continue
			}
			t.proxied = true
			// Every node is sent the same address, so a proxy on a lost node would cut KV and
			// queues off everywhere while another proxy still follows the primary.
			if n, err := m.Store.System().Node(ctx, i.NodeID); err == nil && n.Status == core.NodeOnline {
				t.backend = i.BackendAddr // the newest proxy on a reachable node
			} else if stale == "" {
				stale = i.BackendAddr
			}
		case i.ContainerID != primary.ContainerID:
			t.members = append(t.members, member{i.NodeID, i.ContainerID, i.BackendAddr})
		}
	}
	if t.backend == "" {
		t.backend = stale
	}
	if t.backend == "" {
		// A single copy becoming member 0 serves its clients itself until a proxy runs.
		t.backend = primary.BackendAddr
	}
	if t.backend == "" {
		return nil, ErrNotReady
	}
	return t, nil
}

// exec runs admin commands in the project's Valkey primary through its node's agent.
func (m *Manager) exec(ctx context.Context, t *target, cmds ...[]string) ([]*agentpb.ValkeyReply, error) {
	return m.execOn(ctx, member{nodeID: t.nodeID, containerID: t.containerID}, cmds...)
}

func (m *Manager) execOn(ctx context.Context, mb member, cmds ...[]string) ([]*agentpb.ValkeyReply, error) {
	if m.Agents == nil {
		return nil, ErrNotReady
	}
	req := &agentpb.ValkeyExec{ContainerId: mb.containerID}
	for _, c := range cmds {
		vc := &agentpb.ValkeyCommand{}
		for _, a := range c {
			vc.Args = append(vc.Args, []byte(a))
		}
		req.Commands = append(req.Commands, vc)
	}
	return m.execRawOn(ctx, mb.nodeID, req)
}

func (m *Manager) execRaw(ctx context.Context, t *target, req *agentpb.ValkeyExec) ([]*agentpb.ValkeyReply, error) {
	return m.execRawOn(ctx, t.nodeID, req)
}

func (m *Manager) execRawOn(ctx context.Context, nodeID string, req *agentpb.ValkeyExec) ([]*agentpb.ValkeyReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := m.Agents.Send(ctx, nodeID, &agentpb.PanelMessage{RequestId: ids.New("vkx"), Cmd: &agentpb.PanelMessage_Valkey{Valkey: req}})
	if err != nil {
		return nil, fmt.Errorf("valkey on its node: %w", err)
	}
	if !res.GetOk() {
		return nil, fmt.Errorf("valkey: %s", res.GetError())
	}
	replies := res.GetValkey().GetReplies()
	if len(replies) != len(req.GetCommands()) {
		return nil, errors.New("valkey: the agent answered a different number of replies")
	}
	return replies, nil
}

// UserName is the ACL user of an environment.
func UserName(envID string) string { return "env-" + envID }

// Prefix is the key and channel prefix of an environment.
func Prefix(envID string) string { return "e:" + envID + ":" }

// UserPrefix preserves legacy namespaces. New preview users get a unique generation, so a
// delayed cleanup or old cached ACL update can only touch that generation after resume.
func UserPrefix(u *store.ValkeyUser) string {
	if generation, ok := strings.CutPrefix(u.Username, UserName(u.EnvironmentID)+"-g-"); ok && generation != "" {
		return "e-g:" + u.EnvironmentID + ":" + generation + ":"
	}
	return Prefix(u.EnvironmentID)
}

// userRules confine an environment's ACL user to its prefix and keep it away from everything
// that is global to the instance: administration, other environments' key names (KEYS, SCAN,
// RANDOMKEY and DBSIZE are not filtered by key patterns), channel lists, functions and the
// script cache. Valkey checks commands inside scripts against the same rules.
func userRules(p, passwordSHA256 string) []string {
	return []string{"reset", "on", "#" + passwordSHA256, "~" + p + "*", "resetchannels", "&" + p + "*",
		"+@all", "-@admin", "-@dangerous",
		"-keys", "-scan", "-randomkey", "-dbsize", "-pubsub", "-function", "-script|flush", "-script|kill",
		"-acl", "-config", "-debug", "-shutdown", "-module", "-flushall", "-flushdb", "-swapdb", "-monitor",
		"-memory|doctor", "-memory|stats", "-memory|malloc-stats", "-memory|purge", "-client|list", "-client|kill"}
}

func passwordHash(pw []byte) string {
	h := sha256.Sum256(pw)
	return hex.EncodeToString(h[:])
}

// ensureUser returns the environment's ACL user and password, creating them on first use.
// A new user is applied to a running Valkey right away (best effort; the reconcile retries).
func (m *Manager) ensureUser(ctx context.Context, os store.OrgStore, env *core.Environment, pv *store.ProjectValkey) (*store.ValkeyUser, []byte, error) {
	unlock := m.lock(env.ProjectID)
	defer unlock()
	current, err := os.Environment(ctx, env.ID)
	if err != nil {
		return nil, nil, err
	}
	if current.ProjectID != pv.ProjectID || current.Status.RemovesData() {
		return nil, nil, core.ErrNotFound
	}
	fresh, err := os.ProjectValkey(ctx, pv.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	if fresh.ServiceID != pv.ServiceID || fresh.Status == store.ValkeyDeleting {
		return nil, nil, ErrNotReady
	}
	return m.ensureUserLocked(ctx, os, current, fresh)
}

func (m *Manager) ensureUserLocked(ctx context.Context, os store.OrgStore, env *core.Environment, pv *store.ProjectValkey) (*store.ValkeyUser, []byte, error) {
	env, err := capabilityscope.Resolve(ctx, os, env.ProjectID, env.ID)
	if err != nil {
		return nil, nil, err
	}
	u, err := os.ValkeyUser(ctx, env.ID)
	if errors.Is(err, core.ErrNotFound) {
		pw := []byte(databases.Password(32))
		c, n, serr := m.Box.SealOrgSecret(ctx, os.OrgID(), UserPurpose, env.ID, pw)
		if serr != nil {
			return nil, nil, serr
		}
		username := UserName(env.ID)
		if env.Kind == core.EnvPreview {
			username += "-g-" + ids.Random(20)
		}
		u, err = os.CreateValkeyUser(ctx, &store.ValkeyUser{EnvironmentID: env.ID, Username: username, Cipher: c, Nonce: n, CreatedAt: m.now()})
		if err == nil && pv.Status == store.ValkeyReady {
			m.applyNewUser(ctx, os, pv, env.ID)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	pw, err := m.Box.OpenOrgSecret(ctx, os.OrgID(), UserPurpose, u.EnvironmentID, u.Cipher, u.Nonce)
	if err != nil {
		return nil, nil, err
	}
	return u, pw, nil
}

// applyUsers writes every environment user of the project into Valkey (and removes the users
// and the keys of environments that are gone), then saves the ACL file. It returns the
// fingerprint of what it applied. A regional cell other than home gets the users of the
// production environment and of previews that share its scope only: a preview with its own user
// uses the home cell (docs/proposals/regional-platform-services.md §2.2).
func (m *Manager) applyUsers(ctx context.Context, os store.OrgStore, c *cell, t *target) (string, error) {
	pv := c.ProjectValkey
	users, err := os.ValkeyUsers(ctx, pv.ProjectID)
	if err != nil {
		return "", err
	}
	envs, err := os.Environments(ctx, pv.ProjectID)
	if err != nil {
		return "", err
	}
	live, deferredCleanup := liveEnvs(envs, c.Home)
	var cmds [][]string
	var gone []store.ValkeyUser
	fp := []string{""} // the members applied to, filled in below
	for _, u := range users {
		if !live[u.EnvironmentID] {
			if deferredCleanup[u.EnvironmentID] {
				continue
			}
			gone = append(gone, u)
			continue
		}
		pw, err := m.Box.OpenOrgSecret(ctx, os.OrgID(), UserPurpose, u.EnvironmentID, u.Cipher, u.Nonce)
		if err != nil {
			return "", err
		}
		h := passwordHash(pw)
		cmds = append(cmds, append([]string{"ACL", "SETUSER", u.Username}, userRules(UserPrefix(&u), h)...))
		fp = append(fp, u.Username+"="+h[:12])
	}
	for _, u := range gone {
		// Deleting a user disconnects its clients; its keys go with it.
		cmds = append(cmds, []string{"ACL", "DELUSER", u.Username})
	}
	if pw, err := m.adminPassword(ctx, os, pv); err != nil {
		m.log().Warn("valkey forwarder probe user: could not read the admin password", "project", pv.ProjectID)
	} else if pw != "" {
		// The agents' forwarders probe every member with ROLE as this user (the start script
		// writes the same line; this updates running members without a restart).
		h := core.RedisProbePasswordHash(pw)
		cmds = append(cmds, append([]string{"ACL", "SETUSER", core.RedisProbeUser, "reset", "on", "#" + h}, strings.Fields(core.RedisProbeRules)...))
		fp = append(fp, core.RedisProbeUser+"="+h[:12])
	}
	cmds = append(cmds, []string{"ACL", "SAVE"})
	// ACLs do not replicate: every member gets them, so a promoted replica lets the same users
	// in. The primary must take them; a replica that does not is left out of the fingerprint,
	// so the next reconcile tries it again.
	applied := &target{}
	for i, mb := range t.members {
		err := m.applyOn(ctx, mb, cmds)
		if err != nil && i == 0 {
			return "", err
		}
		if err != nil {
			m.log().Warn("valkey users on a replica", "project", pv.ProjectID, "err", err)
			continue
		}
		applied.members = append(applied.members, mb)
	}
	fp[0] = applied.key()
	return strings.Join(fp, ","), nil
}

// variableResolver resolves a service's variables (secrets.Box, which is what Box is in
// production); the probe user and forwarder entries need the Valkey's admin password.
type variableResolver interface {
	Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
}

// adminPassword is the Valkey's REDIS_PASSWORD in production ("" when Box cannot resolve
// variables). It never leaves the panel except as the derived probe password.
func (m *Manager) adminPassword(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey) (string, error) {
	r, ok := m.Box.(variableResolver)
	if !ok {
		return "", nil
	}
	env, err := prodEnv(ctx, os, pv.ProjectID)
	if err != nil {
		return "", err
	}
	vars, _, err := r.Resolve(ctx, os, env.ID, pv.ServiceID)
	if err != nil {
		return "", err
	}
	return vars[passwordEnv], nil
}

// forwarderProbe is the probe the agents follow a multi-member Valkey's primary with when no
// proxy serves it (nil otherwise, or when the admin password cannot be read: the backend alone,
// the recorded primary, is then used as before).
func (m *Manager) forwarderProbe(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey, t *target) ([]*agentpb.DatabaseBackend, *agentpb.RedisProbe) {
	members := t.forwarded()
	if members == nil {
		return nil, nil
	}
	pw, err := m.adminPassword(ctx, os, pv)
	if err != nil || pw == "" {
		return nil, nil
	}
	return members, &agentpb.RedisProbe{User: core.RedisProbeUser, Password: core.RedisProbePassword(pw)}
}

func (m *Manager) applyOn(ctx context.Context, mb member, cmds [][]string) error {
	replies, err := m.execOn(ctx, mb, cmds...)
	if err != nil {
		return err
	}
	for i, r := range replies {
		if r.GetError() != "" {
			return fmt.Errorf("valkey: %s: %s", cmds[i][0]+" "+cmds[i][1], r.GetError())
		}
	}
	return nil
}

// unlinkPrefixScript removes every key matching ARGV[1] (a closed environment's prefix).
const unlinkPrefixScript = `local c = "0"
local n = 0
repeat
  local r = redis.call("SCAN", c, "MATCH", ARGV[1], "COUNT", 1000)
  c = r[1]
  for _, k in ipairs(r[2]) do
    redis.call("UNLINK", k)
    n = n + 1
  end
until c == "0"
return n`

// usedMemory reads used_memory from INFO memory.
func (m *Manager) usedMemory(ctx context.Context, t *target) (int64, error) {
	r, err := m.exec(ctx, t, []string{"INFO", "memory"})
	if err != nil {
		return 0, err
	}
	if r[0].GetError() != "" {
		return 0, errors.New("valkey: " + r[0].GetError())
	}
	for l := range strings.SplitSeq(string(r[0].GetStr()), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "used_memory:"); ok {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, errors.New("valkey: no used_memory in INFO")
}

// verifyPersistence surfaces AOF failures in the existing Valkey status. Cached
// agents still enforce WAITAOF themselves, including while the panel is offline.
func (m *Manager) verifyPersistence(ctx context.Context, os store.OrgStore, c *cell, t *target) bool {
	replies, err := m.exec(ctx, t, []string{"INFO", "persistence"})
	if err != nil || len(replies) != 1 || replies[0].GetError() != "" {
		err = errors.New("Valkey AOF health could not be verified")
	} else {
		err = valkey.CheckPersistence(string(replies[0].GetStr()))
	}
	if err == nil {
		return true
	}
	if c.Status != store.ValkeyFailed || c.Error != err.Error() {
		if serr := m.setStatus(ctx, os, c, []string{store.ValkeyProvisioning, store.ValkeyReady, store.ValkeyFailed}, store.ValkeyFailed, err.Error()); serr == nil {
			m.pushProject(ctx, os.OrgID(), c.ProjectID)
		}
	}
	return false
}

// BackendsChanged re-pushes the project's KV and queue entries when its Valkey's proxies stop
// being the entry point outside a finished deployment (deploy.Hooks.DatabaseBackendsChanged).
func (m *Manager) BackendsChanged(orgID string, svc core.Service, env core.Environment) {
	if svc.Platform != core.PlatformValkey || env.Kind != core.EnvProduction {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m.pushProject(ctx, orgID, svc.ProjectID)
}

// DeploymentFinished follows the Valkey's deployments (deploy.Hooks.Finished): live makes it
// ready once the environment users are applied, failed records the reason.
func (m *Manager) DeploymentFinished(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string) {
	if svc.Platform != core.PlatformValkey || env.Kind != core.EnvProduction {
		return
	}
	m.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		unlock := m.lock(svc.ProjectID)
		defer unlock()
		os := m.Store.Org(orgID)
		pv, err := os.ProjectValkey(ctx, svc.ProjectID)
		if err != nil || pv.Status == store.ValkeyDeleting {
			return
		}
		c, err := m.cellOfService(ctx, os, pv, svc.ID)
		if err != nil || c.Status == store.ValkeyDeleting {
			return
		}
		switch status {
		case core.DeployLive:
			m.makeReady(ctx, os, c)
		case core.DeployFailed:
			if c.Status == store.ValkeyProvisioning {
				if msg == "" {
					msg = "the deployment failed"
				}
				_ = m.setStatus(ctx, os, c, []string{store.ValkeyProvisioning}, store.ValkeyFailed, msg)
			}
		}
	})
}

// makeReady applies the users of every live environment and marks the Valkey ready. Called
// with the project's lock held.
func (m *Manager) makeReady(ctx context.Context, os store.OrgStore, c *cell) {
	ctx, cancel := context.WithTimeout(ctx, ReadinessTimeout)
	defer cancel()
	t, err := m.target(ctx, os, c.ProjectValkey)
	if err != nil {
		m.readinessFailed(ctx, os, c, "The KV container is not reachable after deployment. Check the node connection and retry.")
		return
	}
	if !m.verifyPersistence(ctx, os, c, t) {
		return
	}
	if err := m.ensureAllUsers(ctx, os, c.ProjectValkey); err != nil {
		m.log().Warn("valkey users", "project", c.ProjectID, "region", c.Region, "err", err)
		m.readinessFailed(ctx, os, c, "Could not initialize KV environment credentials. Retry; existing data is retained.")
		return
	}
	fp, err := m.applyUsers(ctx, os, c, t)
	if err != nil {
		m.log().Warn("valkey users", "project", c.ProjectID, "region", c.Region, "err", err)
		m.readinessFailed(ctx, os, c, "Could not apply KV access permissions (initialization limit: 60s; each node command: 30s). Check the node and retry; existing data is retained.")
		return
	}
	m.setApplied(c.key(), fp)
	if c.Status != store.ValkeyReady {
		if err := m.setStatus(ctx, os, c, []string{store.ValkeyProvisioning, store.ValkeyFailed}, store.ValkeyReady, ""); err != nil {
			return
		}
	}
	m.pushProject(ctx, os.OrgID(), c.ProjectID) // a new backend address
}

func (m *Manager) readinessFailed(ctx context.Context, os store.OrgStore, c *cell, message string) {
	// Persist the failure even when the initialization budget has expired. Never persist the
	// raw agent error: a server response can include credentials or user data.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if c.Status == store.ValkeyFailed && c.Error == message {
		return
	}
	if err := m.setStatus(ctx, os, c, []string{store.ValkeyProvisioning, store.ValkeyReady, store.ValkeyFailed}, store.ValkeyFailed, message); err != nil {
		m.log().Warn("record valkey initialization failure", "project", c.ProjectID, "region", c.Region, "err", err)
	}
}

// ensureAllUsers gives every live environment of the project a user, so previews that exist
// already work as soon as the Valkey is ready.
func (m *Manager) ensureAllUsers(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey) error {
	envs, err := os.Environments(ctx, pv.ProjectID)
	if err != nil {
		return err
	}
	cur := *pv
	cur.Status = store.ValkeyProvisioning // ensureUser must not apply one by one here
	for i := range envs {
		if envs[i].Status.RemovesData() {
			continue
		}
		if _, _, err := m.ensureUserLocked(ctx, os, &envs[i], &cur); err != nil {
			return err
		}
	}
	return nil
}

// setApplied records the fingerprint of the users applied to a cell (cell.key: the project id
// for the home cell, project/region for the others).
func (m *Manager) setApplied(key, fp string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.applied == nil {
		m.applied = map[string]string{}
	}
	if fp == "" {
		delete(m.applied, key)
	} else {
		m.applied[key] = fp
	}
}

func (m *Manager) appliedFP(key string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applied[key]
}

// startTeardown deletes the project's Valkey in the background: every cell's service, then the
// home service, then the rows and users.
func (m *Manager) startTeardown(orgID, projectID, serviceID string) {
	m.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		m.teardown(ctx, orgID, projectID, serviceID)
	})
}

// beginTeardown marks key as being torn down; false when another call already does it.
func (m *Manager) beginTeardown(key string) (end func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tearing == nil {
		m.tearing = map[string]bool{}
	}
	if m.tearing[key] {
		return nil, false
	}
	m.tearing[key] = true
	return func() {
		m.mu.Lock()
		delete(m.tearing, key)
		m.mu.Unlock()
	}, true
}

// deleteService removes a hidden service with its containers and volumes. False while it cannot
// (the caller leaves the row "deleting" and the reconcile tries again).
func (m *Manager) deleteService(ctx context.Context, orgID, projectID, serviceID string) bool {
	_, err := m.Store.Org(orgID).Service(ctx, serviceID)
	switch {
	case err != nil:
		return true // already gone
	case m.Teardown == nil:
		return false
	}
	if _, err := m.Teardown.DeleteService(ctx, orgID, serviceID); err != nil {
		m.log().Warn("delete project valkey", "project", projectID, "service", serviceID, "err", err)
		return false
	}
	return true
}

func (m *Manager) teardown(ctx context.Context, orgID, projectID, serviceID string) {
	end, ok := m.beginTeardown(projectID)
	if !ok {
		return // the other call finishes it
	}
	defer end()
	os := m.Store.Org(orgID)
	// The cells go first: deleting the project's row deletes theirs, which would orphan their
	// services.
	if cells, err := os.ProjectValkeyCells(ctx, projectID); err == nil {
		for _, c := range cells {
			if !m.deleteService(ctx, orgID, projectID, c.ServiceID) {
				return // still "deleting": the reconcile tries again
			}
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		m.log().Warn("project valkey cells", "project", projectID, "err", err)
		return
	}
	if !m.deleteService(ctx, orgID, projectID, serviceID) {
		return
	}
	unlock := m.lock(projectID)
	defer unlock()
	pv, err := os.ProjectValkey(ctx, projectID)
	if err != nil || pv.ServiceID != serviceID || pv.Status != store.ValkeyDeleting {
		return
	}
	cells, _ := os.ProjectValkeyCells(ctx, projectID)
	if err := os.DeleteProjectValkey(ctx, projectID); err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log().Warn("delete project valkey row", "project", projectID, "err", err)
		return
	}
	m.setApplied(projectID, "")
	for _, c := range cells {
		m.setApplied(projectID+"/"+c.Region, "")
	}
	m.log().Info("project valkey deleted", "org", orgID, "project", projectID, "service", serviceID)
	m.pushProject(ctx, orgID, projectID)
}

// startCellTeardown deletes one regional cell in the background (its row is "deleting").
func (m *Manager) startCellTeardown(orgID, projectID, region, serviceID string) {
	m.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		m.teardownCell(ctx, orgID, projectID, region, serviceID)
	})
}

func (m *Manager) teardownCell(ctx context.Context, orgID, projectID, region, serviceID string) {
	key := projectID + "/" + region
	end, ok := m.beginTeardown(key)
	if !ok {
		return
	}
	defer end()
	if !m.deleteService(ctx, orgID, projectID, serviceID) {
		return
	}
	unlock := m.lock(projectID)
	defer unlock()
	os := m.Store.Org(orgID)
	c, err := os.ProjectValkeyCell(ctx, projectID, region)
	if err != nil || c.ServiceID != serviceID || c.Status != store.ValkeyDeleting {
		return // the region was added again meanwhile, or the project's teardown took it
	}
	if err := os.DeleteProjectValkeyCell(ctx, projectID, region); err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log().Warn("delete project valkey cell row", "project", projectID, "region", region, "err", err)
		return
	}
	m.setApplied(key, "")
	m.log().Info("project valkey cell deleted", "org", orgID, "project", projectID, "region", region, "service", serviceID)
	m.pushProject(ctx, orgID, projectID)
}

// Run reconciles every project Valkey every interval until ctx ends: finishes interrupted
// deletes, notices a Valkey (or a regional cell) that became ready or lost its deployment,
// applies environment users when they or the container changed (new previews, closed previews,
// a recreate), and records memory use.
func (m *Manager) Run(ctx context.Context, every time.Duration) error {
	if every <= 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.Reconcile(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Reconcile runs one pass.
func (m *Manager) Reconcile(ctx context.Context) {
	all, err := m.Store.System().ProjectValkeys(ctx)
	if err != nil {
		m.log().Warn("valkey reconcile", "err", err)
		return
	}
	for _, v := range all {
		if ctx.Err() != nil {
			return
		}
		m.reconcileOne(ctx, v)
	}
}

func (m *Manager) reconcileOne(ctx context.Context, v store.ProjectValkey) {
	os := m.Store.Org(v.OrgID)
	if v.Status == store.ValkeyDeleting {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		m.teardown(ctx, v.OrgID, v.ProjectID, v.ServiceID)
		return
	}
	unlock := m.lock(v.ProjectID)
	defer unlock()
	pv, err := os.ProjectValkey(ctx, v.ProjectID)
	if err != nil || pv.Status == store.ValkeyDeleting {
		return
	}
	cells, err := m.cells(ctx, os, pv)
	if err != nil {
		m.log().Warn("valkey cells", "project", v.ProjectID, "err", err)
		return
	}
	// One cell's trouble never holds up another's: each has its own time budget.
	for _, c := range cells {
		if ctx.Err() != nil {
			return
		}
		if c.Status == store.ValkeyDeleting {
			m.startCellTeardown(v.OrgID, c.ProjectID, c.Region, c.ServiceID)
			continue
		}
		m.reconcileCell(ctx, os, c)
	}
}

func (m *Manager) reconcileCell(ctx context.Context, os store.OrgStore, c *cell) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	t, err := m.target(ctx, os, c.ProjectValkey)
	if err != nil {
		if (c.Status == store.ValkeyProvisioning || c.Status == store.ValkeyReady) && !m.deploying(ctx, os, c) {
			_ = m.setStatus(ctx, os, c, []string{store.ValkeyProvisioning, store.ValkeyReady}, store.ValkeyFailed,
				"the KV store has no healthy instance; check the deployment and retry")
		}
		return
	}
	if !m.verifyPersistence(ctx, os, c, t) {
		return
	}
	if c.Status != store.ValkeyReady || m.needsApply(ctx, os, c, t) {
		m.makeReady(ctx, os, c)
	}
	if used, err := m.usedMemory(ctx, t); err != nil {
		m.readinessFailed(ctx, os, c, "The KV store is unreachable on its node. Existing data is retained; connectivity will be checked again automatically.")
	} else if used != c.UsedBytes {
		_ = m.setUsage(ctx, os, c, used)
	}
}

// deploying reports whether a deployment of the Valkey cell is queued or in progress.
func (m *Manager) deploying(ctx context.Context, os store.OrgStore, c *cell) bool {
	env, err := prodEnv(ctx, os, c.ProjectID)
	if err != nil {
		return false
	}
	ds, err := os.Deployments(ctx, c.ServiceID, env.ID, 5)
	if err != nil {
		return true // unknown: do not fail it
	}
	for _, d := range ds {
		if !d.Status.Terminal() {
			return true
		}
	}
	return false
}

// liveEnvs classifies the environments for applyUsers and needsApply: live ones get a user, an
// archiving one keeps its user until it is archived (deferred cleanup). Outside the home cell
// previews are left out: a preview with its own user uses the home cell only.
func liveEnvs(envs []core.Environment, home bool) (live, deferredCleanup map[string]bool) {
	live, deferredCleanup = map[string]bool{}, map[string]bool{}
	for _, e := range envs {
		if e.Status == core.EnvArchiving || e.Status == core.EnvArchived {
			deferredCleanup[e.ID] = true
		}
		if !e.Status.RemovesData() && (home || e.Kind != core.EnvPreview) {
			live[e.ID] = true
		}
	}
	return live, deferredCleanup
}

// needsApply compares the users that should exist (and the container) with the last apply.
func (m *Manager) needsApply(ctx context.Context, os store.OrgStore, c *cell, t *target) bool {
	last := m.appliedFP(c.key())
	if k := t.key(); last == "" || !strings.HasPrefix(last, k+",") && last != k {
		return true
	}
	users, err := os.ValkeyUsers(ctx, c.ProjectID)
	if err != nil {
		return false
	}
	envs, err := os.Environments(ctx, c.ProjectID)
	if err != nil {
		return false
	}
	live, _ := liveEnvs(envs, c.Home)
	for _, e := range envs {
		if live[e.ID] && !hasUser(users, e.ID) {
			return true // a new environment
		}
	}
	n := 0
	for _, u := range users {
		if !live[u.EnvironmentID] {
			if c.Home {
				return true // a closed preview
			}
			if e := envByID(envs, u.EnvironmentID); e == nil || e.Kind != core.EnvPreview {
				return true // another cell's user of a closed environment
			}
			continue // a preview's user: it lives in the home cell only
		}
		n++
	}
	return strings.Count(last, ",") != n
}

func envByID(envs []core.Environment, id string) *core.Environment {
	for i := range envs {
		if envs[i].ID == id {
			return &envs[i]
		}
	}
	return nil
}

func hasUser(us []store.ValkeyUser, envID string) bool {
	for _, u := range us {
		if u.EnvironmentID == envID {
			return true
		}
	}
	return false
}
