package agent

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/configsrv"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// newConfigServer builds the node-local config service on the local Docker daemon and starts
// listening on the environment networks that exist already (containers from before a restart).
// A new listener refreshes the isolation rules, which let containers reach their own gateway on
// the config port.
func newConfigServer(ctx context.Context, cfg Config, envProxies EnvProxies, nodeID string) (*configsrv.Server, func(), error) {
	cli, err := cfg.Engine.NewClient()
	if err != nil {
		return nil, nil, fmt.Errorf("docker client: %w", err)
	}
	ccfg := configsrv.Config{Port: cfg.ConfigPort, KVPort: cfg.KVPort, KVReadPort: cfg.KVReadPort, Docker: configsrv.DockerAPI{Client: cli}, Log: cfg.Logger.With("component", "config"),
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
		g.SetGatewayPorts(s.GatewayPorts) // database and S3 gateways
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

// s3GatewayReporter is the optional part of the config server that counts what the object
// storage gateway did (*configsrv.Server).
type s3GatewayReporter interface {
	S3GatewayStatus() *agentpb.S3GatewayStatus
}

// s3GatewayStatus is Heartbeat.s3_gateway (nil: no environment lists storage members, or this
// node runs no config server).
func (a *agent) s3GatewayStatus() *agentpb.S3GatewayStatus {
	if a.disp == nil || a.disp.config == nil {
		return nil
	}
	if r, ok := a.disp.config.(s3GatewayReporter); ok {
		return r.S3GatewayStatus()
	}
	return nil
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
	if d.config == nil {
		return req
	}
	c := req
	clone := func() {
		if c == req {
			c = proto.Clone(req).(*agentpb.RunContainer)
		}
	}
	if raw, ok := req.GetEnv()[EnvKVURL]; ok && req.GetKvGateway() {
		if kv, ok := d.config.(interface{ KVURL(network string) string }); ok {
			if hp := kv.KVURL(req.GetNetwork()); hp != "" {
				if u, err := url.Parse(raw); err == nil && u.Scheme == "redis" {
					u.Host = hp
					clone()
					c.Env[EnvKVURL] = u.String()
				}
			}
		}
	}
	// The read endpoint: this node's read port, or no variable at all when it is off (the app
	// then reads through BERTH_KV_URL; a placeholder that does not resolve would only fail).
	if raw, ok := req.GetEnv()[EnvKVReadURL]; ok && req.GetKvReadGateway() {
		hp := ""
		if kv, ok := d.config.(interface{ KVReadURL(network string) string }); ok {
			hp = kv.KVReadURL(req.GetNetwork())
		}
		u, err := url.Parse(raw)
		clone()
		if hp == "" || err != nil || u.Scheme != "redis" {
			delete(c.Env, EnvKVReadURL)
		} else {
			u.Host = hp
			c.Env[EnvKVReadURL] = u.String()
		}
	}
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

// withS3Host resolves the S3 gateway's name to this node's gateway on the container's network
// when the panel injected BERTH_S3_INTERNAL_ENDPOINT (it does so only for agents that advertise
// Hello.s3_gateway). It rides on the database hosts: the same /etc/hosts entry, the same rule
// that without a gateway the name stays unresolved and the app never reaches another address.
func (d *dispatcher) withS3Host(req *agentpb.RunContainer) *agentpb.RunContainer {
	raw, ok := req.GetEnv()[core.EnvS3InternalEndpoint]
	if !ok || d.config == nil {
		return req
	}
	if u, err := url.Parse(raw); err != nil || u.Hostname() != core.S3GatewayHost {
		return req
	}
	c := proto.Clone(req).(*agentpb.RunContainer)
	c.DatabaseHosts = append(c.DatabaseHosts, core.S3GatewayHost)
	return c
}

// EnvKVURL is the variable withKVURL rewrites, EnvKVReadURL the read-only one.
const (
	EnvKVURL     = "BERTH_KV_URL"
	EnvKVReadURL = "BERTH_KV_READ_URL"
)
