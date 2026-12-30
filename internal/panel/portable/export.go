package portable

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Selection says what to export. Every ID is loaded through the org-scoped store, so an ID of
// another organization is core.ErrNotFound.
type Selection struct {
	// ProjectIDs to export; empty exports every project of the org.
	ProjectIDs []string
	// ServiceIDs narrows the export to these services (their project is exported with them).
	ServiceIDs []string
	// Values marks variables as encrypted and returns their references for sealing.
	Values bool
	Now    time.Time
}

// Supported reports whether a service of this source type is exported and imported. Database
// and Worker services carry data or editor state that a settings file cannot move.
func Supported(t core.SourceType) bool {
	return t == core.SourceGit || t == core.SourceImage || t == core.SourceCompose
}

// Export builds the document for sel from os. When sel.Values is set, it also returns the
// variables to seal into the envelope (secrets.Box.SealExport); values are never read here.
func Export(ctx context.Context, os store.OrgStore, sel Selection) (*Document, []secrets.ExportRef, error) {
	doc := &Document{APIVersion: APIVersion, Kind: Kind, Metadata: Metadata{ExportedAt: sel.Now.UTC(), Values: "excluded"}}
	if sel.Values {
		doc.Metadata.Values = "encrypted"
	}
	var projects []core.Project
	onlyServices := map[string]bool{}
	switch {
	case len(sel.ServiceIDs) > 0:
		doc.Metadata.Scope = "service"
		seen := map[string]bool{}
		for _, id := range sel.ServiceIDs {
			svc, err := os.Service(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			if svc.Platform != "" || svc.Deleting {
				return nil, nil, fmt.Errorf("service %s: %w", id, core.ErrNotFound)
			}
			if !Supported(svc.Source.Type) {
				return nil, nil, &Error{[]string{fmt.Sprintf("%s services cannot be exported yet", svc.Source.Type)}}
			}
			onlyServices[svc.ID] = true
			if !seen[svc.ProjectID] {
				seen[svc.ProjectID] = true
				p, err := os.Project(ctx, svc.ProjectID)
				if err != nil {
					return nil, nil, err
				}
				projects = append(projects, *p)
			}
		}
		if len(sel.ProjectIDs) > 0 {
			for _, p := range projects {
				if !slices.Contains(sel.ProjectIDs, p.ID) {
					return nil, nil, &Error{[]string{"service_ids must belong to project_ids"}}
				}
			}
		}
	case len(sel.ProjectIDs) > 0:
		doc.Metadata.Scope = "project"
		seen := map[string]bool{}
		for _, id := range sel.ProjectIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			p, err := os.Project(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			projects = append(projects, *p)
		}
	default:
		doc.Metadata.Scope = "org"
		all, err := os.Projects(ctx)
		if err != nil {
			return nil, nil, err
		}
		projects = all
	}
	if len(projects) > MaxProjects {
		return nil, nil, &Error{[]string{fmt.Sprintf("at most %d projects per export", MaxProjects)}}
	}
	var refs []secrets.ExportRef
	for i := range projects {
		p := &projects[i]
		if p.Deleting {
			if doc.Metadata.Scope != "org" {
				return nil, nil, fmt.Errorf("project %s: %w", p.ID, core.ErrNotFound)
			}
			continue
		}
		out, prefs, err := exportProject(ctx, os, p, onlyServices, sel.Values, &doc.Metadata.Warnings)
		if err != nil {
			return nil, nil, err
		}
		doc.Projects = append(doc.Projects, *out)
		refs = append(refs, prefs...)
	}
	if len(doc.Projects) == 0 {
		return nil, nil, &Error{[]string{"nothing to export"}}
	}
	return doc, refs, nil
}

func exportProject(ctx context.Context, os store.OrgStore, p *core.Project, only map[string]bool, values bool, warns *[]Warning) (*Project, []secrets.ExportRef, error) {
	keys, err := os.PreviewCopyKeys(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	prot, tb := p.Protection, p.Toolbar
	out := &Project{Name: p.Name, Slug: p.Slug, Protection: &prot, Toolbar: &tb,
		Previews: &Previews{Enabled: p.PreviewsEnabled, IdleHours: p.PreviewIdleHours, CopyKeys: nonNil(keys)}, Services: []Service{}}
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	slugByID := map[string]string{}
	for i := range svcs {
		svc := &svcs[i]
		if svc.Platform != "" || svc.Deleting || (len(only) > 0 && !only[svc.ID]) {
			continue
		}
		if !Supported(svc.Source.Type) {
			*warns = append(*warns, Warning{Project: p.Slug, Service: svc.Slug,
				Message: fmt.Sprintf("%s services are not exported; recreate it and its variables on the target", svc.Source.Type)})
			continue
		}
		es, w := FromService(svc)
		for _, m := range w {
			*warns = append(*warns, Warning{Project: p.Slug, Service: svc.Slug, Message: m})
		}
		out.Services = append(out.Services, es)
		slugByID[svc.ID] = svc.Slug
	}
	// A shared volume names its owner by slug, also when the owner itself is not exported.
	slugOf := map[string]string{}
	for i := range svcs {
		slugOf[svcs[i].ID] = svcs[i].Slug
	}
	for i := range out.Services {
		out.Services[i].Volumes = VolumesBySlug(out.Services[i].Volumes, slugOf)
	}
	envs, err := os.Environments(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	var refs []secrets.ExportRef
	for i := range envs {
		e := &envs[i]
		if e.Kind != core.EnvProduction {
			continue
		}
		oe := Environment{Name: ProductionName, Variables: []Variable{}, Domains: []Domain{}}
		vars, err := os.Variables(ctx, e.ID)
		if err != nil {
			return nil, nil, err
		}
		for j := range vars {
			v := &vars[j]
			slug := ""
			if v.ServiceID != "" {
				var ok bool
				if slug, ok = slugByID[v.ServiceID]; !ok {
					continue // a platform, unsupported or unselected service's variable
				}
			}
			ov := Variable{Key: v.Key, Service: slug, BuildTime: v.BuildTime, Encrypted: values}
			oe.Variables = append(oe.Variables, ov)
			if values {
				refs = append(refs, secrets.ExportRef{Ref: Ref(p.Slug, ProductionName, slug, v.Key), EnvironmentID: e.ID, VariableID: v.ID})
			}
		}
		sort.SliceStable(oe.Variables, func(a, b int) bool {
			if oe.Variables[a].Service != oe.Variables[b].Service {
				return oe.Variables[a].Service < oe.Variables[b].Service
			}
			return oe.Variables[a].Key < oe.Variables[b].Key
		})
		// Config files are listed (path, owner, mode, size), never their content: like the
		// variables' values, they are entered again on the target.
		for j := range svcs {
			slug, ok := slugByID[svcs[j].ID]
			if !ok {
				continue
			}
			files, err := os.ServiceFiles(ctx, e.ID, svcs[j].ID)
			if err != nil {
				return nil, nil, err
			}
			for _, f := range files {
				oe.ConfigFiles = append(oe.ConfigFiles, ConfigFile{Service: slug, Path: f.Path, Mode: f.Mode, UID: f.UID, GID: f.GID, Size: f.Size})
			}
			if len(files) > 0 {
				*warns = append(*warns, Warning{Project: p.Slug, Service: slug,
					Message: fmt.Sprintf("%d config file(s) are listed without their content; add them again on the target before it starts", len(files))})
			}
		}
		doms, err := os.ProjectDomains(ctx, p.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, d := range doms {
			slug, ok := slugByID[d.ServiceID]
			// Generated names belong to the panel that assigned them; storage hostnames to buckets.
			if !ok || d.EnvironmentID != e.ID || d.Generated || d.StorageBucket != "" || d.StorageEndpoint || d.StorageCustom {
				continue
			}
			oe.Domains = append(oe.Domains, Domain{Hostname: d.Hostname, Service: slug})
		}
		out.Environments = append(out.Environments, oe)
	}
	return out, refs, nil
}

// FromService is the exported form of svc and what it had to leave out.
func FromService(svc *core.Service) (Service, []string) {
	var warns []string
	src := svc.Source
	if src.GitHubRepoID != 0 {
		warns = append(warns, "connected through the GitHub App; reconnect the repository on the target to deploy on push")
	}
	if src.GitConnectionID != "" {
		warns = append(warns, "connected through a GitLab or Gitea connection; reconnect the repository on the target to deploy on push")
	}
	if src.RegistryCredentialID != "" {
		warns = append(warns, "uses an image pull credential; choose one on the target")
	}
	b := svc.Build
	if b.Actions != nil {
		a := *b.Actions
		a.RunsOn.Labels = slices.Clone(a.RunsOn.Labels)
		if a.RegistryCredentialID != "" {
			warns = append(warns, "the GitHub Actions build uses an image pull credential; choose one on the target")
			a.RegistryCredentialID = ""
		}
		b.Actions = &a
	}
	var duck *core.DuckDB
	if svc.DuckDB != nil {
		d := *svc.DuckDB
		if d.R2 != nil {
			r2 := *d.R2
			d.R2 = &r2
		}
		duck = &d
	}
	return Service{
		Name: svc.Name, Slug: svc.Slug,
		Source: Source{Type: src.Type, RepoURL: src.RepoURL, Branch: src.Branch, Subdir: src.Subdir, DockerfilePath: src.DockerfilePath,
			Image: src.Image, ComposeFile: src.ComposeFile, ComposeService: src.ComposeService},
		Kind: svc.Kind,
		Port: svc.Port, ExtraPorts: slices.Clone(svc.ExtraPorts), Public: svc.Public, Replicas: svc.Replicas, Strategy: svc.Strategy, CanaryPercent: svc.Canary,
		Health: svc.Health,
		Resources: Resources{CPUMilli: svc.Resources.CPUMilli, CPURequestMilli: svc.Resources.CPURequestMilli, MemoryMB: svc.Resources.MemoryMB,
			MemoryRequestMB: svc.Resources.MemoryRequestMB, MemoryPriority: svc.Resources.MemoryPriority},
		DrainSeconds: svc.DrainSecs, StopGraceSeconds: svc.StopGrace,
		Command: slices.Clone(svc.Command), Entrypoint: slices.Clone(svc.Entrypoint), User: svc.User, Volumes: slices.Clone(svc.Volumes), VolumeOverlap: svc.VolumeOverlap, DuckDB: duck,
		InstanceAddressing: svc.InstanceAddressing, DeploymentRegions: slices.Clone(svc.DeploymentRegions),
		Build: b, ProductionDeploy: svc.ProductionDeploy, OTel: cloneServiceOTel(svc.OTel), ScaleToZero: cloneScaleToZero(svc.ScaleToZero),
	}, warns
}

// ToCore is the service the import creates from s (server-owned fields unset).
func (s *Service) ToCore() core.Service {
	b := s.Build
	if b.Actions != nil {
		a := *b.Actions
		a.RunsOn.Labels = slices.Clone(a.RunsOn.Labels)
		a.RegistryCredentialID = ""
		b.Actions = &a
	}
	var duck *core.DuckDB
	if s.DuckDB != nil {
		d := *s.DuckDB
		if d.R2 != nil {
			r2 := *d.R2
			d.R2 = &r2
		}
		duck = &d
	}
	return core.Service{
		Name: s.Name, Slug: s.Slug,
		Source: core.Source{Type: s.Source.Type, RepoURL: s.Source.RepoURL, Branch: s.Source.Branch, Subdir: s.Source.Subdir,
			DockerfilePath: s.Source.DockerfilePath, Image: s.Source.Image, ComposeFile: s.Source.ComposeFile, ComposeService: s.Source.ComposeService},
		Kind: s.Kind, Port: s.Port, ExtraPorts: slices.Clone(s.ExtraPorts), Public: s.Public, Replicas: s.Replicas, Strategy: s.Strategy, Canary: s.CanaryPercent, Health: s.Health,
		Resources: core.Resources{CPUMilli: s.Resources.CPUMilli, CPURequestMilli: s.Resources.CPURequestMilli, MemoryMB: s.Resources.MemoryMB,
			MemoryRequestMB: s.Resources.MemoryRequestMB, MemoryPriority: s.Resources.MemoryPriority},
		DrainSecs: s.DrainSeconds, StopGrace: s.StopGraceSeconds, Command: slices.Clone(s.Command), Entrypoint: slices.Clone(s.Entrypoint), User: s.User, Volumes: slices.Clone(s.Volumes),
		VolumeOverlap: s.VolumeOverlap, DuckDB: duck, InstanceAddressing: s.InstanceAddressing,
		DeploymentRegions: slices.Clone(s.DeploymentRegions), Build: b, ProductionDeploy: s.ProductionDeploy, OTel: cloneServiceOTel(s.OTel), ScaleToZero: cloneScaleToZero(s.ScaleToZero),
	}
}

func cloneScaleToZero(in *core.ScaleToZero) *core.ScaleToZero {
	if in == nil {
		return nil
	}
	c := *in
	return &c
}

func cloneServiceOTel(in *core.ServiceOTel) *core.ServiceOTel {
	if in == nil {
		return nil
	}
	cp := *in
	if in.TracesSamplerRatio != nil {
		v := *in.TracesSamplerRatio
		cp.TracesSamplerRatio = &v
	}
	if in.StoreNormalRatio != nil {
		v := *in.StoreNormalRatio
		cp.StoreNormalRatio = &v
	}
	cp.Signals = slices.Clone(in.Signals)
	cp.BrowserAllowedOrigins = slices.Clone(in.BrowserAllowedOrigins)
	return &cp
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}
