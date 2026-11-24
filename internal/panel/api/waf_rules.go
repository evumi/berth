package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/go-chi/chi/v5"
)

// Custom WAF rules and presets (docs/WAF.md "Custom rules", docs/API.md). Rules live in the
// project's WAF settings, so every access goes through OrgStore.WAFSettings and is org-scoped;
// a rule ID from another project or organization is simply not found.

// notYet is the answer for a request that needs a feature this build does not have (rate
// limiting, the API compatibility setting): never saved and then silently ignored.
func notYet(reason string) error {
	return &Error{Status: http.StatusNotImplemented, Code: codeNotImplemented, Message: reason}
}

// wafRuleInput is a rule as clients send it: the server owns id, code and preset.
type wafRuleInput struct {
	Name       *string              `json:"name"`
	Enabled    *bool                `json:"enabled"`
	Action     *string              `json:"action"`
	Scope      *string              `json:"scope"`
	Conditions *[]core.WAFCondition `json:"conditions"`
	Rate       json.RawMessage      `json:"rate"` // absent: keep; null: remove; object: set
}

// applyTo merges the input into a rule and validates the result.
func (in wafRuleInput) applyTo(r *core.WAFRule) error {
	if in.Name != nil {
		r.Name = *in.Name
	}
	if in.Enabled != nil {
		r.Enabled = *in.Enabled
	}
	if in.Action != nil {
		r.Action = *in.Action
	}
	if in.Scope != nil {
		r.Scope = *in.Scope
	}
	if in.Conditions != nil {
		r.Conditions = *in.Conditions
	}
	if in.Rate != nil {
		if string(in.Rate) == "null" {
			r.Rate = nil
		} else {
			var rate core.WAFRate
			if err := json.Unmarshal(in.Rate, &rate); err != nil {
				return invalid("rate", "malformed rate")
			}
			r.Rate = &rate
		}
	}
	if err := r.Validate(); err != nil {
		return invalid("rule", err.Error())
	}
	if err := r.Supported(); err != nil {
		return notYet(err.Error())
	}
	return nil
}

// addRule gives the rule its ID and next code and appends it. The code only ever grows.
func addRule(s *core.WAFSettings, r core.WAFRule) (core.WAFRule, error) {
	if len(s.Rules) >= core.WAFMaxRules {
		return r, conflict("a project can have at most " + strconv.Itoa(core.WAFMaxRules) + " WAF rules")
	}
	if s.NextRuleCode < core.WAFRuleCodeMin || s.NextRuleCode > core.WAFRuleCodeMax {
		return r, conflict("the project has used all its WAF rule codes")
	}
	r.ID, r.Code = ids.New("wfr_"), s.NextRuleCode
	s.NextRuleCode++
	s.Rules = append(s.Rules, r)
	return r, nil
}

// ruleSummary is the audit content of a rule: no values, only the shape.
func ruleSummary(r core.WAFRule) map[string]any {
	cs := make([]string, 0, len(r.Conditions))
	for _, c := range r.Conditions {
		s := c.Field + ":" + c.Op + ":" + strconv.Itoa(len(c.Values))
		if c.Not {
			s += ":not"
		}
		cs = append(cs, s)
	}
	m := map[string]any{"code": r.Code, "name": r.Name, "action": r.Action, "scope": r.Scope, "enabled": r.Enabled, "conditions": cs}
	if r.Rate != nil {
		m["rate"] = map[string]int{"requests": r.Rate.Requests, "window_seconds": r.Rate.WindowSeconds}
	}
	return m
}

// ruleUpdates maps a rule ID to the catalogue version that is newer than the rule's preset
// version. Computed on every read, never applied.
func ruleUpdates(rules []core.WAFRule) map[string]int {
	return ruleUpdatesAgainst(rules, func(id string) (int, bool) {
		p, ok := core.WAFPresetByID(id)
		return p.Version, ok
	})
}

func ruleUpdatesAgainst(rules []core.WAFRule, latest func(string) (int, bool)) map[string]int {
	out := map[string]int{}
	for _, r := range rules {
		if r.Preset == nil {
			continue
		}
		if v, ok := latest(r.Preset.ID); ok && v > r.Preset.Version {
			out[r.ID] = v
		}
	}
	return out
}

// geoAvailable reports whether any ingress node has a country database loaded, so country
// rules can match. Without one they never hit (unknown is never blocked).
func (s *server) geoAvailable(ctx context.Context) bool {
	if s.d.Geo == nil {
		return false
	}
	v, err := s.d.Geo.View(ctx)
	if err != nil || !v.Settings.Enabled {
		return false
	}
	for _, n := range v.Nodes {
		if n.State == "ready" {
			return true
		}
	}
	return false
}

