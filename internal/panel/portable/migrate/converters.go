package migrate

import (
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/portable"
)

// ---- Coolify ----

func convertCoolify(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "project_name", "name"), "Coolify Import")
	projSlug := toSlug(projName, "coolify-import")

	var apps []map[string]any
	if list, ok := m["applications"].([]any); ok {
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				apps = append(apps, obj)
			}
		}
	}
	if list, ok := m["_items"].([]any); ok {
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				apps = append(apps, obj)
			}
		}
	}
	if len(apps) == 0 {
		// Single Coolify application or compose service export.
		apps = append(apps, m)
	}

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	seenHosts := map[string]bool{}
	usedSlugs := map[string]bool{}
	var services []portable.Service

	for _, app := range apps {
		// If the Coolify resource embeds raw docker-compose YAML, delegate to Compose converter!
		if rawCompose := strField(app, "docker_compose_raw"); rawCompose != "" {
			subTree, err := decodeTree([]byte(rawCompose), FormatCompose)
			if err == nil {
				subDoc, subWarn, err := convertCompose(subTree, Options{ProjectName: projName, Now: opts.Now})
				if err == nil && len(subDoc.Projects) == 1 {
					warnings = append(warnings, subWarn...)
					mergeEmbeddedCompose(&services, &prodEnv, subDoc.Projects[0], usedSlugs, seenHosts)
					continue
				}
			}
		}

		appName := firstNonEmpty(strField(app, "name", "app_name"), "app")
		svcSlug := uniqueSlug(appName, usedSlugs)
		svc := defaultService(appName, svcSlug)

		buildPack := strings.ToLower(strField(app, "build_pack"))
		imgName := strField(app, "docker_registry_image_name", "image")
		imgTag := strField(app, "docker_registry_image_tag")
		repoURL := strField(app, "git_repository", "repository_url")

		switch {
		case buildPack == "dockerimage" || (imgName != "" && repoURL == ""):
			if imgTag != "" && !strings.Contains(imgName, ":") {
				imgName = imgName + ":" + imgTag
			}
			svc.Source = portable.Source{Type: core.SourceImage, Image: imgName}
		default:
			branch := firstNonEmpty(strField(app, "git_branch"), "main")
			subdir := strings.TrimPrefix(strField(app, "base_directory"), "/")
			df := strings.TrimPrefix(strField(app, "dockerfile_location"), "/")
			if buildPack != "dockerfile" && df == "Dockerfile" {
				df = ""
			}
			svc.Source = portable.Source{
				Type:           core.SourceGit,
				RepoURL:        repoURL,
				Branch:         branch,
				Subdir:         subdir,
				DockerfilePath: df,
			}
		}

		if p := parseFirstPort(app["ports_exposes"]); p > 0 {
			svc.Port = p
		}
		if cpu := parseCPUMilli(app["limits_cpus"]); cpu > 0 {
			svc.Resources.CPUMilli = cpu
		}
		if mem := parseMemoryMB(app["limits_memory"]); mem > 0 {
			svc.Resources.MemoryMB = mem
		}
		if cmd := parseCommandField(app["start_command"]); len(cmd) > 0 {
			svc.Command = cmd
		}
		if boolField(app, "health_check_enabled") {
			if hp := strField(app, "health_check_path"); strings.HasPrefix(hp, "/") {
				svc.Health.Path = hp
			}
			if hi := intField(app, "health_check_interval"); hi > 0 {
				svc.Health.IntervalSeconds = clampInt(hi, 5, 300)
			}
			if ht := intField(app, "health_check_timeout"); ht > 0 {
				svc.Health.TimeoutSeconds = clampInt(ht, 1, 60)
			}
		}

		// Volumes / persistent storages: check host_path FIRST so bind mounts never hide behind name.
		if storages, ok := app["persistent_storages"].([]any); ok {
			for _, st := range storages {
				if sm, ok := st.(map[string]any); ok {
					src := firstNonEmpty(strField(sm, "host_path"), strField(sm, "name"))
					dst := strField(sm, "mount_path")
					if vol, ok := sanitizeNamedVolume(src, dst, projSlug, svcSlug, &warnings); ok {
						appendServiceVolume(&svc, vol)
					}
				}
			}
		}
		if len(svc.Volumes) > 0 {
			svc.Strategy = core.StrategyRecreate
		}

		// Domains from fqdn.
		if fqdn := strField(app, "fqdn", "domains"); fqdn != "" {
			addDomains(&prodEnv, svcSlug, []string{fqdn}, seenHosts)
		}

		// Environment variables.
		var entries []envEntry
		for _, field := range []string{"environment_variables", "envs"} {
			if list, ok := app[field].([]any); ok {
				for _, item := range list {
					if em, ok := item.(map[string]any); ok {
						entries = append(entries, envEntry{
							key:       strField(em, "key", "name"),
							hadValue:  strField(em, "value") != "",
							buildTime: boolField(em, "is_build_time", "is_buildtime"),
						})
					}
				}
			} else if rawEnv, ok := app[field].(string); ok {
				entries = append(entries, parseDotEnvKeys(rawEnv)...)
			}
		}
		addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)

		services = append(services, svc)
	}

	if dbs, ok := m["databases"].([]any); ok && len(dbs) > 0 {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Message: fmt.Sprintf("Coolify export contains %d database(s); provision managed databases in Berth and restore dumps separately", len(dbs)),
		})
	}

	if len(services) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"Coolify export contains no importable applications"}}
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

