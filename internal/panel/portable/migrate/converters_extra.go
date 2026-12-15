package migrate

import (
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/portable"
)

// ---- Railway (railway.json / railway.toml) ----

func convertRailway(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name", "project"), "Railway Import")
	projSlug := toSlug(projName, "railway-import")
	svcName := firstNonEmpty(strField(m, "service", "name"), projName)
	svcSlug := toSlug(svcName, "app")
	svc := defaultService(svcName, svcSlug)

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}

	buildMap, _ := m["build"].(map[string]any)
	deployMap, _ := m["deploy"].(map[string]any)

	repoURL := strField(m, "repo", "repository")
	df := strings.TrimPrefix(strField(buildMap, "dockerfilePath", "dockerfile_path"), "/")
	builder := strings.ToLower(strField(buildMap, "builder"))
	if img := strField(buildMap, "image"); img != "" {
		svc.Source = portable.Source{Type: core.SourceImage, Image: img}
	} else {
		if repoURL == "" {
			repoURL = "https://github.com/org/repo"
			warnings = append(warnings, portable.Warning{
				Project: projSlug, Service: svcSlug,
				Message: "railway config does not contain a repository URL; replace the placeholder repo_url before deploying",
			})
		}
		svc.Source = portable.Source{
			Type:           core.SourceGit,
			RepoURL:        repoURL,
			Branch:         firstNonEmpty(strField(m, "branch"), "main"),
			Subdir:         strings.TrimPrefix(strField(buildMap, "rootDirectory", "watchPatternsRoot"), "/"),
			DockerfilePath: df,
		}
		if builder == "nixpacks" && df == "" {
			warnings = append(warnings, portable.Warning{
				Project: projSlug, Service: svcSlug,
				Message: "Railway Nixpacks builder detected; Berth will auto-detect buildpack/Dockerfile at build time",
			})
		}
	}

	if deployMap != nil {
		if cmd := parseCommandField(deployMap["startCommand"]); len(cmd) > 0 {
			svc.Command = cmd
		}
		if hp := strField(deployMap, "healthcheckPath", "healthcheck_path"); strings.HasPrefix(hp, "/") {
			svc.Health.Path = hp
		}
		if ht := intField(deployMap, "healthcheckTimeout", "healthcheck_timeout"); ht > 0 {
			svc.Health.TimeoutSeconds = clampInt(ht, 1, 60)
		}
		if reps := intField(deployMap, "numReplicas", "replicas"); reps > 0 {
			svc.Replicas = clampInt(reps, 1, 20)
		}
		if boolField(deployMap, "sleepApplication", "sleep_application") {
			svc.ScaleToZero = &core.ScaleToZero{
				Enabled:         true,
				IdleMinutes:     core.ScaleToZeroDefaultIdleMinutes,
				WakeTimeoutSecs: core.ScaleToZeroDefaultWakeTimeout,
			}
		}
	}

	if envMap, ok := m["variables"].(map[string]any); ok {
		var entries []envEntry
		for _, k := range sortedKeys(envMap) {
			v := envMap[k]
			entries = append(entries, envEntry{key: k, hadValue: v != nil && fmt.Sprint(v) != ""})
		}
		addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)
	}

	return &portable.Document{
		Projects: []portable.Project{{
			Name:         projName,
			Slug:         projSlug,
			Services:     []portable.Service{svc},
			Environments: []portable.Environment{prodEnv},
		}},
	}, warnings, nil
}

// ---- Render (render.yaml) ----

