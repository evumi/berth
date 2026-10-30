package agent

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"

	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/configsrv"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// newConfigServer builds the node-local config service on the local Docker daemon and starts
// listening on the environment networks that exist already (containers from before a restart).
// A new listener refreshes the isolation rules, which let containers reach their own gateway on
// the config port.
func newConfigServer(ctx context.Context, cfg Config, envProxies EnvProxies, nodeID string) (*configsrv.Server, func(), error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("docker client: %w", err)
	}
	ccfg := configsrv.Config{Port: cfg.ConfigPort, KVPort: cfg.KVPort, Docker: configsrv.DockerAPI{Client: cli}, Log: cfg.Logger.With("component", "config"),
		NodeID: nodeID}
	// Queue and alarm deliveries go to the consumer's containers on this node, at their
	// backend bindings.
	if ip, err := netip.ParseAddr(cfg.BackendIP); err == nil {
		ccfg.Backends = func(ctx context.Context, envID, serviceID string) ([]string, error) {
			return docker.ServiceBackends(ctx, cli, ip, envID, serviceID)
		}
	}
	if r, ok := envProxies.(interface{ Refresh(context.Context) error }); ok {
		ccfg.OnListen = r.Refresh
	}
	s := configsrv.New(ccfg)
	if g, ok := envProxies.(interface{ SetGatewayPorts(func() map[string][]int) }); ok {
		g.SetGatewayPorts(s.DatabasePorts)
	}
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
	if c.Env["LIBSQL_URL"] == "http://berth-d2-gateway.invalid/v1/d2" {
		c.Env["LIBSQL_URL"] = u + "/v1/d2"
	}
	return c
}

// withKVURL points BERTH_KV_URL at this node's KV proxy on the container's network when the
// panel asked for it (kv_gateway): the panel's placeholder host becomes <gateway>:<kv port>.
// Without a proxy the placeholder stays and the app cannot connect (the panel shows the node's
// KV proxy state).
func (d *dispatcher) withKVURL(req *agentpb.RunContainer) *agentpb.RunContainer {
	if !req.GetKvGateway() || d.config == nil {
		return req
	}
	raw, ok := req.GetEnv()[EnvKVURL]
	if !ok {
		return req
	}
	kv, ok := d.config.(interface{ KVURL(network string) string })
	if !ok {
		return req
	}
	hp := kv.KVURL(req.GetNetwork())
	if hp == "" {
		return req
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "redis" {
		return req
	}
	u.Host = hp
	c := proto.Clone(req).(*agentpb.RunContainer)
	c.Env[EnvKVURL] = u.String()
	return c
}

// withDatabaseHosts resolves the shared preview database hostnames the panel listed to this
// node's gateway on the container's network ("<host>:<gateway>", docker/spec.go turns them
// into /etc/hosts entries). Without a gateway the names stay unresolved and the app cannot
// connect: it never falls back to another address.
func (d *dispatcher) withDatabaseHosts(ctx context.Context, req *agentpb.RunContainer) *agentpb.RunContainer {
	if len(req.GetDatabaseHosts()) == 0 || d.config == nil {
		return req
	}
	g, ok := d.config.(interface{ Gateway(network string) string })
	if !ok {
		return req
	}
	d.config.Network(ctx, req.GetNetwork())
	gw := g.Gateway(req.GetNetwork())
	c := proto.Clone(req).(*agentpb.RunContainer)
	c.DatabaseHosts = nil
	if gw == "" {
		return c
	}
	for _, h := range req.GetDatabaseHosts() {
		if docker.ValidDatabaseHost(h) {
			c.DatabaseHosts = append(c.DatabaseHosts, h+":"+gw)
		}
	}
	return c
}

// EnvKVURL is the variable withKVURL rewrites.
const EnvKVURL = "BERTH_KV_URL"
