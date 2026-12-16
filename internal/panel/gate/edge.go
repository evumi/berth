package gate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/routing"
)

var _ routing.EdgeSource = (*Gate)(nil)

// EdgeInput decides which domains go through the edge: every ordinary application domain, so platform failures
// are distinguishable from application HTTP error responses. Each domain's environment, project and
// service are loaded through the domain's own org.
func (g *Gate) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	st := routing.CachedStore(ctx, g.c.Store)
	revoked, err := st.System().RevokedShareLinks(ctx, g.c.Now())
	if err != nil {
		return nil, fmt.Errorf("revoked share links: %w", err)
	}
	saltDay, salt, nextSaltDay, nextSalt := g.visitorSalts()
	powKey, prevPowKey, nextPowKey := g.attackModeKeys()
	out := &routing.EdgeInput{
		PanelURL:           g.panelURL(),
		PublicKeys:         g.PublicKeys(),
		Revoked:            revoked,
		VisitorSaltDay:     saltDay,
		VisitorSalt:        salt,
		NextVisitorSaltDay: nextSaltDay,
		NextVisitorSalt:    nextSalt,
		PowKey:             powKey,
		PrevPowKey:         prevPowKey,
		NextPowKey:         nextPowKey,
		FlagsKey:           g.flagsCookieKey(),
		Hosts:              map[string]routing.EdgeHost{},
	}
	type envKey struct{ org, id string }
	envs := map[envKey]*core.Environment{}
	projects := map[envKey]*core.Project{}
	metas := map[[3]string]*agentpb.EdgeDeployment{}
	analyticsCache := map[[3]string]*core.AnalyticsProfile{}
	redirects := map[[2]string][]core.EdgeRedirect{}
	flagsCache := map[envKey][]byte{}
	skip := func(err error) bool { return errors.Is(err, core.ErrNotFound) }
	for _, d := range domains {
		// Storage authenticates with S3 signatures and bucket policies, never preview cookies.
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		os := st.Org(d.OrgID)
		ek := envKey{d.OrgID, d.EnvironmentID}
		env, ok := envs[ek]
		if !ok {
			env, err = os.Environment(ctx, d.EnvironmentID)
			if skip(err) {
				envs[ek] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			envs[ek] = env
		}
		if env == nil || env.Status == core.EnvDeleted {
			continue
		}
		pk := envKey{d.OrgID, env.ProjectID}
		p, ok := projects[pk]
		if !ok {
			p, err = os.Project(ctx, env.ProjectID)
			if skip(err) {
				projects[pk] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			projects[pk] = p
		}
		if p == nil {
			continue
		}
		protected, toolbar := p.Protected(env.Kind), p.ToolbarOn(env.Kind)
		mk := [3]string{d.OrgID, d.ServiceID, d.EnvironmentID}
		meta, ok := metas[mk]
		if !ok {
			meta, err = g.deployment(ctx, d, env, p, protected)
			if skip(err) {
				metas[mk] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			metas[mk] = meta
		}
		if meta == nil {
			continue
		}
		analytics, ok := analyticsCache[mk]
		if !ok {
			analytics, err = g.analyticsProfile(ctx, d, env)
			if err != nil {
				return nil, err
			}
			analyticsCache[mk] = analytics
		}
		rk := [2]string{d.OrgID, d.ServiceID}
		reds, ok := redirects[rk]
		if !ok {
			reds, err = os.EdgeRedirects(ctx, d.ServiceID)
			if skip(err) {
				reds = nil
			} else if err != nil {
				return nil, fmt.Errorf("edge redirects: %w", err)
			}
			redirects[rk] = reds
		}
		flagsJSON, ok := flagsCache[ek]
		if !ok {
			if fd, ferr := os.FlagDocument(ctx, d.EnvironmentID); ferr == nil {
				if parsed, perr := flags.Parse(fd.Document); perr == nil {
					payload, merr := flags.MarshalEdgePayload(parsed)
					if merr != nil {
						g.c.Log.Warn("edge feature flags payload skipped", "org", d.OrgID, "env", d.EnvironmentID, "err", merr)
					} else {
						flagsJSON = payload
					}
				}
			} else if !skip(ferr) {
				return nil, fmt.Errorf("edge feature flags: %w", ferr)
			}
			flagsCache[ek] = flagsJSON
		}
		out.Hosts[d.ID] = routing.EdgeHost{Protected: protected, Toolbar: toolbar, ForwardUser: protected && p.Protection.ForwardUser, Deployment: meta, Analytics: analytics, Redirects: reds, FlagsJSON: flagsJSON}
	}
	return out, nil
}

// analyticsProfile is the collection script of a production domain whose service is bound to
// its Evumi site in host mode (BERTH-INTEGRATION.md 8.2). nil: no analytics on that domain.
func (g *Gate) analyticsProfile(ctx context.Context, d core.Domain, env *core.Environment) (*core.AnalyticsProfile, error) {
	if env.Kind != core.EnvProduction {
		return nil, nil
	}
	os := routing.CachedStore(ctx, g.c.Store).Org(d.OrgID)
	b, err := os.AnalyticsBinding(ctx, d.ServiceID, env.ID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analytics binding: %w", err)
	}
	if b.CollectionMode != core.AnalyticsCollectionHost || b.ConnectionID == "" || b.SiteDomain == "" {
		return nil, nil
	}
	c, err := os.AnalyticsConnection(ctx, b.ConnectionID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analytics connection: %w", err)
	}
	// Collection needs no token, so a lapsed authorization keeps counting pageviews.
	if c.Status == core.AnalyticsConnectionRevoked {
		return nil, nil
	}
	p, err := os.AnalyticsProvider(ctx, c.ProviderID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analytics provider: %w", err)
	}
	if p.Status != core.AnalyticsProviderActive {
		return nil, nil
	}
	base := strings.TrimRight(p.AppURL, "/")
	return &core.AnalyticsProfile{
		ScriptURL:  base + "/js/script.js",
		DataDomain: b.SiteDomain,
		DataAPI:    base + "/api/event",
		Version:    b.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}, nil
}

// deployment is the toolbar's metadata for one (service, environment).
func (g *Gate) deployment(ctx context.Context, d core.Domain, env *core.Environment, p *core.Project, protected bool) (*agentpb.EdgeDeployment, error) {
	os := routing.CachedStore(ctx, g.c.Store).Org(d.OrgID)
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return nil, err
	}
	m := &agentpb.EdgeDeployment{EnvName: env.Name, EnvKind: string(env.Kind), ServiceName: svc.Name, Branch: svc.Source.Branch}
	if env.Kind == core.EnvPreview {
		m.Branch, m.CommitSha, m.PrNumber = env.Branch, env.HeadSHA, int32(env.PRNumber)
		if l, err := os.PreviewLink(ctx, env.ID); err == nil && l.RepoFullName != "" && env.PRNumber > 0 {
			m.PrUrl = g.c.GitHubWebURL + "/" + l.RepoFullName + "/pull/" + strconv.Itoa(env.PRNumber)
		}
	}
	deps, err := os.Deployments(ctx, svc.ID, env.ID, 1)
	if err != nil {
		return nil, err
	}
	shown := (*core.Deployment)(nil)
	if live, err := os.LiveDeployment(ctx, svc.ID, env.ID); err == nil {
		shown = live
	} else if len(deps) > 0 {
		shown = &deps[0]
	}
	if shown != nil {
		m.DeploymentId, m.Status = shown.ID, string(shown.Status)
		if shown.CommitSHA != "" {
			m.CommitSha = shown.CommitSHA
		}
		m.CommitMessage = firstLine(shown.CommitMessage, 200)
	}
	if len(deps) > 0 && deps[0].ID != m.DeploymentId {
		// A newer deployment is under way or failed: the toolbar shows that state.
		m.Status = string(deps[0].Status)
	}
	if pu := g.panelURL(); pu != "" {
		envQ := "?" + url.Values{"env": {env.ID}}.Encode()
		base := pu + "/o/" + url.PathEscape(d.OrgID)
		m.OpenUrl = base + "/services/" + url.PathEscape(svc.ID) + envQ
		m.LogsUrl = base + "/services/" + url.PathEscape(svc.ID) + "/logs" + envQ
		if protected {
			m.ShareUrl = base + "/projects/" + url.PathEscape(p.ID) + "?" + url.Values{"env": {env.ID}, "share": {"1"}}.Encode()
		}
	}
	return m, nil
}

func firstLine(s string, max int) string {
	for i, c := range s {
		if c == '\n' || c == '\r' {
			s = s[:i]
			break
		}
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}
