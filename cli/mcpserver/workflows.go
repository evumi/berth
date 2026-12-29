package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/evumi/berth/cli/catalog"
)

// diagnoseCommands lists the read-only catalog commands berth_diagnose can execute.
var diagnoseCommands = []string{"deployment get", "deployment log", "deployment list", "service check", "service log-search"}

// overviewCommands lists the read-only catalog commands berth_overview can execute.
var overviewCommands = []string{"project list", "service list", "domain list"}

// diagnoseTool runs deployment get, build log tail, service check, and recent stderr logs in
// parallel in a single turn. Strictly read-only and never touches secret/reveal routes.
func (s *server) diagnoseTool(ctx context.Context, _ any, args map[string]any) (*result, error) {
	if err := only(args, "org", "deployment", "service", "env", "log_lines"); err != nil {
		return nil, err
	}
	org, err1 := str(args, "org")
	depID, err2 := str(args, "deployment")
	svcID, err3 := str(args, "service")
	envID, err4 := str(args, "env")
	logLines, err5 := integer(args, "log_lines", 80)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, err
	}
	explicitOrg := org != ""
	explicitEnv := envID != ""
	defaults := s.defaults(ctx)
	if org == "" {
		org = defaults["org"]
	}
	sameOrg := !explicitOrg || defaults["org"] == "" || org == defaults["org"]
	if depID == "" && svcID == "" && sameOrg {
		svcID = defaults["service"]
	}
	// Only inherit default env when targeting the exact default service with no explicit
	// deployment (a deployment carries its own environment_id, and default env must never
	// leak across orgs, projects, or unrelated services).
	if !explicitEnv && depID == "" && sameOrg && defaults["env"] != "" && defaults["service"] != "" && svcID == defaults["service"] {
		envID = defaults["env"]
	}
	note := ""
	if v := s.pinned(ctx)["env"]; v != "" && envID == "" && svcID != "" {
		note = "The session environment " + v + " was not applied to this service; production is shown. Pass env to choose."
	}
	if org == "" {
		return nil, errors.New("org is required (or configure BERTH_ORG)")
	}
	if depID == "" && svcID == "" {
		return nil, errors.New("deployment or service is required")
	}
	logLines = min(max(logLines, 1), 500)

	data := map[string]any{"org": org}
	var mu sync.Mutex
	setSection := func(k string, v any) {
		mu.Lock()
		data[k] = v
		mu.Unlock()
	}

	fetchDepAndLog := func(dep string) (depObj map[string]any) {
		var wg sync.WaitGroup
		wg.Go(func() {
			r, err := s.run(ctx, toolRead, call{command: "deployment get", args: map[string]any{"org": org, "deployment": dep}, skipDefaults: true}, s.opts.MaxResultBytes)
			if err != nil {
				setSection("deployment", map[string]any{"error": sanitize(err.Error())})
				return
			}
			setSection("deployment", r.Data)
			if m := unwrapDeployment(r.Data); m != nil {
				mu.Lock()
				depObj = m
				mu.Unlock()
			}
		})
		wg.Go(func() {
			r, err := s.run(ctx, toolRead, call{command: "deployment log", args: map[string]any{"org": org, "deployment": dep}, skipDefaults: true}, s.opts.MaxResultBytes)
			if err != nil {
				setSection("build_log_tail", map[string]any{"error": sanitize(err.Error())})
				return
			}
			text := r.text
			if text == "" {
				if s, ok := r.Data.(string); ok {
					text = s
				}
			}
			setSection("build_log_tail", lastLines(text, logLines))
		})
		wg.Wait()
		return depObj
	}

	fetchServiceChecks := func(svc, env string) {
		var wg sync.WaitGroup
		wg.Go(func() {
			r, err := s.run(ctx, toolRead, call{command: "service check", args: map[string]any{"org": org, "service": svc}, skipDefaults: true}, s.opts.MaxResultBytes)
			if err != nil {
				setSection("service_check", map[string]any{"error": sanitize(err.Error())})
				return
			}
			setSection("service_check", r.Data)
		})
		wg.Go(func() {
			logArgs := map[string]any{"org": org, "service": svc, "source": "runtime", "stream": "stderr", "limit": "50"}
			if env != "" {
				logArgs["env"] = env
			}
			r, err := s.run(ctx, toolRead, call{command: "service log-search", args: logArgs, skipDefaults: true}, s.opts.MaxResultBytes)
			if err != nil {
				setSection("stderr_logs", map[string]any{"error": sanitize(err.Error())})
				return
			}
			setSection("stderr_logs", r.Data)
		})
		wg.Wait()
	}

	switch {
	case depID != "" && svcID != "":
		var wg sync.WaitGroup
		wg.Go(func() { fetchDepAndLog(depID) })
		wg.Go(func() { fetchServiceChecks(svcID, envID) })
		wg.Wait()
	case depID != "":
		depObj := fetchDepAndLog(depID)
		if depObj != nil {
			if sID, ok := depObj["service_id"].(string); ok && catalog.ValidID(sID) == nil {
				svcID = sID
			}
			if envID == "" {
				if eID, ok := depObj["environment_id"].(string); ok && catalog.ValidID(eID) == nil {
					envID = eID
				}
			}
		}
		if svcID != "" {
			data["service"] = svcID
			fetchServiceChecks(svcID, envID)
		}
	default:
		// Only service given: fetch latest deployment ID alongside service check + stderr logs.
		var latestDep string
		var wg sync.WaitGroup
		wg.Go(func() {
			listArgs := map[string]any{"org": org, "service": svcID}
			if envID != "" {
				listArgs["env"] = envID
			}
			r, err := s.run(ctx, toolRead, call{command: "deployment list", args: listArgs, skipDefaults: true}, s.opts.MaxResultBytes)
			if err != nil {
				setSection("deployment", map[string]any{"error": sanitize(err.Error())})
				return
			}
			if id := firstItemID(r.Data); id != "" && catalog.ValidID(id) == nil {
				mu.Lock()
				latestDep = id
				mu.Unlock()
			} else {
				setSection("deployment", nil)
			}
		})
		wg.Go(func() { fetchServiceChecks(svcID, envID) })
		wg.Wait()
		if latestDep != "" {
			data["deployment_id"] = latestDep
			fetchDepAndLog(latestDep)
		}
	}

	out := &result{Status: 200, Command: toolDiagnose, Note: note}
	out.Data, out.Truncated = truncateJSON(data, max(s.opts.MaxResultBytes-256, 1<<10))
	if out.Truncated {
		out.Hint = "lower log_lines or inspect individual resources with berth_read"
	}
	return out, nil
}