func convertRender(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name"), "Render Import")
	projSlug := toSlug(projName, "render-import")

	rawServices, _ := m["services"].([]any)
	rawDBs, _ := m["databases"].([]any)
	if len(rawServices) == 0 && len(rawDBs) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"render.yaml contains no services or databases"}}
	}

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	seenHosts := map[string]bool{}
	usedSlugs := map[string]bool{}
	var services []portable.Service

	for _, item := range rawServices {
		sm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rtype := strings.ToLower(strField(sm, "type"))
		name := firstNonEmpty(strField(sm, "name"), "service")
		slug := uniqueSlug(name, usedSlugs)
		svc := defaultService(name, slug)

		switch rtype {
		case "web":
			svc.Kind = core.ServiceHTTP
			svc.Public = true
		case "pserv":
			svc.Kind = core.ServiceHTTP
			svc.Public = false
		case "worker", "cron":
			svc.Kind = core.ServiceBackground
			svc.Public = false
			svc.Port = 0
			if rtype == "cron" {
				warnings = append(warnings, portable.Warning{
					Project: projSlug, Service: slug,
					Message: fmt.Sprintf("Render cron service %q imported as background service; configure a Berth Cron job for schedule %q", name, strField(sm, "schedule")),
				})
			}
		case "static", "static_site":
			svc.Kind = core.ServiceHTTP
			svc.Public = true
			warnings = append(warnings, portable.Warning{
				Project: projSlug, Service: slug,
				Message: "Render static site imported as HTTP service; you may switch it to Berth Static Site after import",
			})
		}

		if imgMap, ok := sm["image"].(map[string]any); ok && strField(imgMap, "url") != "" {
			svc.Source = portable.Source{Type: core.SourceImage, Image: strField(imgMap, "url")}
		} else if img := strField(sm, "image"); img != "" {
			svc.Source = portable.Source{Type: core.SourceImage, Image: img}
		} else {
			repoURL := strField(sm, "repo")
			if repoURL == "" {
				repoURL = "https://github.com/org/repo"
				warnings = append(warnings, portable.Warning{
					Project: projSlug, Service: slug,
					Message: "Render service omitted repo URL; replace the placeholder repo_url before deploying",
				})
			}
			svc.Source = portable.Source{
				Type:           core.SourceGit,
				RepoURL:        repoURL,
				Branch:         firstNonEmpty(strField(sm, "branch"), "main"),
				Subdir:         strings.TrimPrefix(strField(sm, "rootDir"), "/"),
				DockerfilePath: strings.TrimPrefix(strField(sm, "dockerfilePath"), "/"),
			}
		}

		if cmd := parseCommandField(firstNonEmpty(strField(sm, "dockerCommand"), strField(sm, "startCommand"))); len(cmd) > 0 {
			svc.Command = cmd
		}
		if hp := strField(sm, "healthCheckPath"); strings.HasPrefix(hp, "/") && svc.Port > 0 {
			svc.Health.Path = hp
		}
		if reps := intField(sm, "numInstances"); reps > 0 {
			svc.Replicas = clampInt(reps, 1, 20)
		}
		if disk, ok := sm["disk"].(map[string]any); ok {
			if vol, ok := sanitizeNamedVolume(firstNonEmpty(strField(disk, "name"), "data"), strField(disk, "mountPath"), projSlug, slug, &warnings); ok {
				svc.Volumes = append(svc.Volumes, vol)
				svc.Strategy = core.StrategyRecreate
			}
		}
		if doms, ok := sm["domains"].([]any); ok {
			var list []string
			for _, d := range doms {
				if s, ok := d.(string); ok {
					list = append(list, s)
				}
			}
			addDomains(&prodEnv, slug, list, seenHosts)
		}
		if evs, ok := sm["envVars"].([]any); ok {
			var entries []envEntry
			for _, e := range evs {
				if em, ok := e.(map[string]any); ok {
					entries = append(entries, envEntry{
						key:      strField(em, "key"),
						hadValue: strField(em, "value") != "",
					})
				}
			}
			addEnvKeys(&prodEnv, slug, entries, projSlug, &warnings)
		}
		services = append(services, svc)
	}

	for _, item := range rawDBs {
		dm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		dbName := firstNonEmpty(strField(dm, "name"), "postgres")
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Message: fmt.Sprintf("Render managed database %q is not created by portable import; provision a Berth Managed PostgreSQL database in the project and link it to your services", dbName),
		})
	}

	if len(services) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"render.yaml contains no importable application services"}}
	}

	return &portable.Document{
		Projects: []portable.Project{{
			Name:         projName,
			Slug:         projSlug,
			Services:     services,
			Environments: []portable.Environment{prodEnv},
		}},
	}, warnings, nil
}

