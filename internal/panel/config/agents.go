package config

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Platform variables injected into every service container (docs/API.md "Reading config from
// an app"). Users cannot set BERTH_* variables, so these never collide.
const (
	EnvURL       = "BERTH_CONFIG_URL"
	EnvToken     = "BERTH_CONFIG_TOKEN"
	EnvEnrollURL = "BERTH_ENROLL_URL"
)

// enrollPath is the panel route an integration's app calls to enroll itself.
const enrollPath = "/api/v1/integrations/evumi/enroll"

// AgentsInner is the orchestrator's agent connection (deploy.Agents).
type AgentsInner interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
	Connected(nodeID string) bool
}

// Agents wraps the orchestrator's agent connection. Every RunContainer gets the environment's
// config URL and token, and the node gets the environment's config before the container starts.
type Agents struct {
	Inner   AgentsInner
	Service *Service
	Sync    *Syncer
	// InternalURL is an operator-configured HTTPS origin, validated by InternalURL.
	// It takes precedence over the public fallback; an agent's bridge listener still wins.
	InternalURL string
	// PublicURL is the panel's public URL (no path): BERTH_CONFIG_URL for nodes that do not
	// serve config.
	PublicURL string
	// PublicURLFunc, when set, is read instead of PublicURL (panelurl.Provider.URL): containers
	// started after a switch to the panel domain get the new URL.
	PublicURLFunc func() string
	// Wait bounds the pre-start push (default 10 s); a slow push never fails the deployment.
	Wait time.Duration
	// DatabaseHosts lists the shared preview database hostnames of an environment
	// (databases.Manager.EnvDatabaseHosts); nil: none.
	DatabaseHosts func(ctx context.Context, orgID, envID string) ([]string, error)
}

func (a Agents) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if run := cmd.GetRun(); run != nil && a.Service != nil {
		if c := a.prepare(ctx, nodeID, run); c != nil {
			cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_Run{Run: c}}
		}
	}
	// One-off jobs (Cron, predeploy) see the same config as the service's instances.
	if job := cmd.GetRunJob(); job.GetContainer() != nil && a.Service != nil {
		if c := a.prepare(ctx, nodeID, job.GetContainer()); c != nil {
			j := proto.Clone(job).(*agentpb.RunJob)
			j.Container = c
			cmd = &agentpb.PanelMessage{RequestId: cmd.GetRequestId(), Cmd: &agentpb.PanelMessage_RunJob{RunJob: j}}
		}
	}
	return a.Inner.Send(ctx, nodeID, cmd)
}

// prepare returns the RunContainer with the config variables, or nil to send it unchanged
// (labels missing, or no token: the app then has no config, but it still starts).
func (a Agents) prepare(ctx context.Context, nodeID string, run *agentpb.RunContainer) *agentpb.RunContainer {
	org, env := run.GetLabels()["berth.org"], run.GetLabels()["berth.env"]
	if org == "" || env == "" {
		return nil
	}
	tok, err := a.Service.Token(ctx, org, env)
	if err != nil {
		a.Service.log().Warn("config token for a new instance", "environment", env, "err", err)
		return nil
	}
	if a.Sync != nil {
		wait := a.Wait
		if wait == 0 {
			wait = 10 * time.Second
		}
		sctx, cancel := context.WithTimeout(ctx, wait)
		if err := a.Sync.EnsureEnv(sctx, nodeID, org, env); err != nil && ctx.Err() == nil {
			a.Service.log().Warn("config push before starting an instance", "node", nodeID, "environment", env, "err", err)
		}
		cancel()
	}
	c := proto.Clone(run).(*agentpb.RunContainer)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	c.Env[EnvURL] = a.PublicURL
	if a.PublicURLFunc != nil {
		c.Env[EnvURL] = strings.TrimRight(a.PublicURLFunc(), "/")
	}
	if a.InternalURL != "" {
		c.Env[EnvURL] = strings.TrimRight(a.InternalURL, "/")
	}
	c.Env[EnvToken] = tok
	if u := a.enrollURL(ctx, org, env, run.GetLabels()["berth.service"]); u != "" {
		c.Env[EnvEnrollURL] = u
	}
	c.ConfigGateway = true
	if a.DatabaseHosts != nil {
		hosts, err := a.DatabaseHosts(ctx, org, env)
		if err != nil {
			a.Service.log().Warn("shared preview database hosts for a new instance", "environment", env, "err", err)
		}
		c.DatabaseHosts = hosts
	}
	c.Redact = append(c.Redact, tok)
	return c
}

// enrollURL is the enrollment endpoint of an integration-managed service's production instance.
// Previews and other services get none.
func (a Agents) enrollURL(ctx context.Context, org, envID, svcID string) string {
	base := a.PublicURL
	if a.PublicURLFunc != nil {
		base = a.PublicURLFunc()
	}
	base = strings.TrimRight(base, "/")
	if base == "" || svcID == "" {
		return ""
	}
	os := a.Service.Store.Org(org)
	svc, err := os.Service(ctx, svcID)
	if err != nil {
		a.logEnrollLookup(err, svcID)
		return ""
	}
	if svc.Integration != "evumi" {
		return ""
	}
	e, err := os.Environment(ctx, envID)
	if err != nil {
		a.logEnrollLookup(err, envID)
		return ""
	}
	if e.Kind != core.EnvProduction {
		return ""
	}
	return base + enrollPath
}

func (a Agents) logEnrollLookup(err error, id string) {
	if !errors.Is(err, core.ErrNotFound) {
		a.Service.log().Warn("enrollment variable lookup", "id", id, "err", err)
	}
}

func (a Agents) Subscribe(streamID string) (<-chan *agentpb.LogChunk, func()) {
	return a.Inner.Subscribe(streamID)
}

// Connected passes the registry's answer through: the orchestrator's failover, cleanup and
// forwarder decisions depend on it.
func (a Agents) Connected(nodeID string) bool { return a.Inner.Connected(nodeID) }