// overviewTool fetches projects, services, and domains in parallel in one turn.
// Strictly read-only and never touches secret/reveal routes.
func (s *server) overviewTool(ctx context.Context, _ any, args map[string]any) (*result, error) {
	if err := only(args, "org", "project", "env"); err != nil {
		return nil, err
	}
	org, err1 := str(args, "org")
	projectID, err2 := str(args, "project")
	envID, err3 := str(args, "env")
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	explicitOrg := org != ""
	explicitEnv := envID != ""
	defaults := s.defaults(ctx)
	if org == "" {
		org = defaults["org"]
	}
	sameOrg := !explicitOrg || defaults["org"] == "" || org == defaults["org"]
	if org == "" {
		return nil, errors.New("org is required (or configure BERTH_ORG)")
	}
	// Only inherit default env when overview is explicitly scoped to the exact default project
	// in the default org; never leak a default env across projects or an org-wide overview.
	if !explicitEnv && projectID != "" && sameOrg && defaults["env"] != "" && defaults["project"] != "" && projectID == defaults["project"] {
		envID = defaults["env"]
	}
	note := ""
	if v := s.pinned(ctx)["env"]; v != "" && envID == "" {
		note = "The session environment " + v + " was not applied; domains are those of production. Pass project and env to choose."
	}

	const (
		maxOverviewProjects = 5
		maxOverviewServices = 10
	)

	data := map[string]any{"org": org}
	var (
		mu         sync.Mutex
		projectIDs []string
		serviceIDs []string

		totalProjects, totalServices int
	)
	servicesByProject := map[string]any{}
	listsCut := false

	if projectID != "" {
		projectIDs, totalProjects = []string{projectID}, 1
		var wg sync.WaitGroup
		wg.Go(func() {
			r, err := s.run(ctx, toolRead, call{command: "project list", args: map[string]any{"org": org}, skipDefaults: true}, s.opts.MaxResultBytes)
			mu.Lock()
			if err != nil {
				data["projects"] = map[string]any{"error": sanitize(err.Error())}
			} else {
				data["projects"] = r.Data
			}
			mu.Unlock()
		})
		wg.Go(func() {
			r, err := s.run(ctx, toolRead, call{command: "service list", args: map[string]any{"org": org, "project": projectID}, skipDefaults: true}, s.opts.MaxResultBytes)
			mu.Lock()
			if err != nil {
				servicesByProject[projectID] = map[string]any{"error": sanitize(err.Error())}
			} else {
				servicesByProject[projectID] = r.Data
				serviceIDs = append(serviceIDs, extractItemIDs(r.Data, maxOverviewServices)...)
				totalServices += len(extractItemIDs(r.Data, math.MaxInt))
				listsCut = listsCut || r.Truncated
			}
			mu.Unlock()
		})
		wg.Wait()
	} else {
		r, err := s.run(ctx, toolRead, call{command: "project list", args: map[string]any{"org": org}, skipDefaults: true}, s.opts.MaxResultBytes)
		if err != nil {
			data["projects"] = map[string]any{"error": sanitize(err.Error())}
		} else {
			data["projects"] = r.Data
			projectIDs = extractItemIDs(r.Data, maxOverviewProjects)
			totalProjects = len(extractItemIDs(r.Data, math.MaxInt))
			listsCut = listsCut || r.Truncated
		}
		if len(projectIDs) > 0 {
			sem := make(chan struct{}, batchParallel)
			var wg sync.WaitGroup
			for _, pid := range projectIDs {
				wg.Go(func() {
					sem <- struct{}{}
					defer func() { <-sem }()
					sr, serr := s.run(ctx, toolRead, call{command: "service list", args: map[string]any{"org": org, "project": pid}, skipDefaults: true}, s.opts.MaxResultBytes)
					mu.Lock()
					if serr != nil {
						servicesByProject[pid] = map[string]any{"error": sanitize(serr.Error())}
					} else {
						servicesByProject[pid] = sr.Data
						totalServices += len(extractItemIDs(sr.Data, math.MaxInt))
						listsCut = listsCut || sr.Truncated
						if len(serviceIDs) < maxOverviewServices {
							for _, sid := range extractItemIDs(sr.Data, maxOverviewServices-len(serviceIDs)) {
								serviceIDs = append(serviceIDs, sid)
							}
						}
					}
					mu.Unlock()
				})
			}
			wg.Wait()
		}
	}
	data["services"] = servicesByProject

	domainsByService := map[string]any{}
	if len(serviceIDs) > 0 {
		sem := make(chan struct{}, batchParallel)
		var wg sync.WaitGroup
		for _, sid := range serviceIDs {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				dArgs := map[string]any{"org": org, "service": sid}
				if envID != "" {
					dArgs["env"] = envID
				}
				dr, derr := s.run(ctx, toolRead, call{command: "domain list", args: dArgs, skipDefaults: true}, s.opts.MaxResultBytes)
				mu.Lock()
				if derr != nil {
					domainsByService[sid] = map[string]any{"error": sanitize(derr.Error())}
				} else {
					domainsByService[sid] = dr.Data
				}
				mu.Unlock()
			})
		}
		wg.Wait()
	}
	data["domains"] = domainsByService

	// Say what is missing, or a partial snapshot reads as the whole organization.
	omitted := map[string]any{}
	if n := totalProjects - len(projectIDs); n > 0 {
		omitted["projects_without_services"] = n
	}
	if n := totalServices - len(serviceIDs); n > 0 {
		omitted["services_without_domains"] = n
	}
	if listsCut {
		omitted["long_lists_cut"] = true
	}
	if len(omitted) > 0 {
		data["omitted"] = omitted
	}

	out := &result{Status: 200, Command: toolOverview, Note: note}
	if len(omitted) > 0 {
		out.Hint = fmt.Sprintf("only the first %d projects and %d services were expanded; pass project, or use berth_read", maxOverviewProjects, maxOverviewServices)
	}
	out.Data, out.Truncated = truncateJSON(data, max(s.opts.MaxResultBytes-256, 1<<10))
	if out.Truncated {
		out.Hint = "pass project to scope the overview, or use berth_read for full details"
	}
	return out, nil
}

// unwrapDeployment returns the deployment object from deployment get's
// {"deployment":{...},"events":[...],"instances":[...]} envelope, or the top-level
// map when already flat.
func unwrapDeployment(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if inner, ok := m["deployment"].(map[string]any); ok {
		return inner
	}
	return m
}

func firstItemID(v any) string {
	ids := extractItemIDs(v, 1)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func extractItemIDs(v any, limit int) []string {
	var list []any
	switch t := v.(type) {
	case []any:
		list = t
	case map[string]any:
		for _, key := range []string{"items", "projects", "services", "deployments"} {
			if arr, ok := t[key].([]any); ok {
				list = arr
				break
			}
		}
	}
	var ids []string
	for _, item := range list {
		if len(ids) >= limit {
			break
		}
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := m["id"].(string); ok && catalog.ValidID(id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}
