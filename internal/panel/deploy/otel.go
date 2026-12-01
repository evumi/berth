package deploy

import (
	"context"
	"maps"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// applyOTel attaches RunContainer.Otel and merges default OTEL_* environment variables when
// OTel is active for the service/environment. Platform proxies and platform services never
// receive tenant OTel injection.
func (r *run) applyOTel(ctx context.Context, inst *core.Instance, spec instanceSpec, env map[string]string) (*agentpb.OtelContainerSpec, map[string]string) {
	if r.o.hooks.OTelActive == nil || r.svc == nil || r.env == nil || r.svc.Platform != "" || spec.member == databases.ProxyMember {
		return nil, env
	}
	svcForOTel := r.svc
	if svcForOTel.OTel == nil && r.jobCfg != nil && r.jobCfg.OTel != nil {
		// berth.json provides repository defaults when the service has no explicit panel OTel
		// settings. Strip hook scripts for defense in depth (berthjson also rejects them).
		cp := *r.svc
		o := *r.jobCfg.OTel
		o.SamplingScript, o.AlertScript, o.ErrorGroupScript = "", "", ""
		cp.OTel = &o
		svcForOTel = &cp
	}
	otelSpec, defaults, err := r.o.hooks.OTelActive(ctx, r.os, svcForOTel, r.env)
	if err != nil {
		r.o.log.Warn("resolve otel container spec", "org", r.dep.OrgID, "service", r.svc.ID, "env", r.env.ID, "err", err)
		return nil, env
	}
	if otelSpec == nil || !otelSpec.GetEnabled() {
		return nil, env
	}
	cloned, ok := proto.Clone(otelSpec).(*agentpb.OtelContainerSpec)
	if !ok || cloned == nil {
		return nil, env
	}
	cloned.DeploymentId = r.dep.ID
	cloned.InstanceId = inst.ID
	if cloned.Version == "" {
		if r.dep.CommitSHA != "" {
			cloned.Version = r.dep.CommitSHA
		} else {
			cloned.Version = r.dep.ID
		}
	}
	merged := mergeOTelEnv(env, defaults, svcForOTel.OTel)
	return cloned, merged
}

// mergeOTelEnv merges panel-generated OTEL_* defaults into the container environment:
//   - Gateway endpoint and protocol remain authoritative whenever OTel is active (mode != "off").
//   - OTEL_RESOURCE_ATTRIBUTES merges user-supplied pairs with authoritative Berth attributes.
//   - SDK tuning variables (OTEL_TRACES_SAMPLER*, OTEL_BSP_*, exporters, etc.) respect
//     user-configured overrides.
func mergeOTelEnv(existing, defaults map[string]string, cfg *core.ServiceOTel) map[string]string {
	out := make(map[string]string, len(existing)+len(defaults))
	maps.Copy(out, existing)
	if len(defaults) == 0 {
		return out
	}
	lockServiceName := cfg != nil && strings.TrimSpace(cfg.ServiceName) != ""
	for k, v := range defaults {
		switch k {
		case "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL":
			// Gateway binding stays authoritative while OTel is active; berth-agent rewrites
			// the placeholder host to the environment's bridge gateway IP.
			out[k] = v
		case "OTEL_RESOURCE_ATTRIBUTES":
			out[k] = mergeResourceAttributes(out[k], v)
		case "OTEL_SERVICE_NAME":
			if lockServiceName || strings.TrimSpace(out[k]) == "" {
				out[k] = v
			}
		default:
			if strings.TrimSpace(out[k]) == "" {
				out[k] = v
			}
		}
	}
	return out
}

// mergeResourceAttributes combines user OTEL_RESOURCE_ATTRIBUTES pairs with Berth's
// authoritative pairs. User-provided custom keys are preserved; duplicate keys owned by
// Berth (berth.*, deployment.environment.name) take Berth's values.
func mergeResourceAttributes(userRaw, berthRaw string) string {
	type kv struct{ k, v string }
	parse := func(raw string) []kv {
		var out []kv
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if !ok || k == "" {
				continue
			}
			out = append(out, kv{k: k, v: v})
		}
		return out
	}

	berthPairs := parse(berthRaw)
	berthKeys := make(map[string]bool, len(berthPairs))
	for _, p := range berthPairs {
		berthKeys[p.k] = true
	}

	var combined []string
	seenUser := map[string]bool{}
	for _, p := range parse(userRaw) {
		if berthKeys[p.k] || strings.HasPrefix(p.k, "berth.") || seenUser[p.k] {
			continue
		}
		seenUser[p.k] = true
		combined = append(combined, p.k+"="+p.v)
	}
	for _, p := range berthPairs {
		combined = append(combined, p.k+"="+p.v)
	}
	return strings.Join(combined, ",")
}