// ---- Dokploy ----

func convertDokploy(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name", "projectName"), "Dokploy Import")
	projSlug := toSlug(projName, "dokploy-import")

	var apps []map[string]any
	if list, ok := m["applications"].([]any); ok {
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				apps = append(apps, obj)
			}
		}
	}
	// Dokploy project exports may nest applications under environments[].applications.
	if envs, ok := m["environments"].([]any); ok {
		for _, e := range envs {
			if em, ok := e.(map[string]any); ok {
				if list, ok := em["applications"].([]any); ok {
					for _, item := range list {
						if obj, ok := item.(map[string]any); ok {
							apps = append(apps, obj)
						}
					}
				}
			}
		}
	}
	if list, ok := m["_items"].([]any); ok {
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				apps = append(apps, obj)
			}
		}
	}
	if len(apps) == 0 && hasAny(m, "appName", "sourceType", "dockerImage", "buildType", "repository", "customGitUrl") {
		apps = append(apps, m)
	}

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	seenHosts := map[string]bool{}
	usedSlugs := map[string]bool{}
	var services []portable.Service

	for _, app := range apps {
		appName := firstNonEmpty(strField(app, "name", "appName"), "app")
		svcSlug := uniqueSlug(firstNonEmpty(strField(app, "appName"), appName), usedSlugs)
		svc := defaultService(appName, svcSlug)

		srcType := strings.ToLower(strField(app, "sourceType"))
		dockerImage := strField(app, "dockerImage")
		repoURL := firstNonEmpty(strField(app, "customGitUrl"), strField(app, "repository"))
		if repoURL != "" && !strings.Contains(repoURL, "://") {
			if owner := strField(app, "owner"); owner != "" {
				repoURL = "https://github.com/" + owner + "/" + repoURL
			}
		}

		if srcType == "docker" || (dockerImage != "" && repoURL == "") {
			svc.Source = portable.Source{Type: core.SourceImage, Image: dockerImage}
		} else {
			branch := firstNonEmpty(strField(app, "branch", "customGitBranch"), "main")
			buildType := strings.ToLower(strField(app, "buildType"))
			df := strings.TrimPrefix(strField(app, "dockerfile"), "/")
			if buildType != "" && buildType != "dockerfile" {
				df = ""
			}
			subdir := strings.TrimPrefix(strField(app, "buildPath", "dockerContextPath"), "/")
			if subdir == "." {
				subdir = ""
			}
			svc.Source = portable.Source{
				Type:           core.SourceGit,
				RepoURL:        repoURL,
				Branch:         branch,
				Subdir:         subdir,
				DockerfilePath: df,
			}
		}

		if reps := intField(app, "replicas"); reps >= 1 {
			svc.Replicas = clampInt(reps, 1, core.MaxReplicas)
		}
		if cpu := parseCPUMilli(app["cpuLimit"]); cpu > 0 {
			svc.Resources.CPUMilli = cpu
		}
		if mem := parseMemoryMB(app["memoryLimit"]); mem > 0 {
			svc.Resources.MemoryMB = mem
		}
		if cmd := parseCommandField(app["command"]); len(cmd) > 0 {
			svc.Command = cmd
		}

		// Domains and port extraction.
		if doms, ok := app["domains"].([]any); ok {
			for _, d := range doms {
				if dm, ok := d.(map[string]any); ok {
					if h := strField(dm, "host"); h != "" {
						addDomains(&prodEnv, svcSlug, []string{h}, seenHosts)
					}
					if p := parseFirstPort(dm["port"]); p > 0 {
						svc.Port = p
					}
				}
			}
		}

		// Mounts: allow named volumes, reject host bind mounts (rule 6).
		if mounts, ok := app["mounts"].([]any); ok {
			for _, mnt := range mounts {
				if mm, ok := mnt.(map[string]any); ok {
					mType := strings.ToLower(strField(mm, "type"))
					mountPath := strField(mm, "mountPath")
					if mType == "bind" || strField(mm, "hostPath") != "" {
						_, _ = sanitizeNamedVolume(firstNonEmpty(strField(mm, "hostPath"), "/host"), mountPath, projSlug, svcSlug, &warnings)
						continue
					}
					if mType == "file" {
						warnings = append(warnings, portable.Warning{
							Project: projSlug,
							Service: svcSlug,
							Message: fmt.Sprintf("skipped Dokploy file mount %q (upload config file in Berth Service -> Files)", mountPath),
						})
						continue
					}
					volName := firstNonEmpty(strField(mm, "volumeName"), "data")
					if vol, ok := sanitizeNamedVolume(volName, mountPath, projSlug, svcSlug, &warnings); ok {
						appendServiceVolume(&svc, vol)
					}
				}
			}
		}
		if len(svc.Volumes) > 0 {
			svc.Strategy = core.StrategyRecreate
		}

		// Env: Dokploy stores dotenv string in `env` and optional `buildArgs`.
		var entries []envEntry
		if envStr, ok := app["env"].(string); ok {
			entries = append(entries, parseDotEnvKeys(envStr)...)
		} else if envList, ok := app["env"].([]any); ok {
			for _, item := range envList {
				if em, ok := item.(map[string]any); ok {
					entries = append(entries, envEntry{key: strField(em, "key", "name"), hadValue: strField(em, "value") != ""})
				}
			}
		}
		if buildArgsStr, ok := app["buildArgs"].(string); ok {
			for _, e := range parseDotEnvKeys(buildArgsStr) {
				e.buildTime = true
				entries = append(entries, e)
			}
		}
		addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)

		services = append(services, svc)
	}

	// Handle embedded Dokploy compose definitions if present.
	if comps, ok := m["compose"].([]any); ok {
		for _, c := range comps {
			if cm, ok := c.(map[string]any); ok {
				if cf := strField(cm, "composeFile"); cf != "" {
					if subTree, err := decodeTree([]byte(cf), FormatCompose); err == nil {
						if subDoc, subWarn, err := convertCompose(subTree, Options{ProjectName: projName, Now: opts.Now}); err == nil && len(subDoc.Projects) == 1 {
							warnings = append(warnings, subWarn...)
							mergeEmbeddedCompose(&services, &prodEnv, subDoc.Projects[0], usedSlugs, seenHosts)
						}
					}
				}
			}
		}
	}

	for _, dbKind := range []string{"postgres", "mysql", "mariadb", "redis", "mongo"} {
		if list, ok := m[dbKind].([]any); ok && len(list) > 0 {
			warnings = append(warnings, portable.Warning{
				Project: projSlug,
				Message: fmt.Sprintf("Dokploy export includes %d %s database(s); create managed database service(s) in Berth and import dumps", len(list), dbKind),
			})
		}
	}

	if len(services) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"Dokploy export contains no importable applications"}}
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

