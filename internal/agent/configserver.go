package agent

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/configsrv"
	"github.com/evumi/berth/internal/agentpb"
)

// newConfigServer builds the node-local config service on the local Docker daemon and starts
// listening on the environment networks that exist already (containers from before a restart).
// A new listener refreshes the isolation rules, which let containers reach their own gateway on
// the config port.
func newConfigServer(ctx context.Context, cfg Config, envProxies EnvProxies) (*configsrv.Server, func(), error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("docker client: %w", err)
	}
	ccfg := configsrv.Config{Port: cfg.ConfigPort, Docker: configsrv.DockerAPI{Client: cli}, Log: cfg.Logger.With("component", "config")}
	if r, ok := envProxies.(interface{ Refresh(context.Context) error }); ok {
		ccfg.OnListen = r.Refresh
	}
	s := configsrv.New(ccfg)
	if err := s.Reconcile(ctx); err != nil {
		cfg.Logger.Warn("config listeners at start", "err", err)
	}
	return s, func() { s.Close(); _ = cli.Close() }, nil
}

// configStatus is Hello's config field (nil: this agent serves no config).
func (a *agent) configStatus() *agentpb.ConfigStatus {
	if a.disp == nil || a.disp.config == nil {
		return nil
	}
	return a.disp.config.Status()
}

// withConfigURL points BERTH_CONFIG_URL at this node's listener on the container's network
// when the panel asked for it (config_gateway) and the listener runs; the panel's URL stays as
// the fallback otherwise.
func (d *dispatcher) withConfigURL(ctx context.Context, req *agentpb.RunContainer) *agentpb.RunContainer {
	if !req.GetConfigGateway() || d.config == nil {
		return req
	}
	u := d.config.Network(ctx, req.GetNetwork())
	if u == "" {
		return req
	}
	c := proto.Clone(req).(*agentpb.RunContainer)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	c.Env["BERTH_CONFIG_URL"] = u
	return c
}