// rulesWarning names ingress nodes whose agent cannot evaluate rules, when the project has any.
func (s *server) rulesWarning(ctx context.Context, rules []core.WAFRule) string {
	active, rated := false, false
	for _, r := range rules {
		active = active || r.Enabled
		rated = rated || r.Enabled && r.Rate != nil
	}
	if !active || s.d.WAF == nil {
		return ""
	}
	nodes, err := s.d.WAF.RulesUnsupported(ctx)
	if err != nil {
		return ""
	}
	if rated {
		// A node that cannot count requests skips the rate rules even when it runs the rest.
		more, err := s.d.WAF.RateUnsupported(ctx)
		if err != nil {
			return ""
		}
		for _, n := range more {
			if !slices.Contains(nodes, n) {
				nodes = append(nodes, n)
			}
		}
	}
	if len(nodes) == 0 {
		return ""
	}
	if rated {
		return "Custom WAF rules, rate limits included, are not fully active on " + strconv.Itoa(len(nodes)) + " ingress node(s) whose agent is too old. Upgrade the agent there."
	}
	return "Custom WAF rules are not active on " + strconv.Itoa(len(nodes)) + " ingress node(s) whose agent is too old. Upgrade the agent there."
}

func (s *server) getWAFPresets(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	writeJSON(w, 200, map[string]any{"items": core.WAFPresetViews()})
}

type applyPresetRequest struct {
	Params map[string][]string `json:"params"`
	Action string              `json:"action"`
}

func (s *server) applyWAFPreset(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	preset, ok := core.WAFPresetByID(chi.URLParam(r, "preset"))
	if !ok {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	var req applyPresetRequest
	if e := decodeOptional(w, r, &req, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	if why := preset.Unavailable(); why != "" {
		s.writeError(w, r, notYet(why))
		return
	}
	rules, e := preset.Build(req.Params, req.Action)
	if e != nil {
		s.writeError(w, r, invalid("params", e.Error()))
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	created := []core.WAFRule{}
	if _, e = os.UpdateWAFSettings(r.Context(), id, func(v *core.WAFSettings) error {
		if preset.Kind == "setting" {
			v.APICompat = true
			return nil
		}
		for _, rule := range rules {
			added, err := addRule(v, rule)
			if err != nil {
				return err
			}
			created = append(created, added)
		}
		return nil
	}); e != nil {
		s.writeError(w, r, e)
		return
	}
	codes := make([]int, 0, len(created))
	for _, c := range created {
		codes = append(codes, c.Code)
	}
	action := req.Action
	if action == "" {
		action = preset.Action
	}
	s.audit(r, os, "project.waf.preset_apply", "project:"+id, map[string]any{"preset": preset.ID, "version": preset.Version, "action": action, "codes": codes})
	s.routesChanged(r.Context())
	writeJSON(w, 201, map[string]any{"rules": created})
}

func (s *server) addWAFRule(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	var in wafRuleInput
	if e := decode(w, r, &in, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	rule := core.WAFRule{Enabled: true, Scope: "all"}
	if in.Name == nil || in.Action == nil || in.Conditions == nil {
		s.writeError(w, r, invalid("rule", "name, action and conditions are required"))
		return
	}
	if e := in.applyTo(&rule); e != nil {
		s.writeError(w, r, e)
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	var added core.WAFRule
	if _, e := os.UpdateWAFSettings(r.Context(), id, func(v *core.WAFSettings) error {
		var err error
		added, err = addRule(v, rule)
		return err
	}); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.rule_add", "project:"+id, ruleSummary(added))
	s.routesChanged(r.Context())
	writeJSON(w, 201, added)
}

func (s *server) updateWAFRule(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	var raw map[string]json.RawMessage
	if e := decode(w, r, &raw, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	// Unknown or server-owned fields are an error, not silently dropped.
	var changed []string
	for k := range raw {
		switch k {
		case "name", "enabled", "action", "scope", "conditions", "rate":
			changed = append(changed, k)
		default:
			s.writeError(w, r, invalid(k, "unknown or read-only field"))
			return
		}
	}
	b, _ := json.Marshal(raw)
	var in wafRuleInput
	if err := json.Unmarshal(b, &in); err != nil {
		s.writeError(w, r, invalid("", "malformed JSON body"))
		return
	}
	slices.Sort(changed)
	os := s.org(r)
	id, ruleID := chi.URLParam(r, "project"), chi.URLParam(r, "rule")
	var updated core.WAFRule
	if _, e := os.UpdateWAFSettings(r.Context(), id, func(v *core.WAFSettings) error {
		for i := range v.Rules {
			if v.Rules[i].ID != ruleID {
				continue
			}
			rule := v.Rules[i]
			if err := in.applyTo(&rule); err != nil {
				return err
			}
			v.Rules[i] = rule
			updated = rule
			return nil
		}
		return core.ErrNotFound
	}); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.rule_update", "project:"+id, map[string]any{"code": updated.Code, "fields": changed})
	s.routesChanged(r.Context())
	writeJSON(w, 200, updated)
}

func (s *server) deleteWAFRule(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id, ruleID := chi.URLParam(r, "project"), chi.URLParam(r, "rule")
	var gone core.WAFRule
	if _, e := os.UpdateWAFSettings(r.Context(), id, func(v *core.WAFSettings) error {
		kept := make([]core.WAFRule, 0, len(v.Rules))
		found := false
		for _, rule := range v.Rules {
			if rule.ID == ruleID {
				found, gone = true, rule
			} else {
				kept = append(kept, rule)
			}
		}
		if !found {
			return core.ErrNotFound
		}
		// NextRuleCode is left alone: the code is never handed out again.
		v.Rules = kept
		return nil
	}); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.rule_delete", "project:"+id, map[string]any{"code": gone.Code, "name": gone.Name})
	s.routesChanged(r.Context())
	w.WriteHeader(204)
}
