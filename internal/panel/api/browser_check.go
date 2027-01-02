package api

import (
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/go-chi/chi/v5"
)

type browserCheckBucket struct {
	At     time.Time        `json:"at"`
	Counts map[string]int64 `json:"counts"`
}

type browserCheckView struct {
	Range string `json:"range"`
	Env   string `json:"env"`
	// Mode is what the environment asks for now: off, observe, on (by visitor) or always.
	Mode string `json:"mode"`
	// Since is the first hour with counts.
	Since  *time.Time           `json:"since"`
	Items  []browserCheckBucket `json:"items"`
	Total  map[string]int64     `json:"total"`
	Last7d struct {
		Total        map[string]int64 `json:"total"`
		ObservedDays int              `json:"observed_days"`
	} `json:"last7d"`
}

func zeroCheckCounts() map[string]int64 {
	m := map[string]int64{}
	for _, k := range core.CheckKinds() {
		m[k] = 0
	}
	return m
}

func browserCheckMode(a *core.WAFAttackMode) string {
	switch {
	case a == nil:
		return core.AttackModeAdaptiveOff
	case a.Enabled:
		return "always"
	case a.Adaptive == core.AttackModeAdaptiveObserve || a.Adaptive == core.AttackModeAdaptiveOn:
		return a.Adaptive
	}
	return core.AttackModeAdaptiveOff
}

// getBrowserCheck reads what the browser check counted in a project's environment. Counts only.
func (s *server) getBrowserCheck(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	q := r.URL.Query()
	out := browserCheckView{Range: q.Get("range"), Env: q.Get("env"), Total: zeroCheckCounts()}
	var kind core.EnvKind
	switch out.Env {
	case "", "production":
		out.Env, kind = "production", core.EnvProduction
	case "previews":
		kind = core.EnvPreview
	default:
		s.writeError(w, r, invalid("env", "must be production or previews"))
		return
	}
	// Buckets are aligned to UTC and end with the one that is running.
	now := s.now().UTC()
	step, n := 24*time.Hour, 0
	switch out.Range {
	case "24h":
		step, n = time.Hour, 24
	case "", "7d":
		out.Range, n = "7d", 7
	case "30d":
		n = 30
	default:
		s.writeError(w, r, invalid("range", "must be 24h, 7d or 30d"))
		return
	}
	from := now.Truncate(step).Add(-time.Duration(n-1) * step)
	to := now.Truncate(time.Hour).Add(time.Hour)
	// The same days as range=7d, so that its page and the verdict show the same numbers.
	weekFrom := now.Truncate(24*time.Hour).AddDate(0, 0, -6)

	os, project := s.org(r), chi.URLParam(r, "project")
	settings, err := os.WAFSettings(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env := settings.Previews
	if kind == core.EnvProduction {
		env = settings.Production
	}
	out.Mode = browserCheckMode(env.AttackMode)
	// Days of observing are looked for in two weeks: some sites have no visitors on weekends.
	observedFrom := weekFrom.AddDate(0, 0, -7)
	readFrom := from
	if observedFrom.Before(readFrom) {
		readFrom = observedFrom
	}
	counts, err := os.BrowserCheckCounts(r.Context(), project, kind, readFrom, to)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	since, err := os.BrowserCheckSince(r.Context(), project, kind)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out.Items = make([]browserCheckBucket, n)
	for i := range out.Items {
		out.Items[i] = browserCheckBucket{At: from.Add(time.Duration(i) * step), Counts: zeroCheckCounts()}
	}
	out.Last7d.Total = zeroCheckCounts()
	today := now.Truncate(24 * time.Hour)
	observed := map[time.Time]bool{}
	for _, c := range counts {
		if !c.Hour.Before(from) {
			if i := int(c.Hour.Sub(from) / step); i < n {
				out.Items[i].Counts[c.Kind] += c.Count
				out.Total[c.Kind] += c.Count
			}
		}
		if !c.Hour.Before(weekFrom) {
			out.Last7d.Total[c.Kind] += c.Count
		}
		if c.Kind == core.CheckObserved && !c.Hour.Before(observedFrom) && c.Hour.Before(today) {
			observed[c.Hour.UTC().Truncate(24*time.Hour)] = true
		}
	}
	if !since.IsZero() {
		out.Since = &since
	}
	out.Last7d.ObservedDays = min(7, len(observed))
	writeJSON(w, http.StatusOK, out)
}