// ---- Fly.io (fly.toml) ----

func convertFly(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	appName := firstNonEmpty(strField(m, "app"), opts.ProjectName, "fly-app")
	projName := firstNonEmpty(opts.ProjectName, appName)
	projSlug := toSlug(projName, "fly-import")
	svcSlug := toSlug(appName, "app")
	svc := defaultService(appName, svcSlug)

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}

	buildMap, _ := m["build"].(map[string]any)
	if img := strField(buildMap, "image"); img != "" {
		svc.Source = portable.Source{Type: core.SourceImage, Image: img}
	} else {
		repoURL := strField(m, "repo", "repository")
		if repoURL == "" {
			repoURL = "https://github.com/org/repo"
			warnings = append(warnings, portable.Warning{
				Project: projSlug, Service: svcSlug,
				Message: "fly.toml has no Git repository URL; replace the placeholder repo_url (or switch source to image) before deploying",
			})
		}
		svc.Source = portable.Source{
			Type:           core.SourceGit,
			RepoURL:        repoURL,
			Branch:         "main",
			DockerfilePath: strings.TrimPrefix(strField(buildMap, "dockerfile"), "/"),
		}
	}

	// HTTP service configuration.
	if hs, ok := m["http_service"].(map[string]any); ok {
		if p := intField(hs, "internal_port"); p > 0 && p <= 65535 {
			svc.Port = p
		}
		autoStop := false
		switch v := hs["auto_stop_machines"].(type) {
		case bool:
			autoStop = v
		case string:
			lv := strings.ToLower(strings.TrimSpace(v))
			autoStop = lv == "true" || lv == "stop" || lv == "suspend"
		}
		minRunning := intField(hs, "min_machines_running")
		if autoStop && minRunning == 0 {
			svc.ScaleToZero = &core.ScaleToZero{
				Enabled:         true,
				IdleMinutes:     core.ScaleToZeroDefaultIdleMinutes,
				WakeTimeoutSecs: core.ScaleToZeroDefaultWakeTimeout,
			}
		}
		if checks, ok := hs["checks"].([]any); ok && len(checks) > 0 {
			if cm, ok := checks[0].(map[string]any); ok {
				if hp := strField(cm, "path"); strings.HasPrefix(hp, "/") {
					svc.Health.Path = hp
				}
			}
		}
	} else if rawSvcs, ok := m["services"].([]any); ok && len(rawSvcs) > 0 {
		if sm, ok := rawSvcs[0].(map[string]any); ok {
			if p := intField(sm, "internal_port"); p > 0 && p <= 65535 {
				svc.Port = p
			}
		}
	}

	// Processes -> command.
	if procs, ok := m["processes"].(map[string]any); ok {
		if cmd := parseCommandField(firstNonEmpty(strField(procs, "app"), strField(procs, "web"))); len(cmd) > 0 {
			svc.Command = cmd
		}
	}

	// VM resources.
	var vmMap map[string]any
	if vm, ok := m["vm"].(map[string]any); ok {
		vmMap = vm
	} else if vms, ok := m["vm"].([]any); ok && len(vms) > 0 {
		vmMap, _ = vms[0].(map[string]any)
	}
	if vmMap != nil {
		if mem := parseMemoryMB(vmMap["memory"]); mem > 0 {
			svc.Resources.MemoryMB = mem
		}
		if cpus := intField(vmMap, "cpus"); cpus > 0 {
			svc.Resources.CPUMilli = clampInt(cpus*1000, 100, 16000)
		}
	}

	// Mounts -> named volumes (disables Scale-to-Zero if volumes present).
	addFlyMount := func(mm map[string]any) {
		if vol, ok := sanitizeNamedVolume(strField(mm, "source"), strField(mm, "destination"), projSlug, svcSlug, &warnings); ok {
			svc.Volumes = append(svc.Volumes, vol)
			svc.Strategy = core.StrategyRecreate
			svc.ScaleToZero = nil
		}
	}
	if mm, ok := m["mounts"].(map[string]any); ok {
		addFlyMount(mm)
	} else if ms, ok := m["mounts"].([]any); ok {
		for _, item := range ms {
			if mm, ok := item.(map[string]any); ok {
				addFlyMount(mm)
			}
		}
	}

	// Environment variables (keys only; values stripped).
	if envMap, ok := m["env"].(map[string]any); ok {
		var entries []envEntry
		for _, k := range sortedKeys(envMap) {
			v := envMap[k]
			entries = append(entries, envEntry{key: k, hadValue: v != nil && fmt.Sprint(v) != ""})
		}
		addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)
	}

	return &portable.Document{
		Projects: []portable.Project{{
			Name:         projName,
			Slug:         projSlug,
			Services:     []portable.Service{svc},
			Environments: []portable.Environment{prodEnv},
		}},
	}, warnings, nil
}