// ---- CapRover ----

func convertCapRover(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	// Variant 1: CapRover One-Click App (captainVersion: 4 + services map).
	if _, ok := m["services"].(map[string]any); ok && (hasKey(m, "captainVersion") || hasKey(m, "caproverOneClickApp")) {
		projName := opts.ProjectName
		if meta, ok := m["caproverOneClickApp"].(map[string]any); ok {
			projName = firstNonEmpty(projName, strField(meta, "displayName"))
		}
		projName = firstNonEmpty(projName, "CapRover App")
		doc, warnings, err := convertCompose(m, Options{ProjectName: projName, Now: opts.Now})
		if err != nil {
			return nil, nil, err
		}
		if vars, ok := m["caproverOneClickApp"].(map[string]any); ok {
			if list, ok := vars["variables"].([]any); ok && len(list) > 0 {
				warnings = append(warnings, portable.Warning{
					Project: doc.Projects[0].Slug,
					Message: fmt.Sprintf("CapRover one-click template defines %d template variable(s); replace $$cap_* placeholders in service settings/variables", len(list)),
				})
			}
		}
		return doc, warnings, nil
	}

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	seenHosts := map[string]bool{}

	// Variant 2: captain-definition (schemaVersion: 2).
	if hasKey(m, "schemaVersion") && hasAny(m, "imageName", "dockerfilePath", "dockerfileLines") {
		projName := firstNonEmpty(opts.ProjectName, "CapRover Service")
		projSlug := toSlug(projName, "caprover-service")
		svc := defaultService(projName, projSlug)
		if img := strField(m, "imageName"); img != "" {
			svc.Source = portable.Source{Type: core.SourceImage, Image: img}
		} else {
			df := strings.TrimPrefix(strField(m, "dockerfilePath"), "./")
			svc.Source = portable.Source{Type: core.SourceGit, Branch: "main", DockerfilePath: df}
			if _, ok := m["dockerfileLines"]; ok {
				warnings = append(warnings, portable.Warning{
					Project: projSlug,
					Service: svc.Slug,
					Message: "captain-definition uses inline dockerfileLines; commit a Dockerfile to your repository and attach the Git repo in Berth",
				})
			} else {
				warnings = append(warnings, portable.Warning{
					Project: projSlug,
					Service: svc.Slug,
					Message: "captain-definition does not specify a Git repository URL; attach your repository in Berth after import",
				})
			}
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

	// Variant 3: CapRover App Backup/Config JSON (appName, instanceCount, containerHttpPort, envVars, volumes, customDomain).
	appName := firstNonEmpty(strField(m, "appName", "name"), opts.ProjectName, "caprover-app")
	projName := firstNonEmpty(opts.ProjectName, appName)
	projSlug := toSlug(projName, "caprover-app")
	svcSlug := toSlug(appName, "app")
	svc := defaultService(appName, svcSlug)

	if img := strField(m, "imageName", "image"); img != "" {
		svc.Source = portable.Source{Type: core.SourceImage, Image: img}
	} else {
		svc.Source = portable.Source{
			Type:           core.SourceGit,
			RepoURL:        strField(m, "repoUrl", "gitUrl"),
			Branch:         firstNonEmpty(strField(m, "branch"), "main"),
			DockerfilePath: strings.TrimPrefix(strField(m, "captainDefinitionRelativeFilePath"), "./"),
		}
	}
	if p := parseFirstPort(m["containerHttpPort"]); p > 0 {
		svc.Port = p
	}
	if reps := intField(m, "instanceCount"); reps >= 1 {
		svc.Replicas = clampInt(reps, 1, core.MaxReplicas)
	}
	if boolField(m, "notExposeAsWebApp") {
		svc.Public = false
		svc.Kind = core.ServiceBackground
		svc.Port = 0
	}
	if doms, ok := m["customDomain"].([]any); ok {
		for _, d := range doms {
			if dm, ok := d.(map[string]any); ok {
				addDomains(&prodEnv, svcSlug, []string{strField(dm, "publicDomain")}, seenHosts)
			} else if s, ok := d.(string); ok {
				addDomains(&prodEnv, svcSlug, []string{s}, seenHosts)
			}
		}
	}
	if vols, ok := m["volumes"].([]any); ok {
		for _, v := range vols {
			if vm, ok := v.(map[string]any); ok {
				// Check hostPath FIRST so host bind mounts never hide behind volumeName.
				src := firstNonEmpty(strField(vm, "hostPath"), strField(vm, "volumeName"))
				dst := strField(vm, "containerPath")
				if vol, ok := sanitizeNamedVolume(src, dst, projSlug, svcSlug, &warnings); ok {
					appendServiceVolume(&svc, vol)
				}
			}
		}
	}
	if len(svc.Volumes) > 0 {
		svc.Strategy = core.StrategyRecreate
	}
	if envs, ok := m["envVars"].([]any); ok {
		var entries []envEntry
		for _, item := range envs {
			if em, ok := item.(map[string]any); ok {
				entries = append(entries, envEntry{key: strField(em, "key"), hadValue: strField(em, "value") != ""})
			}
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

// ---- Vercel (vercel.json) ----

func convertVercel(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name"), "Vercel Import")
	projSlug := toSlug(projName, "vercel-import")
	svcSlug := projSlug

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	svc := defaultService(projName, svcSlug)
	svc.Port = 3000
	svc.Source = portable.Source{
		Type:   core.SourceGit,
		Branch: "main",
	}

	fw := strings.ToLower(strField(m, "framework"))
	outDir := strField(m, "outputDirectory")
	if outDir != "" && (fw == "vite" || fw == "create-react-app" || fw == "astro" || fw == "hugo" || fw == "static" || fw == "") && !hasKey(m, "functions") {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("detected outputDirectory %q; you can also switch this service to Berth zero-container static site mode", outDir),
		})
	}
	if buildCmd := strField(m, "buildCommand"); buildCmd != "" {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("Vercel buildCommand %q detected; Railpack auto-detects build scripts or configure via berth.json / Dockerfile", buildCmd),
		})
	}
	if crons, ok := m["crons"].([]any); ok && len(crons) > 0 {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("found %d Vercel cron(s): Berth reads vercel.json crons natively once the repository is linked and project Cron capability is enabled", len(crons)),
		})
	}
	if reds, ok := m["redirects"].([]any); ok && len(reds) > 0 {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("found %d Vercel redirect rule(s); configure path redirects in Berth Service -> Domains/Redirects or static _redirects", len(reds)),
		})
	}
	if rew, ok := m["rewrites"].([]any); ok && len(rew) > 0 {
		warnings = append(warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("found %d Vercel rewrite rule(s); review routing/SPA fallback settings in Berth", len(rew)),
		})
	}

	var entries []envEntry
	if envMap, ok := m["env"].(map[string]any); ok {
		for _, k := range sortedKeys(envMap) {
			entries = append(entries, envEntry{key: k, hadValue: fmt.Sprint(envMap[k]) != ""})
		}
	}
	if buildObj, ok := m["build"].(map[string]any); ok {
		if bEnv, ok := buildObj["env"].(map[string]any); ok {
			for _, k := range sortedKeys(bEnv) {
				entries = append(entries, envEntry{key: k, hadValue: fmt.Sprint(bEnv[k]) != "", buildTime: true})
			}
		}
	}
	addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)

	warnings = append(warnings, portable.Warning{
		Project: projSlug,
		Service: svcSlug,
		Message: "vercel.json does not contain a Git repository URL; connect your Git repository in Berth after import",
	})

	return &portable.Document{
		Projects: []portable.Project{{
			Name:         projName,
			Slug:         projSlug,
			Services:     []portable.Service{svc},
			Environments: []portable.Environment{prodEnv},
		}},
	}, warnings, nil
}

