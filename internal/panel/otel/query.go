package otel

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/store"
)

// resolveEffectiveServiceOTel returns the service's explicit panel OTel settings if set, or
// falls back to the latest live deployment's berth.json otel configuration (with hook scripts
// stripped for defense in depth, matching deploy/otel.go).
func resolveEffectiveServiceOTel(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) *core.ServiceOTel {
	if svc == nil {
		return nil
	}
	if svc.OTel != nil {
		return svc.OTel
	}
	if os == nil || env == nil {
		return nil
	}
	live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
	if err != nil || live == nil {
		return nil
	}
	raw, err := os.DeploymentJobConfig(ctx, live.ID)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var cfg berthjson.Config
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.OTel == nil {
		return nil
	}
	cp := *cfg.OTel
	cp.SamplingScript, cp.AlertScript, cp.ErrorGroupScript = "", "", ""
	return &cp
}

func withEffectiveOTel(svc *core.Service, eff *core.ServiceOTel) *core.Service {
	if svc == nil || svc.OTel == eff {
		return svc
	}
	cp := *svc
	cp.OTel = eff
	return &cp
}

func effectiveServiceName(svc *core.Service) string {
	if svc.OTel != nil && strings.TrimSpace(svc.OTel.ServiceName) != "" {
		return strings.TrimSpace(svc.OTel.ServiceName)
	}
	if svc.Slug != "" {
		return svc.Slug
	}
	return svc.Name
}

func effectiveSignals(s *core.ServiceOTel) []string {
	if s != nil && len(s.Signals) > 0 {
		return slices.Clone(s.Signals)
	}
	return slices.Clone(core.OTelSignals)
}

func effectiveProtocol(s *core.ServiceOTel, p core.OTelPlatform) string {
	if s != nil && s.Protocol == core.OTelSDKProtocolGRPC && p.GRPCPort > 0 {
		return core.OTelSDKProtocolGRPC
	}
	return core.OTelSDKProtocolHTTP
}

func (m *Manager) effectiveServiceOTel(ctx context.Context, os store.OrgStore, p core.OTelPlatform, svc *core.Service, env *core.Environment) (bool, string, *agentpb.OtelContainerSpec, map[string]string, error) {
	if !p.Enabled {
		return false, "plugin_disabled", nil, nil, nil
	}
	if svc == nil || env == nil {
		return false, "disabled", nil, nil, nil
	}
	if svc.Platform != "" {
		return false, "platform_service", nil, nil, nil
	}
	mode := core.OTelModeAuto
	if svc.OTel != nil && svc.OTel.Mode != "" {
		mode = svc.OTel.Mode
	}
	if mode == core.OTelModeOff {
		return false, "service_off", nil, nil, nil
	}
	if svc.Source.Type == core.SourceDatabase && mode != core.OTelModeOn {
		return false, "database_service", nil, nil, nil
	}
	if mode != core.OTelModeOn {
		caps, err := os.ProjectCapabilities(ctx, svc.ProjectID)
		if err != nil {
			return false, "", nil, nil, err
		}
		if !slices.Contains(caps, core.CapabilityOTel) {
			return false, "capability_disabled", nil, nil, nil
		}
	}
	if env.Kind == core.EnvPreview && (svc.OTel == nil || !svc.OTel.IncludePreviews) {
		return false, "preview_disabled", nil, nil, nil
	}

	prjSlug := ""
	if prj, err := os.Project(ctx, svc.ProjectID); err == nil && prj != nil {
		prjSlug = prj.Slug
	}

	svcName := effectiveServiceName(svc)
	protoStr := effectiveProtocol(svc.OTel, p)
	signals := effectiveSignals(svc.OTel)
	samplerRatio := svc.OTel.EffectiveTracesSamplerRatio(env.Kind)
	slowMS := svc.OTel.EffectiveSlowThresholdMS()
	storeNormal := svc.OTel.EffectiveStoreNormalRatio()

	if ov, ok := m.getDynamicOverride(svc.ID+":"+env.ID, m.now()); ok {
		if ov.tracesSamplerRatio != nil {
			samplerRatio = *ov.tracesSamplerRatio
		}
		if ov.slowThresholdMS != nil {
			slowMS = *ov.slowThresholdMS
		}
		if ov.storeNormalRatio != nil {
			storeNormal = *ov.storeNormalRatio
		}
	}

	endpoint := GatewayPlaceholderHTTP
	if protoStr == core.OTelSDKProtocolGRPC {
		endpoint = fmt.Sprintf("http://berth-otel-gateway.invalid:%d", p.GRPCPort)
	}

	hasSig := func(sig string) string {
		if slices.Contains(signals, sig) {
			return "otlp"
		}
		return "none"
	}

	attrs := strings.Join([]string{
		"deployment.environment.name=" + env.Name,
		"berth.org=" + os.OrgID(),
		"berth.project=" + svc.ProjectID,
		"berth.environment=" + env.ID,
		"berth.service=" + svc.ID,
	}, ",")

	envVars := map[string]string{
		"OTEL_SERVICE_NAME":           svcName,
		"OTEL_RESOURCE_ATTRIBUTES":    attrs,
		"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
		"OTEL_EXPORTER_OTLP_PROTOCOL": protoStr,
		"OTEL_TRACES_EXPORTER":        hasSig(core.OTelSignalTraces),
		"OTEL_METRICS_EXPORTER":       hasSig(core.OTelSignalMetrics),
		"OTEL_LOGS_EXPORTER":          hasSig(core.OTelSignalLogs),
		"OTEL_TRACES_SAMPLER":         "parentbased_traceidratio",
		"OTEL_TRACES_SAMPLER_ARG":     strconv.FormatFloat(samplerRatio, 'f', -1, 64),
	}

	spec := &agentpb.OtelContainerSpec{
		Enabled:            true,
		OrgId:              os.OrgID(),
		ProjectId:          svc.ProjectID,
		ProjectSlug:        prjSlug,
		EnvironmentId:      env.ID,
		EnvironmentName:    env.Name,
		EnvironmentKind:    string(env.Kind),
		ServiceId:          svc.ID,
		ServiceSlug:        svc.Slug,
		ServiceName:        svcName,
		Protocol:           protoStr,
		Signals:            signals,
		TracesSamplerRatio: samplerRatio,
		SlowThresholdMs:    int32(slowMS),
		StoreNormalRatio:   storeNormal,
	}
	return true, "", spec, envVars, nil
}

