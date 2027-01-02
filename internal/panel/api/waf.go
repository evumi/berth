package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/go-chi/chi/v5"
)

type WAFManager interface {
	View(context.Context) (*waf.View, error)
	Settings(context.Context) (core.WAFPlatform, error)
	Put(context.Context, core.WAFPlatform) error
	Kick()
	Reinstall()
	// RulesUnsupported lists the ingress nodes whose connected agent cannot evaluate custom rules.
	RulesUnsupported(context.Context) ([]string, error)
	// RateUnsupported lists the ingress nodes whose connected agent evaluates rules but does
	// not enforce rate limits.
	RateUnsupported(context.Context) ([]string, error)
}

func (s *server) wafAvailable(w http.ResponseWriter, r *http.Request) bool {
	if id := chi.URLParam(r, "project"); id != "" {
		if _, err := s.org(r).Project(r.Context(), id); err != nil {
			s.writeError(w, r, err)
			return false
		}
	}
	if s.d.WAF == nil {
		s.writeError(w, r, unavailable("WAF"))
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	return true
}
func (s *server) getPlatformWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v, e := s.d.WAF.View(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) putPlatformWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v := core.DefaultWAFPlatform()
	if e := decode(w, r, &v, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	if e := v.Validate(); e != nil {
		s.writeError(w, r, invalid("settings", e.Error()))
		return
	}
	if e := s.d.WAF.Put(r.Context(), v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.auditPlatform(r, "platform.waf.update", map[string]any{"enabled": v.Enabled, "max_paranoia": v.MaxParanoia})
	s.getPlatformWAF(w, r)
}
func (s *server) reinstallWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	s.d.WAF.Reinstall()
	s.auditPlatform(r, "platform.waf.reinstall", nil)
	writeJSON(w, 202, map[string]bool{"accepted": true})
}

type wafPoWReporter interface {
	PoWUnsupported(context.Context) ([]string, error)
	PoWStats(context.Context) core.EdgePoWStats
}

// checkReporter is an optional part of the WAF manager: which ingress nodes cannot grade the
// browser check.
type checkReporter interface {
	EdgeCheckV2Unsupported(context.Context) ([]string, error)
}

func (s *server) powWarning(ctx context.Context, v core.WAFSettings) string {
	modes := []*core.WAFAttackMode{v.Production.AttackMode, v.Previews.AttackMode}
	var everyone, graded bool
	for _, a := range modes {
		if a.Active() {
			everyone = everyone || a.Enabled || a.AutoTriggerRPS > 0
			graded = graded || !a.Enabled && (a.Adaptive == core.AttackModeAdaptiveObserve || a.Adaptive == core.AttackModeAdaptiveOn)
		}
	}
	if s.d.WAF == nil {
		return ""
	}
	var out []string
	if rep, ok := s.d.WAF.(wafPoWReporter); ok && everyone {
		if nodes, err := rep.PoWUnsupported(ctx); err == nil && len(nodes) > 0 {
			out = append(out, "Attack Mode (Edge PoW) is not supported on "+strconv.Itoa(len(nodes))+" ingress node(s) running an older agent. Upgrade the agent there.")
		}
	}
	if rep, ok := s.d.WAF.(checkReporter); ok && graded {
		if nodes, err := rep.EdgeCheckV2Unsupported(ctx); err == nil && len(nodes) > 0 {
			out = append(out, "Checking by visitor is not running or recording on any node: "+strconv.Itoa(len(nodes))+" ingress node(s) run an older agent. Upgrade the agent there.")
		}
	}
	return strings.Join(out, " ")
}

// adaptiveWarning says where the check by visitor has nobody to act on because attack detection
// was turned off after it.
func adaptiveWarning(v core.WAFSettings) string {
	var where []string
	for _, e := range []struct {
		name string
		env  core.WAFEnvironment
	}{{"production", v.Production}, {"previews", v.Previews}} {
		if a := e.env.AttackMode; a != nil && !a.Enabled && a.Adaptive == core.AttackModeAdaptiveOn && e.env.Detection.Normalized().Mode == core.WAFDetectOff {
			where = append(where, e.name)
		}
	}
	if len(where) == 0 {
		return ""
	}
	return "Attack detection is off for " + strings.Join(where, " and ") + ", so the browser check there asks no visitor by what they do."
}

// checkAdaptive refuses turning the check by visitor on where attack detection is off. One that
// is already on stays savable: turning detection off must not block later changes.
func checkAdaptive(cur, next core.WAFSettings) error {
	for _, e := range []struct{ old, next core.WAFEnvironment }{{cur.Production, next.Production}, {cur.Previews, next.Previews}} {
		on := func(a *core.WAFAttackMode) bool { return a != nil && a.Adaptive == core.AttackModeAdaptiveOn }
		if on(e.next.AttackMode) && !on(e.old.AttackMode) && e.next.Detection.Normalized().Mode == core.WAFDetectOff {
			return invalid("attack_mode.adaptive", "attack_mode.adaptive needs attack detection: turn detection on for this environment first")
		}
	}
	return nil
}

// projectWAFView is the project's WAF response: settings, the platform's limits, the effective
// profile per environment kind, and what the rules page needs to explain itself.
func (s *server) projectWAFView(ctx context.Context, v core.WAFSettings, p core.WAFPlatform) map[string]any {
	// The form edits the policy in force, also where nobody has set one yet.
	for _, e := range []*core.WAFEnvironment{&v.Production, &v.Previews} {
		d := e.Detection.Normalized()
		e.Detection = &d
	}
	out := map[string]any{"settings": v, "platform_enabled": p.Enabled, "max_paranoia": p.MaxParanoia, "allow_block_mode": p.AllowBlockMode,
		"effective":             map[string]any{"production": core.EffectiveWAF(p, v, core.EnvProduction, nil), "previews": core.EffectiveWAF(p, v, core.EnvPreview, nil)},
		"effective_attack_mode": map[string]any{"production": core.EffectiveAttackMode(v, core.EnvProduction), "previews": core.EffectiveAttackMode(v, core.EnvPreview)},
		"geo_available":         s.geoAvailable(ctx),
		// Rule ID -> the catalogue version a preset-made rule could be updated to.
		"rule_updates": ruleUpdates(v.Rules)}
	if w := s.rulesWarning(ctx, v.Rules); w != "" {
		out["rules_warning"] = w
	}
	if w := s.apiRoutesWarning(ctx, v); w != "" {
		out["api_routes_warning"] = w
	}
	if w := s.powWarning(ctx, v); w != "" {
		out["pow_warning"] = w
	}
	if w := adaptiveWarning(v); w != "" {
		out["adaptive_warning"] = w
	}
	if w := s.detectionWarning(ctx, v); w != "" {
		out["detection_warning"] = w
	}
	return out
}
func (s *server) getProjectWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v, e := s.org(r).WAFSettings(r.Context(), chi.URLParam(r, "project"))
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	p, e := s.d.WAF.Settings(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, s.projectWAFView(r.Context(), *v, p))
}