// ---- Heroku (app.json or Procfile) ----

func convertHeroku(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name"), "Heroku Import")
	projSlug := toSlug(projName, "heroku-import")
	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	usedSlugs := map[string]bool{}
	var services []portable.Service

	// Check Procfile map injected by decodeTree when raw Procfile lines were parsed.
	if procfile, ok := m["_procfile"].(map[string]any); ok && len(procfile) > 0 {
		for _, procName := range sortedKeys(procfile) {
			rawCmd := procfile[procName]
			slug := uniqueSlug(procName, usedSlugs)
			svc := defaultService(procName, slug)
			svc.Source = portable.Source{Type: core.SourceGit, RepoURL: "https://github.com/org/repo", Branch: "main"}
			if cmd := parseCommandField(rawCmd); len(cmd) > 0 {
				svc.Command = cmd
			}
			if strings.ToLower(procName) != "web" {
				svc.Kind = core.ServiceBackground
				svc.Public = false
				svc.Port = 0
			}
			services = append(services, svc)
		}
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Message: "Procfile has no repository URL; replace the placeholder repo_url on each service before deploying",
		})
	} else {
		svcName := firstNonEmpty(strField(m, "name"), "web")
		svcSlug := uniqueSlug(svcName, usedSlugs)
		svc := defaultService(svcName, svcSlug)
		repoURL := strField(m, "repository")
		if repoURL == "" {
			repoURL = "https://github.com/org/repo"
			warnings = append(warnings, portable.Warning{
				Project: projSlug, Service: svcSlug,
				Message: "Heroku app.json has no repository URL; replace the placeholder repo_url before deploying",
			})
		}
		svc.Source = portable.Source{Type: core.SourceGit, RepoURL: repoURL, Branch: "main"}
		if formation, ok := m["formation"].(map[string]any); ok {
			if web, ok := formation["web"].(map[string]any); ok {
				if q := intField(web, "quantity"); q > 0 {
					svc.Replicas = clampInt(q, 1, 20)
				}
			}
		}
		if envMap, ok := m["env"].(map[string]any); ok {
			var entries []envEntry
			for _, k := range sortedKeys(envMap) {
				raw := envMap[k]
				hadVal := false
				if em, ok := raw.(map[string]any); ok {
					hadVal = strField(em, "value") != ""
				} else if raw != nil && fmt.Sprint(raw) != "" {
					hadVal = true
				}
				entries = append(entries, envEntry{key: k, hadValue: hadVal})
			}
			addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)
		}
		if addons, ok := m["addons"].([]any); ok {
			for _, a := range addons {
				plan := ""
				switch v := a.(type) {
				case string:
					plan = v
				case map[string]any:
					plan = strField(v, "plan")
				}
				lp := strings.ToLower(plan)
				switch {
				case strings.Contains(lp, "postgres"):
					warnings = append(warnings, portable.Warning{
						Project: projSlug,
						Message: fmt.Sprintf("Heroku addon %q detected; provision a Berth Managed PostgreSQL database (automated backups + PITR) and link DATABASE_URL", plan),
					})
				case strings.Contains(lp, "redis") || strings.Contains(lp, "valkey"):
					warnings = append(warnings, portable.Warning{
						Project: projSlug,
						Message: fmt.Sprintf("Heroku addon %q detected; provision a Berth Managed Redis/Valkey database and link REDIS_URL", plan),
					})
				case strings.Contains(lp, "mysql") || strings.Contains(lp, "jawsdb") || strings.Contains(lp, "cleardb"):
					warnings = append(warnings, portable.Warning{
						Project: projSlug,
						Message: fmt.Sprintf("Heroku addon %q detected; provision a Berth Managed MySQL database and link it to your service", plan),
					})
				case plan != "":
					warnings = append(warnings, portable.Warning{
						Project: projSlug,
						Message: fmt.Sprintf("Heroku addon %q is not automatically provisioned; configure the equivalent Berth capability or external service", plan),
					})
				}
			}
		}
		services = append(services, svc)
	}

	return &portable.Document{
		Projects: []portable.Project{{
			Name:         projName,
			Slug:         projSlug,
			Services:     services,
			Environments: []portable.Environment{prodEnv},
		}},
	}, warnings, nil
}