// DeployOTel satisfies deploy.Hooks.OTelActive: returns RunContainer.Otel and default OTEL_*
// environment variables when OTel is active for (svc, env), or (nil, nil, nil) when inactive.
func (m *Manager) DeployOTel(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*agentpb.OtelContainerSpec, map[string]string, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, nil, err
	}
	active, _, spec, envVars, err := m.effectiveServiceOTel(ctx, os, p, svc, env)
	if err != nil || !active {
		return nil, nil, err
	}
	return spec, envVars, nil
}

// EffectiveEnvPreview returns the effective OTEL_* variables for the Service Settings OTEL tab
// with the per-instance bearer token masked.
func (m *Manager) EffectiveEnvPreview(ctx context.Context, orgID string, svc *core.Service, env *core.Environment) (*EnvPreview, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	os := m.cfg.Store.Org(orgID)
	eff := resolveEffectiveServiceOTel(ctx, os, svc, env)
	effSvc := withEffectiveOTel(svc, eff)
	active, reason, _, envVars, err := m.effectiveServiceOTel(ctx, os, p, effSvc, env)
	if err != nil {
		return nil, err
	}
	if !active {
		return &EnvPreview{Active: false, Reason: reason, Variables: map[string]string{}}, nil
	}
	envVars["OTEL_EXPORTER_OTLP_HEADERS"] = "authorization=Bearer botel_••••••••"
	return &EnvPreview{Active: true, Variables: envVars}, nil
}

type svcLiveness struct {
	lastReceivedUnix int64
	receivedLastMin  uint64
	rateLimited      uint64
}

func (m *Manager) collectNodeLiveness(ctx context.Context) (anyRunning bool, stats map[string]svcLiveness) {
	stats = map[string]svcLiveness{}
	if m.cfg.Agents == nil || m.cfg.Store == nil {
		return false, stats
	}
	nodes, err := m.cfg.Store.System().ListNodes(ctx)
	if err != nil {
		return false, stats
	}
	for _, n := range nodes {
		if !isOTelTargetNode(n) || !m.cfg.Agents.Connected(n.ID) {
			continue
		}
		hb, ok := m.cfg.Agents.LastHeartbeat(n.ID)
		if !ok || len(hb.GetOtelStatusJson()) == 0 {
			continue
		}
		var ps core.OTelPluginStatus
		if json.Unmarshal(hb.GetOtelStatusJson(), &ps) != nil {
			continue
		}
		if ps.State == "running" {
			anyRunning = true
		}
		for k, sv := range ps.Services {
			cur := stats[k]
			if sv.LastReceivedUnix > cur.lastReceivedUnix {
				cur.lastReceivedUnix = sv.LastReceivedUnix
			}
			cur.receivedLastMin += sv.ReceivedLastMin
			cur.rateLimited += sv.RateLimited
			stats[k] = cur
		}
	}
	return anyRunning, stats
}

