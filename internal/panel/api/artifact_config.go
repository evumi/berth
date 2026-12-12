package api

import (
	"context"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func normalizeArtifact(sc *core.StaticConfig) error {
	switch sc.ArtifactKind {
	case "", "site", "doc", "slides", "data", "diagram", "gallery":
	default:
		return invalid("static.artifact_kind", "unknown artifact kind")
	}
	sc.Title = strings.TrimSpace(sc.Title)
	sc.Description = strings.TrimSpace(sc.Description)
	if utf8.RuneCountInString(sc.Title) > 120 || strings.IndexFunc(sc.Title, unicode.IsControl) >= 0 {
		return invalid("static.title", "use at most 120 characters on one line")
	}
	if utf8.RuneCountInString(sc.Description) > 500 {
		return invalid("static.description", "use at most 500 characters")
	}
	if len(sc.Tags) > 10 {
		return invalid("static.tags", "use at most 10 tags")
	}
	var tags []string
	for _, raw := range sc.Tags {
		tag := strings.ToLower(strings.Join(strings.Fields(raw), " "))
		if tag == "" || utf8.RuneCountInString(tag) > 64 || strings.Contains(tag, ",") || strings.IndexFunc(tag, unicode.IsControl) >= 0 {
			return invalid("static.tags", "use nonempty tags of up to 64 characters without commas")
		}
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	sc.Tags = tags
	return nil
}

func (s *server) validateArtifact(ctx context.Context, scoped store.OrgStore, svc *core.Service) error {
	sc := svc.Static
	if svc.Kind != core.ServiceKindStatic || sc == nil {
		return nil
	}
	if err := normalizeArtifact(sc); err != nil {
		return err
	}
	if len(sc.ProxyRoutes) > 10 {
		return invalid("static.proxy_routes", "use at most 10 service prefixes")
	}
	seen := map[string]bool{}
	for _, rt := range sc.ProxyRoutes {
		if !core.ValidStaticProxyPrefix(rt.Prefix) || seen[rt.Prefix] {
			return invalid("static.proxy_routes", "use unique absolute prefixes ending in / outside /_berth/")
		}
		seen[rt.Prefix] = true
		target, err := scoped.Service(ctx, rt.ServiceID)
		if err != nil {
			return err
		}
		if target.ProjectID != svc.ProjectID {
			return core.ErrNotFound
		}
		if !svc.StaticProxyTarget(target) {
			return invalid("static.proxy_routes", "select an HTTP service or Worker in this project")
		}
	}
	if sc.StatePublicWrite && !sc.StateEnabled {
		return invalid("static.state_public_write", "enable artifact state first")
	}
	if sc.StateEnabled {
		caps, err := scoped.ProjectCapabilities(ctx, svc.ProjectID)
		if err != nil {
			return err
		}
		if !slices.Contains(caps, core.CapabilityKV) {
			return invalid("static.state_enabled", "enable KV for the project first")
		}
	}
	return nil
}