// ---- Smart Database Detection Post-Pass ----

// detectManagedDatabaseSuggestions scans converted image-based services for well-known
// database images (PostgreSQL, MySQL/MariaDB, Redis/Valkey, MongoDB) and emits actionable
// recommendations to use Berth's Managed Databases instead of raw containers.
func detectManagedDatabaseSuggestions(doc *portable.Document, warnings *[]portable.Warning) {
	if doc == nil {
		return
	}
	for _, p := range doc.Projects {
		for _, svc := range p.Services {
			if svc.Source.Type != core.SourceImage || svc.Source.Image == "" {
				continue
			}
			if kind := classifyDatabaseImage(svc.Source.Image); kind != "" {
				*warnings = append(*warnings, portable.Warning{
					Project: p.Slug,
					Service: svc.Slug,
					Message: fmt.Sprintf("image %q looks like %s; consider creating a Berth Managed %s database instead of a raw container to get automated backups, PITR, and automatic connection URL injection",
						svc.Source.Image, kind, kind),
				})
			}
		}
	}
}

func classifyDatabaseImage(image string) string {
	ref := strings.ToLower(strings.TrimSpace(image))
	// Strip digest (@sha256:...) and tag (:16-alpine).
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if lastSlash := strings.LastIndexByte(ref, '/'); lastSlash >= 0 {
		if colon := strings.IndexByte(ref[lastSlash:], ':'); colon >= 0 {
			ref = ref[:lastSlash+colon]
		}
	} else if colon := strings.IndexByte(ref, ':'); colon >= 0 {
		ref = ref[:colon]
	}
	// Strip registry prefix if present (docker.io/library/postgres -> postgres).
	ref = strings.TrimPrefix(ref, "docker.io/")
	ref = strings.TrimPrefix(ref, "library/")
	base := ref
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		base = ref[i+1:]
	}
	switch base {
	case "postgres", "postgresql", "postgis", "timescaledb", "timescaledb-ha", "pgvector":
		return "PostgreSQL"
	case "mysql", "mariadb", "percona":
		return "MySQL"
	case "redis", "redis-stack", "redis-stack-server", "valkey":
		return "Redis"
	case "mongo", "mongodb":
		return "MongoDB"
	default:
		return ""
	}
}