// wafEnvSummary and wafChanged are the audit content of a settings update: what changed and
// the resulting mode, never rule values.
func wafEnvSummary(e core.WAFEnvironment) map[string]any {
	adaptive := core.AttackModeAdaptiveOff
	if e.AttackMode != nil && e.AttackMode.Adaptive != "" {
		adaptive = e.AttackMode.Adaptive
	}
	return map[string]any{
		"adaptive":    adaptive,
		"enabled":     e.Enabled,
		"mode":        e.Mode,
		"paranoia":    e.Paranoia,
		"attack_mode": e.AttackMode != nil && e.AttackMode.Enabled,
		"detection":   e.Detection.Normalized().Mode,
		"ssrf":        e.SSRF,
	}
}
func wafChanged(old, v core.WAFSettings) []string {
	same := func(a, b any) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	}
	var out []string
	for _, c := range []struct {
		name string
		a, b any
	}{{"production", old.Production, v.Production}, {"previews", old.Previews, v.Previews},
		{"attack_mode", [2]*core.WAFAttackMode{old.Production.AttackMode, old.Previews.AttackMode}, [2]*core.WAFAttackMode{v.Production.AttackMode, v.Previews.AttackMode}},
		{"detection", [2]core.WAFDetectionPolicy{old.Production.Detection.Normalized(), old.Previews.Detection.Normalized()}, [2]core.WAFDetectionPolicy{v.Production.Detection.Normalized(), v.Previews.Detection.Normalized()}},
		{"anomaly_threshold", old.AnomalyThreshold, v.AnomalyThreshold},
		{"body_limit_kb", old.BodyLimitKB, v.BodyLimitKB}, {"allow_repo_config", old.AllowRepoConfig, v.AllowRepoConfig},
		{"exclusions", old.Exclusions, v.Exclusions}, {"rules", old.Rules, v.Rules}, {"api_compat", old.APICompat, v.APICompat}, {"api_routes", old.APIRoutes, v.APIRoutes}} {
		if !same(c.a, c.b) {
			out = append(out, c.name)
		}
	}
	return out
}