// ProjectOverview returns the Project OTEL tab service summary combining config, node liveness
// and 1-hour RED statistics.
func (m *Manager) ProjectOverview(ctx context.Context, orgID, projectID, envID string) ([]core.OTelServiceOverview, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	env, err := resolveProjectEnv(ctx, os, projectID, envID)
	if err != nil {
		return nil, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}

	anyRunning, liveness := m.collectNodeLiveness(ctx)
	now := m.now()
	out := make([]core.OTelServiceOverview, 0, len(svcs))
	for i := range svcs {
		svc := &svcs[i]
		if svc.Deleting || svc.Platform != "" || svc.Source.Type == core.SourceDatabase {
			continue
		}
		eff := resolveEffectiveServiceOTel(ctx, os, svc, env)
		effSvc := withEffectiveOTel(svc, eff)
		mode := core.OTelModeAuto
		if eff != nil && eff.Mode != "" {
			mode = eff.Mode
		}
		active, _, _, _, err := m.effectiveServiceOTel(ctx, os, p, effSvc, env)
		if err != nil {
			return nil, err
		}
		row := core.OTelServiceOverview{
			ServiceID:   svc.ID,
			ServiceName: effectiveServiceName(effSvc),
			ServiceSlug: svc.Slug,
			Mode:        mode,
			Active:      active,
		}
		lv := liveness[svc.ID+":"+env.ID]
		if lv.lastReceivedUnix > 0 {
			t := time.Unix(lv.lastReceivedUnix, 0).UTC()
			row.LastReceivedAt = &t
		}
		if active && m.cfg.Telemetry != nil && validOrgSlug(org.Slug) {
			if red, err := m.cfg.Telemetry.QueryRED(ctx, orgID, org.Slug, svc.ID, env.ID, now.Add(-time.Hour), now); err == nil && red != nil {
				row.Requests1h = red.TotalRequests
				row.ErrorRate1h = red.ErrorRate
				row.P95MS1h = red.P95MS
			}
		}
		switch {
		case !active:
			row.DataStatus = "disabled"
		case !anyRunning:
			row.DataStatus = "plugin_offline"
		case lv.rateLimited > 0 && (lv.lastReceivedUnix == 0 || now.Sub(time.Unix(lv.lastReceivedUnix, 0).UTC()) <= 5*time.Minute):
			row.DataStatus = "rate_limited"
		case row.LastReceivedAt != nil && now.Sub(*row.LastReceivedAt) <= 5*time.Minute:
			row.DataStatus = "receiving"
		case row.LastReceivedAt != nil || row.Requests1h > 0:
			row.DataStatus = "idle"
		default:
			row.DataStatus = "never_received"
		}
		out = append(out, row)
	}
	return out, nil
}

func resolveProjectEnv(ctx context.Context, os store.OrgStore, projectID, envID string) (*core.Environment, error) {
	if envID != "" {
		env, err := os.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		if env.ProjectID != projectID {
			return nil, core.ErrNotFound
		}
		return env, nil
	}
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && !envs[i].CapabilityScope {
			return &envs[i], nil
		}
	}
	return nil, core.ErrNotFound
}

// ServiceRED returns RED time-series and Top Operations for one org-scoped service/environment.
func (m *Manager) ServiceRED(ctx context.Context, orgID, serviceID, envID string, from, to time.Time) (*core.OTelREDSummary, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	if from, to = clampREDTimeRange(from, to, m.now()); m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return &core.OTelREDSummary{From: from, To: to, Series: []core.OTelREDPoint{}, Operations: []core.OTelOperationStats{}}, nil
	}
	if rqr, ok := m.cfg.Telemetry.(interface {
		QueryREDWithRetention(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time, hotRetentionDays int) (*core.OTelREDSummary, error)
	}); ok {
		hotDays := core.OTelDefaultRetainDay
		if p, perr := m.Settings(ctx); perr == nil && p.RetentionDays > 0 {
			hotDays = p.RetentionDays
		}
		return rqr.QueryREDWithRetention(ctx, orgID, org.Slug, svc.ID, env.ID, from, to, hotDays)
	}
	return m.cfg.Telemetry.QueryRED(ctx, orgID, org.Slug, svc.ID, env.ID, from, to)
}