// ---- Docker Compose ----

func convertCompose(m map[string]any, opts Options) (*portable.Document, []portable.Warning, error) {
	svcsMap, ok := m["services"].(map[string]any)
	if !ok || len(svcsMap) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"compose document contains no services"}}
	}
	projName := firstNonEmpty(opts.ProjectName, strField(m, "name"), "Compose Import")
	projSlug := toSlug(projName, "compose-import")

	var warnings []portable.Warning
	prodEnv := portable.Environment{Name: portable.ProductionName, Variables: []portable.Variable{}, Domains: []portable.Domain{}}
	seenHosts := map[string]bool{}
	usedSlugs := map[string]bool{}
	var services []portable.Service

	for _, name := range sortedKeys(svcsMap) {
		rawSvc, ok := svcsMap[name].(map[string]any)
		if !ok {
			continue
		}
		svcSlug := uniqueSlug(name, usedSlugs)
		svc := defaultService(name, svcSlug)

		// Security guards (AGENTS.md rule 6).
		if boolField(rawSvc, "privileged") {
			warnings = append(warnings, portable.Warning{
				Project: projSlug,
				Service: svcSlug,
				Message: "dropped privileged: true (forbidden by Berth security rules)",
			})
		}
		if strings.EqualFold(strField(rawSvc, "network_mode"), "host") {
			warnings = append(warnings, portable.Warning{
				Project: projSlug,
				Service: svcSlug,
				Message: "dropped network_mode: host (user containers run on isolated environment bridge networks in Berth)",
			})
		}
		for _, flag := range []string{"cap_add", "devices", "security_opt"} {
			if raw, ok := rawSvc[flag]; ok && raw != nil {
				warnings = append(warnings, portable.Warning{
					Project: projSlug,
					Service: svcSlug,
					Message: fmt.Sprintf("dropped %s (forbidden by Berth container isolation rules)", flag),
				})
			}
		}
		for _, ns := range []string{"pid", "ipc", "uts", "userns_mode"} {
			if strings.EqualFold(strField(rawSvc, ns), "host") {
				warnings = append(warnings, portable.Warning{
					Project: projSlug,
					Service: svcSlug,
					Message: fmt.Sprintf("dropped %s: host (forbidden by Berth container isolation rules)", ns),
				})
			}
		}

		// Source: image or build.
		img := strField(rawSvc, "image")
		if buildVal, hasBuild := rawSvc["build"]; hasBuild && buildVal != nil {
			var subdir, df string
			switch bt := buildVal.(type) {
			case string:
				subdir = strings.TrimPrefix(strings.TrimSpace(bt), "./")
			case map[string]any:
				subdir = strings.TrimPrefix(strField(bt, "context"), "./")
				df = strings.TrimPrefix(strField(bt, "dockerfile"), "./")
			}
			if subdir == "." {
				subdir = ""
			}
			svc.Source = portable.Source{
				Type:           core.SourceGit,
				Branch:         "main",
				Subdir:         subdir,
				DockerfilePath: df,
			}
		} else if img != "" {
			svc.Source = portable.Source{Type: core.SourceImage, Image: img}
		} else {
			warnings = append(warnings, portable.Warning{
				Project: projSlug,
				Service: svcSlug,
				Message: "service has neither image nor build defined; skipped",
			})
			continue
		}

		// Ports / expose.
		portFound := 0
		var extraPorts []int
		seenExtra := map[int]bool{}
		if ports, ok := rawSvc["ports"].([]any); ok {
			for _, p := range ports {
				var pn int
				switch pt := p.(type) {
				case map[string]any:
					pn = parseFirstPort(pt["target"])
				default:
					pn = parseFirstPort(pt)
				}
				if pn > 0 {
					if portFound == 0 {
						portFound = pn
					} else if pn != portFound && !seenExtra[pn] && len(extraPorts) < 4 {
						seenExtra[pn] = true
						extraPorts = append(extraPorts, pn)
					}
				}
			}
		}
		if portFound == 0 {
			if expose, ok := rawSvc["expose"].([]any); ok {
				for _, p := range expose {
					if pn := parseFirstPort(p); pn > 0 {
						portFound = pn
						break
					}
				}
			}
		}
		if portFound > 0 {
			svc.Port = portFound
			svc.ExtraPorts = extraPorts
			svc.Public = hasKey(rawSvc, "ports")
		} else {
			svc.Port = 0
			svc.Public = false
			svc.Kind = core.ServiceBackground
		}

		if cmd := parseCommandField(rawSvc["command"]); len(cmd) > 0 {
			svc.Command = cmd
		}
		if ep := parseCommandField(rawSvc["entrypoint"]); len(ep) > 0 {
			svc.Entrypoint = ep
		}
		if user := strField(rawSvc, "user"); user != "" {
			if core.ValidRunUser(user) {
				svc.User = user
			} else {
				warnings = append(warnings, portable.Warning{Project: projSlug, Service: svcSlug, Message: fmt.Sprintf("ignored invalid user %q", user)})
			}
		}

		// Deploy replicas and resource limits.
		if dep, ok := rawSvc["deploy"].(map[string]any); ok {
			if reps := intField(dep, "replicas"); reps >= 1 {
				svc.Replicas = clampInt(reps, 1, core.MaxReplicas)
			}
			if res, ok := dep["resources"].(map[string]any); ok {
				if lim, ok := res["limits"].(map[string]any); ok {
					if cpu := parseCPUMilli(lim["cpus"]); cpu > 0 {
						svc.Resources.CPUMilli = cpu
					}
					if mem := parseMemoryMB(lim["memory"]); mem > 0 {
						svc.Resources.MemoryMB = mem
					}
				}
			}
		}

		// Volumes.
		if vols, ok := rawSvc["volumes"].([]any); ok {
			for _, v := range vols {
				switch vt := v.(type) {
				case string:
					parts := strings.Split(vt, ":")
					if len(parts) >= 2 {
						if vol, ok := sanitizeNamedVolume(parts[0], parts[1], projSlug, svcSlug, &warnings); ok {
							appendServiceVolume(&svc, vol)
						}
					}
				case map[string]any:
					mType := strings.ToLower(strField(vt, "type"))
					if mType != "" && mType != "volume" {
						warnings = append(warnings, portable.Warning{
							Project: projSlug,
							Service: svcSlug,
							Message: fmt.Sprintf("dropped Compose %s mount for %q (only named volumes are allowed in Berth)", mType, strField(vt, "target")),
						})
						continue
					}
					if vol, ok := sanitizeNamedVolume(strField(vt, "source"), strField(vt, "target"), projSlug, svcSlug, &warnings); ok {
						appendServiceVolume(&svc, vol)
					}
				}
			}
		}
		if len(svc.Volumes) > 0 {
			svc.Strategy = core.StrategyRecreate
		}

		// Extract Traefik Host(`...`) labels into custom domains.
		beforeDom := len(prodEnv.Domains)
		extractTraefikDomains(rawSvc["labels"], &prodEnv, svcSlug, seenHosts)
		if len(prodEnv.Domains) > beforeDom && svc.Port > 0 {
			svc.Public = true
		}

		// Environment variables.
		var entries []envEntry
		switch ev := rawSvc["environment"].(type) {
		case map[string]any:
			for _, k := range sortedKeys(ev) {
				entries = append(entries, envEntry{key: k, hadValue: ev[k] != nil && fmt.Sprint(ev[k]) != ""})
			}
		case []any:
			for _, item := range ev {
				s := strings.TrimSpace(fmt.Sprint(item))
				k, v, hasEq := strings.Cut(s, "=")
				entries = append(entries, envEntry{key: k, hadValue: hasEq && strings.TrimSpace(v) != ""})
			}
		}
		addEnvKeys(&prodEnv, svcSlug, entries, projSlug, &warnings)

		services = append(services, svc)
	}

	if len(services) == 0 {
		return nil, nil, &portable.Error{Problems: []string{"compose document produced no importable services"}}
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

func extractTraefikDomains(labels any, env *portable.Environment, svcSlug string, seenHosts map[string]bool) {
	checkVal := func(val string) {
		for {
			idx := strings.Index(val, "Host(")
			if idx < 0 {
				return
			}
			val = val[idx+5:]
			end := strings.IndexByte(val, ')')
			if end < 0 {
				return
			}
			inside := val[:end]
			for _, part := range strings.Split(inside, ",") {
				host := strings.Trim(strings.TrimSpace(part), "`\"'")
				addDomains(env, svcSlug, []string{host}, seenHosts)
			}
			val = val[end+1:]
		}
	}
	switch t := labels.(type) {
	case map[string]any:
		for _, k := range sortedKeys(t) {
			if strings.Contains(strings.ToLower(k), "traefik") && strings.Contains(strings.ToLower(k), "rule") {
				checkVal(fmt.Sprint(t[k]))
			}
		}
	case []any:
		for _, item := range t {
			s := fmt.Sprint(item)
			if strings.Contains(strings.ToLower(s), "traefik") {
				checkVal(s)
			}
		}
	}
}

func mergeEmbeddedCompose(services *[]portable.Service, prodEnv *portable.Environment, sub portable.Project, usedSlugs, seenHosts map[string]bool) {
	slugMap := make(map[string]string, len(sub.Services))
	for _, sv := range sub.Services {
		oldSlug := sv.Slug
		newSlug := uniqueSlug(oldSlug, usedSlugs)
		sv.Slug = newSlug
		slugMap[oldSlug] = newSlug
		*services = append(*services, sv)
	}
	if len(sub.Environments) == 0 {
		return
	}
	seenVars := make(map[string]bool, len(prodEnv.Variables))
	for _, v := range prodEnv.Variables {
		seenVars[v.Service+"\x00"+v.Key] = true
	}
	for _, v := range sub.Environments[0].Variables {
		if mapped, ok := slugMap[v.Service]; ok {
			v.Service = mapped
		}
		k := v.Service + "\x00" + v.Key
		if seenVars[k] {
			continue
		}
		seenVars[k] = true
		prodEnv.Variables = append(prodEnv.Variables, v)
	}
	for _, d := range sub.Environments[0].Domains {
		if mapped, ok := slugMap[d.Service]; ok {
			d.Service = mapped
		}
		host := strings.ToLower(strings.TrimSpace(d.Hostname))
		if host == "" || seenHosts[host] {
			continue
		}
		seenHosts[host] = true
		prodEnv.Domains = append(prodEnv.Domains, d)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
