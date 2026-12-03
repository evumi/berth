package agent

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/configsrv"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/otelplugin"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// newConfigServer builds the node-local config service on the local Docker daemon and starts
// listening on the environment networks that exist already (containers from before a restart).
// A new listener refreshes the isolation rules, which let containers reach their own gateway on
// the config port.
func newConfigServer(ctx context.Context, cfg Config, envProxies EnvProxies, nodeID string, otel *otelplugin.Manager, otelGRPCPort int) (*configsrv.Server, func(), error) {
	cli, err := cfg.Engine.NewClient()
	if err != nil {
		return nil, nil, fmt.Errorf("docker client: %w", err)
	}
	ccfg := configsrv.Config{Port: cfg.ConfigPort, KVPort: cfg.KVPort, KVReadPort: cfg.KVReadPort, Docker: configsrv.DockerAPI{Client: cli}, Log: cfg.Logger.With("component", "config"),
		NodeID: nodeID}
	if otel != nil {
		ccfg.OtelHandler = otel.ServeHTTP
		if otelGRPCPort > 0 {
			ccfg.OtelGRPCPort = otelGRPCPort
			ccfg.OtelGRPCHandler = otel.ServeGRPC
		}
	}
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
// when the panel asked for it (config_gateway) and the listener runs (or is planned on a lazy
// Podman netavark bridge, which is bound right after RunContainer starts); the panel's URL
// stays as the fallback otherwise.
func (d *dispatcher) withConfigURL(ctx context.Context, req *agentpb.RunContainer) *agentpb.RunContainer {
	if !req.GetConfigGateway() || d.config == nil {
		return req
	}
	u := d.config.Network(ctx, req.GetNetwork())
	if u == "" {
		if p, ok := d.config.(interface {
			PlannedConfigURL(ctx context.Context, network string) string
		}); ok {
			u = p.PlannedConfigURL(ctx, req.GetNetwork())
		}
	}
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
// On a lazy Podman netavark bridge whose device appears only when container #1 starts, it falls
// back to PlannedKVEndpoints so container #1 still gets the real gateway address instead of the
// unresolvable placeholder host. Without a proxy the placeholder stays and the app cannot connect.
func (d *dispatcher) withKVURL(ctx context.Context, req *agentpb.RunContainer) *agentpb.RunContainer {
	if d.config == nil {
		return req
	}
	c := req
	clone := func() {
		if c == req {
			c = proto.Clone(req).(*agentpb.RunContainer)
		}
	}
	var plannedKV, plannedKVRead string
	plannedLoaded := false
	loadPlanned := func() {
		if plannedLoaded {
			return
		}
		plannedLoaded = true
		if p, ok := d.config.(interface {
			PlannedKVEndpoints(ctx context.Context, network string) (string, string)
		}); ok {
			plannedKV, plannedKVRead = p.PlannedKVEndpoints(ctx, req.GetNetwork())
		}
	}
	if raw, ok := req.GetEnv()[EnvKVURL]; ok && req.GetKvGateway() {
		hp := ""
		if kv, ok := d.config.(interface{ KVURL(network string) string }); ok {
			hp = kv.KVURL(req.GetNetwork())
		}
		if hp == "" {
			loadPlanned()
			hp = plannedKV
		}
		if hp != "" {
			if u, err := url.Parse(raw); err == nil && u.Scheme == "redis" {
				u.Host = hp
				clone()
				c.Env[EnvKVURL] = u.String()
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
		if hp == "" {
			loadPlanned()
			hp = plannedKVRead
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
	g, hasGW := d.config.(interface{ Gateway(network string) string })
	p, hasPlanned := d.config.(interface {
		PlannedGateway(ctx context.Context, network string) string
	})
	if !hasGW && !hasPlanned {
		return req
	}
	d.config.Network(ctx, req.GetNetwork())
	gw := ""
	if hasGW {
		gw = g.Gateway(req.GetNetwork())
	}
	if gw == "" && hasPlanned {
		gw = p.PlannedGateway(ctx, req.GetNetwork())
	}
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

// withOtelEnv rewrites OTEL_EXPORTER_OTLP_ENDPOINT to this node's bridge gateway, injects the
// per-instance HMAC Bearer token into OTEL_EXPORTER_OTLP_HEADERS (and req.Redact), registers the
// instance and its secret redactor with the local otelplugin, and stamps berth.otel.* container
// labels so an agent restart recovers token authentication without restarting tenant containers.
func (d *dispatcher) withOtelEnv(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainer, bool) {
	spec := req.GetOtel()
	if spec == nil || !spec.GetEnabled() || d.otel == nil || !d.otel.Enabled() || d.config == nil {
		return req, false
	}
	baseURL := d.config.Network(ctx, req.GetNetwork())
	plannedGRPC := ""
	calledPlanned := false
	if baseURL == "" {
		if p, ok := d.config.(interface {
			PlannedOtelEndpoints(ctx context.Context, network string) (string, string)
		}); ok {
			baseURL, plannedGRPC = p.PlannedOtelEndpoints(ctx, req.GetNetwork())
			calledPlanned = true
		}
	}
	if baseURL == "" {
		return req, false
	}
	endpoint := baseURL + "/v1/otel"
	fallbackToHTTP := false
	if spec.GetProtocol() == core.OTelSDKProtocolGRPC {
		hp := ""
		if g, ok := d.config.(interface{ OtelGRPCURL(network string) string }); ok {
			hp = g.OtelGRPCURL(req.GetNetwork())
		}
		if hp == "" {
			hp = plannedGRPC
		}
		if hp == "" && !calledPlanned {
			if p, ok := d.config.(interface {
				PlannedOtelEndpoints(ctx context.Context, network string) (string, string)
			}); ok {
				_, hp = p.PlannedOtelEndpoints(ctx, req.GetNetwork())
			}
		}
		if hp != "" {
			endpoint = "http://" + hp
		} else {
			fallbackToHTTP = true
		}
	}

	c := proto.Clone(req).(*agentpb.RunContainer)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	if c.Labels == nil {
		c.Labels = map[string]string{}
	} else {
		c.Labels = maps.Clone(c.Labels)
	}

	// Collect private container secrets for berth-otel span/log/metric redaction (Hard Rule #5).
	redactVals := append([]string(nil), c.GetRedact()...)
	for k, v := range c.Env {
		if !systemEnvKey(k) && !core.PublicLogVariable(k, v) {
			redactVals = append(redactVals, v)
		}
	}
	for _, f := range c.GetFiles() {
		if len(f.GetContent()) > 0 {
			redactVals = append(redactVals, string(f.GetContent()))
		}
	}
	existingHeaders := c.Env["OTEL_EXPORTER_OTLP_HEADERS"]
	for _, v := range extractOTLPHeaderSecretValues(existingHeaders) {
		redactVals = append(redactVals, v)
	}

	instID := spec.GetInstanceId()
	if instID == "" {
		instID = c.GetInstanceId()
	}
	envID := spec.GetEnvironmentId()
	if envID == "" {
		envID = c.Labels["berth.env"]
	}
	depID := spec.GetDeploymentId()
	if depID == "" {
		depID = c.Labels["berth.deployment"]
	}

	tok := d.otel.RegisterInstance(otelplugin.InstanceIdentity{
		Network:      c.GetNetwork(),
		OrgID:        spec.GetOrgId(),
		OrgSlug:      c.Labels[otelplugin.LabelOtelOrgSlug],
		ProjectID:    spec.GetProjectId(),
		ProjectSlug:  spec.GetProjectSlug(),
		EnvID:        envID,
		EnvName:      spec.GetEnvironmentName(),
		EnvKind:      spec.GetEnvironmentKind(),
		ServiceID:    spec.GetServiceId(),
		ServiceSlug:  spec.GetServiceSlug(),
		ServiceName:  spec.GetServiceName(),
		DeploymentID: depID,
		InstanceID:   instID,
		Version:      spec.GetVersion(),
		Signals:      spec.GetSignals(),
		Redact:       redactVals,
	})

	hdrVal := mergeOTLPHeaders(existingHeaders, tok)
	c.Env["OTEL_EXPORTER_OTLP_ENDPOINT"] = endpoint
	if fallbackToHTTP {
		c.Env["OTEL_EXPORTER_OTLP_PROTOCOL"] = core.OTelSDKProtocolHTTP
	}
	c.Env["OTEL_EXPORTER_OTLP_HEADERS"] = hdrVal
	c.Redact = append(c.Redact, tok, "authorization=Bearer "+tok, hdrVal)
	c.Redact = append(c.Redact, extractOTLPHeaderSecretValues(existingHeaders)...)

	// Persist non-secret identity labels for zero-downtime agent restart recovery.
	c.Labels[otelplugin.LabelOtelEnabled] = "1"
	setLabelIf := func(k, v string) {
		if v != "" {
			c.Labels[k] = v
		}
	}
	setLabelIf("berth.org", spec.GetOrgId())
	setLabelIf("berth.project", spec.GetProjectId())
	setLabelIf("berth.env", envID)
	setLabelIf("berth.service", spec.GetServiceId())
	setLabelIf("berth.deployment", depID)
	setLabelIf(otelplugin.LabelOtelProjectSlug, spec.GetProjectSlug())
	setLabelIf(otelplugin.LabelOtelEnvName, spec.GetEnvironmentName())
	setLabelIf(otelplugin.LabelOtelEnvKind, spec.GetEnvironmentKind())
	setLabelIf(otelplugin.LabelOtelServiceSlug, spec.GetServiceSlug())
	setLabelIf(otelplugin.LabelOtelServiceName, spec.GetServiceName())
	setLabelIf(otelplugin.LabelOtelVersion, spec.GetVersion())
	if len(spec.GetSignals()) > 0 {
		c.Labels[otelplugin.LabelOtelSignals] = strings.Join(spec.GetSignals(), ",")
	}
	return c, true
}

// mergeOTLPHeaders preserves non-authorization comma-separated k=v pairs while
// authoritatively setting authorization=Bearer <tok>.
func mergeOTLPHeaders(existing, tok string) string {
	authPair := "authorization=Bearer " + tok
	if strings.TrimSpace(existing) == "" {
		return authPair
	}
	parts := strings.Split(existing, ",")
	out := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		k, _, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			continue
		}
		out = append(out, p)
	}
	out = append(out, authPair)
	return strings.Join(out, ",")
}

func extractOTLPHeaderSecretValues(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var vals []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, v, ok := strings.Cut(p, "="); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				vals = append(vals, v)
			}
		}
	}
	return vals
}
