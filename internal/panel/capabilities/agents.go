package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/store"
)

// Platform variables of kv (docs/API.md "KV from an app"). Users cannot set BERTH_* keys.
const (
	EnvKVURL    = "BERTH_KV_URL"
	EnvKVPrefix = "BERTH_KV_PREFIX"
	// EnvKVReadURL is the read-only endpoint (docs/PLATFORM-SERVICES.md "Nearby reads"): the
	// agent forwards it to a nearby member of the node's KV cell. It may lag the primary and
	// only a replica refuses writes. Set for nodes whose agent serves it.
	EnvKVReadURL = "BERTH_KV_READ_URL"
)

// ReadPlaceholderHost stands in BERTH_KV_READ_URL for the agent's KV read port.
const ReadPlaceholderHost = "kv-read.berth.invalid:6379"

// PlaceholderHost stands in BERTH_KV_URL for the KV proxy's address, which only the agent knows
// (its gateway on the container's network); an agent without the proxy leaves it, and it does
// not resolve.
const PlaceholderHost = "kv.berth.invalid:6379"

// AgentsInner is the orchestrator's agent connection (deploy.Agents).
type AgentsInner interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
	Connected(nodeID string) bool
}

// Agents wraps the orchestrator's agent connection: the project's Valkey container gets the
// label the agent's ValkeyExec requires, and every other container of a project with kv on gets
// BERTH_KV_URL (its environment's ACL user) and BERTH_KV_PREFIX.
type Agents struct {
	Inner   AgentsInner
	Manager *Manager
}

func (a Agents) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	// Only an agent that serves the KV read port gets BERTH_KV_READ_URL (an older one ignores
	// kv_read_gateway and the app would see a name that does not resolve).
	readURL := false
	switch r, ok := a.Inner.(interface{ SupportsRegionalCells(nodeID string) bool }); {
	case a.Manager != nil && a.Manager.RegionalCells != nil:
		readURL = a.Manager.RegionalCells(nodeID) // the production chain wraps the registry several times
	case ok:
		readURL = r.SupportsRegionalCells(nodeID)
	}
	if run := cmd.GetRun(); run != nil && a.Manager != nil {
		if c := a.Manager.prepareRunOn(ctx, run, readURL); c != nil {
			cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_Run{Run: c}}
		}
	}
	if job := cmd.GetRunJob(); job.GetContainer() != nil && a.Manager != nil {
		if c := a.Manager.prepareRunOn(ctx, job.GetContainer(), readURL); c != nil && c.Labels[LabelPlatform] == "" {
			j := proto.Clone(job).(*agentpb.RunJob)
			j.Container = c
			cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_RunJob{RunJob: j}}
		}
	}
	return a.Inner.Send(ctx, nodeID, cmd)
}

func (a Agents) Subscribe(streamID string) (<-chan *agentpb.LogChunk, func()) {
	return a.Inner.Subscribe(streamID)
}

// Connected passes the registry's answer through (see config.Agents).
func (a Agents) Connected(nodeID string) bool { return a.Inner.Connected(nodeID) }

// prepareRun returns the changed RunContainer, or nil to send it as it is. A failure to add kv
// leaves the container without it (it still starts; the app sees no BERTH_KV_URL).
func (m *Manager) prepareRun(ctx context.Context, run *agentpb.RunContainer) *agentpb.RunContainer {
	return m.prepareRunOn(ctx, run, false)
}