// reconcileRules turns the rules a client PUT into stored rules. The server owns IDs and codes:
// a rule whose ID is stored keeps its code and origin; any other becomes a new rule with the
// next code. next only ever grows, so a code is never handed out twice.
func reconcileRules(cur core.WAFSettings, in []core.WAFRule) ([]core.WAFRule, int) {
	old := map[string]core.WAFRule{}
	for _, r := range cur.Rules {
		old[r.ID] = r
	}
	next := cur.NextRuleCode
	out := make([]core.WAFRule, 0, len(in))
	for _, r := range in {
		if prev, ok := old[r.ID]; ok && r.ID != "" {
			r.Code, r.Preset = prev.Code, prev.Preset
		} else {
			r.ID, r.Code, r.Preset = ids.New("wfr_"), next, nil
			next++
		}
		out = append(out, r)
	}
	return out, next
}

func (s *server) putProjectWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	var body json.RawMessage
	if e := decode(w, r, &body, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(body, &keys) != nil {
		s.writeError(w, r, invalid("", "malformed JSON body"))
		return
	}
	_, hasRules := keys["rules"]
	_, hasRoutes := keys["api_routes"]
	_, hasExclusions := keys["exclusions"]
	p, e := s.d.WAF.Settings(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	if hasRoutes {
		var in struct {
			APIRoutes []core.WAFAPIRoute `json:"api_routes"`
		}
		cur, err := os.WAFSettings(r.Context(), id)
		if err == nil && json.Unmarshal(body, &in) == nil { // a malformed list is refused below
			err = s.checkAPIRouteServices(r.Context(), os, id, cur.APIRoutes, in.APIRoutes)
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	var before core.WAFSettings
	v, e := os.UpdateWAFSettings(r.Context(), id, func(cur *core.WAFSettings) error {
		before = *cur
		// Merge into the stored settings: absent fields keep their value.
		var next core.WAFSettings
		b, _ := json.Marshal(cur)
		if err := json.Unmarshal(b, &next); err != nil {
			return err
		}
		if hasRules {
			next.Rules = nil // elements are decoded fresh, not over the stored ones
		}
		if hasRoutes {
			next.APIRoutes = nil
		}
		// Decoding into the stored list would give an entry the fields its place had before.
		if hasExclusions {
			next.Exclusions = nil
		}
		if err := json.Unmarshal(body, &next); err != nil {
			return invalid("", "malformed JSON body")
		}
		if hasRoutes {
			next.APIRoutes = reconcileAPIRoutes(cur.APIRoutes, next.APIRoutes)
		}
		for i := range next.Exclusions {
			next.Exclusions[i] = normalizeExclusion(next.Exclusions[i])
		}
		if hasRules {
			next.Rules, next.NextRuleCode = reconcileRules(*cur, next.Rules)
		} else {
			next.Rules, next.NextRuleCode = cur.Rules, cur.NextRuleCode
		}
		if err := applyDetection(*cur, &next, membership(r).Role); err != nil {
			return err
		}
		if err := next.Validate(); err != nil {
			return invalid("settings", err.Error())
		}
		if next.Production.AttackMode != nil {
			norm, err := core.NormalizeAttackMode(next.Production.AttackMode)
			if err != nil {
				return invalid("settings", err.Error())
			}
			next.Production.AttackMode = norm
		}
		if next.Previews.AttackMode != nil {
			norm, err := core.NormalizeAttackMode(next.Previews.AttackMode)
			if err != nil {
				return invalid("settings", err.Error())
			}
			next.Previews.AttackMode = norm
		}
		if err := checkAdaptive(*cur, next); err != nil {
			return err
		}
		// The agent drops a profile past its size limit and the host would run unguarded.
		if err := next.CheckProfileSize(); err != nil {
			return invalid("settings", err.Error())
		}
		if !p.Enabled && (next.Production.Enabled || next.Previews.Enabled) && !engineUnchanged(*cur, next) {
			return conflict("the platform WAF is disabled")
		}
		if next.APICompat && !cur.APICompat && !core.WAFAPICompatSupported {
			return notYet("the API compatibility setting is not available yet")
		}
		for _, rule := range next.Rules {
			if err := rule.Supported(); err != nil {
				return notYet(err.Error())
			}
		}
		for _, pair := range []struct {
			old  core.WAFEnvironment
			next *core.WAFEnvironment
		}{{cur.Production, &next.Production}, {cur.Previews, &next.Previews}} {
			if !pair.old.Enabled && pair.next.Enabled {
				pair.next.Mode = "log"
			}
		}
		for i := range next.Exclusions {
			if next.Exclusions[i].ID == "" {
				next.Exclusions[i].ID = ids.New("wfx_")
			}
		}
		*cur = next
		return nil
	})
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.update", "project:"+id, map[string]any{"production": wafEnvSummary(v.Production), "previews": wafEnvSummary(v.Previews),
		"api_compat": v.APICompat, "api_routes": len(v.APIRoutes), "rules": len(v.Rules), "changed": wafChanged(before, *v)})
	if det, err := s.detector(); err == nil {
		det.KickDetections()
	}
	view := s.projectWAFView(r.Context(), *v, p)
	if s.d.Routes != nil {
		if e = s.d.Routes.RefreshRoutes(r.Context()); e != nil {
			view["routes_warning"] = "WAF settings saved; some ingress nodes have not confirmed them yet"
		}
	}
	writeJSON(w, 200, view)
}

// normalizeExclusion takes "prefix" for the literal prefix that no path_match is.
func normalizeExclusion(x core.WAFExclusion) core.WAFExclusion {
	switch x.PathMatch {
	case "prefix":
		x.PathMatch = ""
	case core.WAFPathExact, core.WAFPathSegment:
		if p, ok := core.NormalizeWAFPath(x.PathPrefix); ok {
			x.PathPrefix = p
		}
	}
	return x
}

func (s *server) addWAFExclusion(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	v, e := os.WAFSettings(r.Context(), id)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	var x core.WAFExclusion
	if e = decode(w, r, &x, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	x = normalizeExclusion(x)
	x.ID = ids.New("wfx_")
	v.Exclusions = append(v.Exclusions, x)
	if e = v.Validate(); e != nil {
		s.writeError(w, r, invalid("exclusions", e.Error()))
		return
	}
	if e = os.PutWAFSettings(r.Context(), id, *v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.exclusion_add", "project:"+id, map[string]any{"rule_id": x.RuleID})
	s.routesChanged(r.Context())
	writeJSON(w, 201, x)
}
func (s *server) deleteWAFExclusion(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	v, e := os.WAFSettings(r.Context(), id)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	xs := []core.WAFExclusion{}
	found := false
	for _, x := range v.Exclusions {
		if x.ID == chi.URLParam(r, "exclusion") {
			found = true
		} else {
			xs = append(xs, x)
		}
	}
	if !found {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	v.Exclusions = xs
	if e = os.PutWAFSettings(r.Context(), id, *v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.exclusion_delete", "project:"+id, nil)
	s.routesChanged(r.Context())
	w.WriteHeader(204)
}

// wafEvents reads events from wherever this installation keeps them.
func (s *server) wafEvents(ctx context.Context, os store.OrgStore, f core.WAFEventFilter) (es []core.WAFEvent, err error) {
	if _, err := os.Project(ctx, f.ProjectID); err != nil {
		return nil, err
	}
	defer func() {
		for i := range es {
			es[i].Kind = core.WAFEventKind(es[i].Matches)
		}
	}()
	if s.d.Telemetry == nil || s.d.Telemetry.TelemetryStore() == nil {
		return os.WAFEvents(ctx, f)
	}
	if f.EnvironmentID != "" {
		if env, err := os.Environment(ctx, f.EnvironmentID); err != nil || env.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	if f.ServiceID != "" {
		if svc, err := os.Service(ctx, f.ServiceID); err != nil || svc.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if telemetry.ValidateOrgSlug(org.Slug) != nil {
		return nil, nil
	}
	es, err = s.d.Telemetry.TelemetryStore().WAFEvents(ctx, os.OrgID(), org.Slug, f)
	if err == nil && !s.d.Telemetry.IsMigrated() && len(es) == 0 {
		if legacy, lerr := os.WAFEvents(ctx, f); lerr == nil {
			es = legacy
		}
	}
	return es, err
}

func (s *server) getWAFEvents(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	q := r.URL.Query()
	limit := 50
	if q.Get("limit") != "" {
		var e error
		limit, e = strconv.Atoi(q.Get("limit"))
		if e != nil || limit < 1 || limit > 200 {
			s.writeError(w, r, invalid("limit", "must be 1–200"))
			return
		}
	}
	rule := 0
	if q.Get("rule_id") != "" {
		var e error
		rule, e = strconv.Atoi(q.Get("rule_id"))
		if e != nil || rule < 900000 || rule > 999999 {
			s.writeError(w, r, invalid("rule_id", "invalid CRS rule ID"))
			return
		}
	}
	f := core.WAFEventFilter{ProjectID: chi.URLParam(r, "project"), EnvironmentID: q.Get("env"), ServiceID: q.Get("service"), Action: q.Get("action"), RequestID: q.Get("request_id"), Before: q.Get("before"), RuleID: rule, Limit: limit}
	es, e := s.wafEvents(r.Context(), s.org(r), f)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	next := ""
	if len(es) == limit {
		next = es[len(es)-1].ID
	}
	writeJSON(w, 200, map[string]any{"items": es, "next": next})
}

func (s *server) getWAFStats(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	projID := chi.URLParam(r, "project")
	if _, err := os.Project(r.Context(), projID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var (
		v core.WAFStats
		e error
	)
	if s.d.Telemetry != nil && s.d.Telemetry.TelemetryStore() != nil {
		org, oerr := os.Get(r.Context())
		if oerr != nil {
			s.writeError(w, r, oerr)
			return
		}
		if telemetry.ValidateOrgSlug(org.Slug) == nil {
			v, e = s.d.Telemetry.TelemetryStore().WAFStats(r.Context(), os.OrgID(), org.Slug, projID)
			if e == nil && !s.d.Telemetry.IsMigrated() && v.Total == 0 {
				if legacy, lerr := os.WAFStats(r.Context(), projID); lerr == nil {
					v = legacy
				}
			}
		}
	} else {
		v, e = os.WAFStats(r.Context(), projID)
	}
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, v)
}

func (s *server) getWAFTrend(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	projID := chi.URLParam(r, "project")
	if _, err := os.Project(r.Context(), projID); err != nil {
		s.writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	svcID := strings.TrimSpace(q.Get("service"))
	envID := strings.TrimSpace(q.Get("env"))
	if svcID != "" {
		if svc, err := os.Service(r.Context(), svcID); err != nil || svc.ProjectID != projID {
			s.writeError(w, r, core.ErrNotFound)
			return
		}
	}
	if envID != "" {
		if env, err := os.Environment(r.Context(), envID); err != nil || env.ProjectID != projID {
			s.writeError(w, r, core.ErrNotFound)
			return
		}
	}
	days := 30
	rangeName := strings.ToLower(strings.TrimSpace(q.Get("range")))
	switch rangeName {
	case "", "30d":
		rangeName = "30d"
		days = 30
	case "7d":
		days = 7
	case "90d":
		days = 90
	case "180d":
		days = 180
	case "1y":
		days = 365
	case "3y":
		days = core.TelemetryMaxRetentionDays
	default:
		s.writeError(w, r, invalid("range", "range must be one of 7d, 30d, 90d, 180d, 1y, 3y"))
		return
	}
	now := s.now().UTC()
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	items := []core.WAFDailyStat{}
	if s.d.Telemetry != nil && s.d.Telemetry.TelemetryStore() != nil {
		if org, oerr := os.Get(r.Context()); oerr == nil && telemetry.ValidateOrgSlug(org.Slug) == nil {
			got, err := s.d.Telemetry.TelemetryStore().WAFDailyTrend(r.Context(), os.OrgID(), org.Slug, projID, svcID, envID, from, now)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			items = got
		}
	}
	writeJSON(w, 200, map[string]any{"range": rangeName, "from": from, "to": now, "items": items})
}