// ServiceTraces lists sampled traces for one org-scoped service/environment.
func (m *Manager) ServiceTraces(ctx context.Context, orgID, serviceID, envID string, f TraceFilter) ([]core.OTelTraceSummary, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	f.ServiceID = svc.ID
	f.EnvironmentID = env.ID
	f.From, f.To = clampTimeRange(f.From, f.To, m.now())
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return []core.OTelTraceSummary{}, nil
	}
	traces, err := m.cfg.Telemetry.QueryTraces(ctx, orgID, org.Slug, f)
	if err != nil {
		return nil, err
	}
	m.annotateErrorGroups(ctx, os, map[string]*core.Service{svc.ID: svc}, traces)
	return traces, nil
}

// ProjectTraces lists cross-service traces belonging to one project in orgID.
func (m *Manager) ProjectTraces(ctx context.Context, orgID, projectID, envID string, f TraceFilter) ([]core.OTelTraceSummary, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if envID != "" {
		env, err := resolveProjectEnv(ctx, os, projectID, envID)
		if err != nil {
			return nil, err
		}
		f.EnvironmentID = env.ID
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	svcSet := make(map[string]bool, len(svcs))
	svcsByID := make(map[string]*core.Service, len(svcs))
	var ids []string
	for i := range svcs {
		s := &svcs[i]
		if !s.Deleting && s.Platform == "" {
			svcSet[s.ID] = true
			svcsByID[s.ID] = s
			ids = append(ids, s.ID)
		}
	}
	if f.ServiceID != "" {
		if !svcSet[f.ServiceID] {
			return nil, core.ErrNotFound
		}
	} else {
		if len(ids) == 0 {
			return []core.OTelTraceSummary{}, nil
		}
		f.ProjectServiceIDs = ids
	}
	f.From, f.To = clampTimeRange(f.From, f.To, m.now())
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return []core.OTelTraceSummary{}, nil
	}
	traces, err := m.cfg.Telemetry.QueryTraces(ctx, orgID, org.Slug, f)
	if err != nil {
		return nil, err
	}
	m.annotateErrorGroups(ctx, os, svcsByID, traces)
	return traces, nil
}

func (m *Manager) annotateErrorGroups(ctx context.Context, os store.OrgStore, svcsByID map[string]*core.Service, traces []core.OTelTraceSummary) {
	if m.cfg.Moe == nil || len(traces) == 0 {
		return
	}
	type resolvedScript struct {
		svc *core.Service
		ver *core.ScriptVersion
	}
	type memoKey struct {
		serviceID  string
		httpStatus int
		errorType  string
		prefix     string
		operation  string
	}
	scripts := map[string]resolvedScript{}
	memo := map[memoKey]string{}
	execs := 0

	resolveFor := func(serviceID string) resolvedScript {
		if rs, ok := scripts[serviceID]; ok {
			return rs
		}
		svc, ok := svcsByID[serviceID]
		if !ok && serviceID != "" {
			if loaded, err := os.Service(ctx, serviceID); err == nil {
				svc = loaded
			}
			svcsByID[serviceID] = svc
		}
		var rs resolvedScript
		if svc != nil && !svc.Deleting && svc.Platform == "" && svc.OTel != nil {
			if scriptID := strings.TrimSpace(svc.OTel.ErrorGroupScript); scriptID != "" {
				if ver, err := os.ScriptVersion(ctx, scriptID); err == nil && ver != nil && ver.ProjectID == svc.ProjectID && ver.Kind == "otel_error_group" {
					rs = resolvedScript{svc: svc, ver: ver}
				}
			}
		}
		scripts[serviceID] = rs
		return rs
	}

	for i := range traces {
		if traces[i].Status != "error" || (traces[i].ErrorType == "" && traces[i].ErrorMessage == "") {
			continue
		}
		rs := resolveFor(traces[i].ServiceID)
		if rs.ver == nil {
			continue
		}
		prefix := traces[i].ErrorMessage
		if len(prefix) > 120 {
			prefix = prefix[:120]
		}
		mk := memoKey{
			serviceID:  rs.svc.ID,
			httpStatus: traces[i].HTTPStatus,
			errorType:  traces[i].ErrorType,
			prefix:     prefix,
			operation:  traces[i].RootSpanName,
		}
		if fp, seen := memo[mk]; seen {
			if fp != "" {
				traces[i].ErrorGroup = fp
			}
			continue
		}
		res, ok, executed := m.classifyErrorGroupWithVersion(ctx, rs.svc.ID, rs.ver, moehooks.OTelErrorGroupInput{
			Service:            effectiveServiceName(rs.svc),
			Operation:          traces[i].RootSpanName,
			HTTPStatus:         traces[i].HTTPStatus,
			ErrorType:          traces[i].ErrorType,
			ErrorMessagePrefix: prefix,
		}, execs < maxErrorGroupExecsPerRequest)
		if executed {
			execs++
		}
		if ok {
			memo[mk] = res.Fingerprint
			traces[i].ErrorGroup = res.Fingerprint
		} else {
			memo[mk] = ""
		}
	}
}