// prepareRunOn is prepareRun for a node whose agent serves the KV read port when readURL.
func (m *Manager) prepareRunOn(ctx context.Context, run *agentpb.RunContainer, readURL bool) *agentpb.RunContainer {
	l := run.GetLabels()
	org, envID, svcID := l["berth.org"], l["berth.env"], l["berth.service"]
	if org == "" || envID == "" || svcID == "" {
		return nil
	}
	os := m.Store.Org(org)
	svc, err := os.Service(ctx, svcID)
	if err != nil {
		return nil
	}
	env, err := os.Environment(ctx, envID)
	if err != nil || env.ProjectID != svc.ProjectID || l["berth.project"] != "" && l["berth.project"] != env.ProjectID {
		return nil
	}
	if svc.Platform == core.PlatformValkey {
		c := proto.Clone(run).(*agentpb.RunContainer)
		c.Labels[LabelPlatform] = core.PlatformValkey
		return c
	}
	if svc.Platform != "" {
		return nil
	}
	var c *agentpb.RunContainer
	clone := func() {
		if c == nil {
			c = proto.Clone(run).(*agentpb.RunContainer)
			if c.Env == nil {
				c.Env = map[string]string{}
			}
		}
	}
	user, pw, err := m.kvAccess(ctx, os, env)
	if err != nil {
		m.log().Warn("kv for a new instance", "environment", envID, "err", err)
	}
	if user != nil {
		clone()
		u := url.URL{Scheme: "redis", User: url.UserPassword(user.Username, string(pw)), Host: PlaceholderHost, Path: "/0"}
		c.Env[EnvKVURL] = u.String()
		c.Env[EnvKVPrefix] = UserPrefix(user)
		c.KvGateway = true
		c.Redact = append(c.Redact, string(pw))
		if readURL {
			r := url.URL{Scheme: "redis", User: url.UserPassword(user.Username, string(pw)), Host: ReadPlaceholderHost, Path: "/0"}
			c.Env[EnvKVReadURL] = r.String()
			c.KvReadGateway = true
		}
	}
	scope, e := capabilityscope.Resolve(ctx, os, svc.ProjectID, env.ID)
	if e == nil {
		caps, _ := os.ProjectCapabilities(ctx, svc.ProjectID)
		if slices.Contains(caps, core.CapabilityQueues) {
			defs, e := os.Queues(ctx, scope.ID)
			if e != nil {
				m.log().Warn("queue bindings for instance", "service", svcID, "err", e)
			}
			bindings := map[string]string{}
			for _, q := range defs {
				if slices.Contains(q.BindingServiceIDs, svcID) {
					bindings[q.Name] = "/v1/queues/" + q.Name
				}
			}
			if len(bindings) > 0 {
				b, _ := json.Marshal(bindings)
				clone()
				c.Env["BERTH_QUEUE_BINDINGS"] = string(b)
			}
		}
	}
	return c
}

// kvAccess is the environment's user and password when kv is on for its project and the
// Valkey is not being deleted; nil user otherwise.
func (m *Manager) kvAccess(ctx context.Context, os store.OrgStore, env *core.Environment) (*store.ValkeyUser, []byte, error) {
	if env.Status.RemovesData() {
		return nil, nil, nil
	}
	caps, err := os.ProjectCapabilities(ctx, env.ProjectID)
	if err != nil || !slices.Contains(caps, core.CapabilityKV) {
		return nil, nil, err
	}
	pv, err := os.ProjectValkey(ctx, env.ProjectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil || pv.Status == store.ValkeyDeleting {
		return nil, nil, err
	}
	return m.ensureUser(ctx, os, env, pv)
}

// EnvKV is the kv entry of an environment's agent cache (config.Syncer): the Valkey's backend
// address and the environment's user. nil when kv is off for the project.
func (m *Manager) EnvKV(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvKV, error) {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != projectID {
		return nil, core.ErrNotFound
	}
	user, pw, err := m.kvAccess(ctx, os, env)
	if err != nil || user == nil {
		return nil, err
	}
	kv := &agentpb.EnvKV{ResourceEnvironmentId: user.EnvironmentID, User: user.Username, Password: string(pw), Prefix: UserPrefix(user)}
	pv, err := os.ProjectValkey(ctx, env.ProjectID)
	if err != nil {
		return nil, err
	}
	if pv.Status == store.ValkeyReady {
		if t, err := m.target(ctx, os, pv); err == nil {
			kv.Backend = t.backend
			kv.Members, kv.Probe = m.forwarderProbe(ctx, os, pv, t)
		}
	}
	return kv, nil
}