// TraceDetail returns the full cross-service span waterfall for traceID inside orgID, and
// populates ExternalURL from the first matching enabled destination's trace_url_template.
func (m *Manager) TraceDetail(ctx context.Context, orgID, traceID string) (*core.OTelTraceDetail, error) {
	traceID = strings.ToLower(strings.TrimSpace(traceID))
	if !validTraceID(traceID) {
		return nil, &InputError{Field: "trace_id", Message: "trace_id must be 32 lowercase hex characters"}
	}
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return nil, core.ErrNotFound
	}
	detail, err := m.cfg.Telemetry.GetTrace(ctx, orgID, org.Slug, traceID)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, core.ErrNotFound
	}
	// Resolve external trace jump URL from org's matching enabled destinations.
	dests, err := os.OTelDestinations(ctx)
	if err == nil && len(dests) > 0 {
		traceProjects := map[string]bool{}
		for _, sp := range detail.Spans {
			if sp.ServiceID != "" {
				if svc, err := os.Service(ctx, sp.ServiceID); err == nil {
					traceProjects[svc.ProjectID] = true
				}
			}
		}
		for _, d := range dests {
			if !d.Enabled || d.TraceURLTemplate == "" {
				continue
			}
			if len(d.ProjectIDs) > 0 {
				matched := false
				for _, pid := range d.ProjectIDs {
					if traceProjects[pid] {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			if tmpl, err := validateTraceURLTemplate(d.TraceURLTemplate); err == nil && tmpl != "" {
				detail.ExternalURL = strings.NewReplacer("{{trace_id}}", detail.TraceID, "{trace_id}", detail.TraceID).Replace(tmpl)
				break
			}
		}
	}
	return detail, nil
}

// ProjectServiceMap returns caller -> callee dependency edges derived from trace spans.
func (m *Manager) ProjectServiceMap(ctx context.Context, orgID, projectID, envID string, from, to time.Time) ([]core.OTelServiceMapEdge, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if envID != "" {
		env, err := resolveProjectEnv(ctx, os, projectID, envID)
		if err != nil {
			return nil, err
		}
		envID = env.ID
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var svcIDs []string
	for _, s := range svcs {
		if !s.Deleting && s.Platform == "" {
			svcIDs = append(svcIDs, s.ID)
		}
	}
	if len(svcIDs) == 0 || m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return []core.OTelServiceMapEdge{}, nil
	}
	from, to = clampTimeRange(from, to, m.now())
	return m.cfg.Telemetry.QueryServiceMap(ctx, orgID, org.Slug, svcIDs, envID, from, to)
}

// OrgStorageUsage returns the org's isolated traces.db + metrics.db footprint.
func (m *Manager) OrgStorageUsage(ctx context.Context, orgID string) (core.OTelOrgStorageUsage, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return core.OTelOrgStorageUsage{}, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return core.OTelOrgStorageUsage{}, err
	}
	maxBytes := int64(p.MaxStorageMBPerOrg) << 20
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return core.OTelOrgStorageUsage{
			OrgID:             org.ID,
			OrgSlug:           org.Slug,
			MaxBytes:          maxBytes,
			RetentionDays:     p.RetentionDays,
			WarmRetentionDays: p.WarmRetentionDays,
		}, nil
	}
	u, err := m.cfg.Telemetry.OrgUsage(ctx, org.ID, org.Slug, maxBytes, p.RetentionDays)
	if err != nil {
		return u, err
	}
	u.WarmRetentionDays = p.WarmRetentionDays
	return u, nil
}

// AlertREDSnapshot summarizes a service's RED window plus a sample error trace for alert evaluation.
type AlertREDSnapshot struct {
	Requests           int64
	Errors             int64
	ErrorRate          float64 // percentage 0..100
	P95MS              float64
	TopOperation       string
	SampleTraceID      string
	SampleErrorType    string
	SampleErrorMessage string
}

// QueryAlertRED supplies OTel RED and sample error context to internal/panel/alerts.
func (m *Manager) QueryAlertRED(ctx context.Context, orgID, serviceID, envID string, win time.Duration) (AlertREDSnapshot, bool) {
	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return AlertREDSnapshot{}, false
	}
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil || !validOrgSlug(org.Slug) {
		return AlertREDSnapshot{}, false
	}
	now := m.now()
	from := now.Add(-win)
	red, err := m.cfg.Telemetry.QueryRED(ctx, orgID, org.Slug, serviceID, envID, from, now)
	if err != nil || red == nil {
		return AlertREDSnapshot{}, false
	}
	errPct := 0.0
	if red.TotalRequests > 0 {
		errPct = float64(red.TotalErrors) * 100.0 / float64(red.TotalRequests)
	}
	snap := AlertREDSnapshot{
		Requests:  red.TotalRequests,
		Errors:    red.TotalErrors,
		ErrorRate: errPct,
		P95MS:     red.P95MS,
	}
	if len(red.Operations) > 0 {
		snap.TopOperation = red.Operations[0].Operation
	}
	if red.TotalErrors > 0 {
		if traces, err := m.cfg.Telemetry.QueryTraces(ctx, orgID, org.Slug, TraceFilter{
			ServiceID:     serviceID,
			EnvironmentID: envID,
			Status:        "error",
			From:          from,
			To:            now,
			Limit:         1,
		}); err == nil && len(traces) > 0 {
			snap.SampleTraceID = traces[0].TraceID
			snap.SampleErrorType = traces[0].ErrorType
			snap.SampleErrorMessage = traces[0].ErrorMessage
			if snap.TopOperation == "" {
				snap.TopOperation = traces[0].RootSpanName
			}
		}
	}
	return snap, true
}

// QueryAlertDropped returns per-node cumulative dropped/rate-limited counts for a service
// across connected nodes whose OTel plugin is running (used by alerts KindOTelDropped).
func (m *Manager) QueryAlertDropped(ctx context.Context, _, serviceID, envID string) (map[string]uint64, bool) {
	if m.cfg.Agents == nil || m.cfg.Store == nil {
		return nil, false
	}
	nodes, err := m.cfg.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, false
	}
	key := serviceID + ":" + envID
	out := map[string]uint64{}
	anyRunning := false
	for _, n := range nodes {
		if !isOTelTargetNode(n) || !m.cfg.Agents.Connected(n.ID) {
			continue
		}
		hb, ok := m.cfg.Agents.LastHeartbeat(n.ID)
		if !ok || len(hb.GetOtelStatusJson()) == 0 {
			continue
		}
		var ps core.OTelPluginStatus
		if json.Unmarshal(hb.GetOtelStatusJson(), &ps) != nil {
			continue
		}
		if ps.State == "running" {
			anyRunning = true
			out[n.ID] = ps.Services[key].RateLimited
		}
	}
	if !anyRunning {
		return nil, false
	}
	return out, true
}

func clampTimeRange(from, to, now time.Time) (time.Time, time.Time) {
	if to.IsZero() {
		to = now
	}
	if from.IsZero() || !from.Before(to) {
		from = to.Add(-time.Hour)
	}
	if to.Sub(from) > 90*24*time.Hour {
		from = to.Add(-90 * 24 * time.Hour)
	}
	return from.UTC(), to.UTC()
}

func clampREDTimeRange(from, to, now time.Time) (time.Time, time.Time) {
	if to.IsZero() {
		to = now
	}
	if from.IsZero() || !from.Before(to) {
		from = to.Add(-time.Hour)
	}
	const maxWindow = time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour
	if to.Sub(from) > maxWindow {
		from = to.Add(-maxWindow)
	}
	return from.UTC(), to.UTC()
}
