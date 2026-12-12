package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/analytics"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/oauth"
)

// Static analytics is best effort. Coalesce edits during provisioning and
// re-read the committed service so a late create callback cannot undo an opt-out.
type staticAnalyticsQueue struct {
	mu      sync.Mutex
	pending map[string]*staticAnalyticsJob
}

type staticAnalyticsJob struct {
	org, service, user string
	afterConnect       bool
	canEnableProject   bool
}

// Capture the caller's authority before leaving the request. A deployment-only
// grant can resume a site but cannot provision tracking or a project capability.
func (s *server) scheduleStaticAnalytics(r *http.Request, svc *core.Service) {
	if s.d.Analytics == nil || !core.CanEditArchitecture(s.effectiveRole(r, svc.ProjectID)) || s.bearerNeeds(r, oauth.ScopeServicesWrite) != nil {
		return
	}
	s.queueStaticAnalytics(&staticAnalyticsJob{
		org: svc.OrgID, service: svc.ID, user: s.user(r).ID,
		canEnableProject: s.bearerNeeds(r, oauth.ScopeCapabilitiesWrite) == nil,
	})
}

func (s *server) queueStaticAnalytics(job *staticAnalyticsJob) {
	if s.d.Analytics == nil {
		return
	}
	org, service := job.org, job.service
	q := &s.staticAnalytics
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = make(map[string]*staticAnalyticsJob)
	}
	_, running := q.pending[service]
	q.pending[service] = job
	if running {
		return
	}
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := s.reconcileStaticAnalytics(ctx, job)
			cancel()
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				s.log.Debug("static analytics not connected", "org", org, "service", service)
			}
			q.mu.Lock()
			if q.pending[service] == job {
				delete(q.pending, service)
				q.mu.Unlock()
				return
			}
			job = q.pending[service]
			q.mu.Unlock()
		}
	}()
}

func (s *server) reconcileStaticAnalytics(ctx context.Context, j *staticAnalyticsJob) error {
	os := s.d.Store.Org(j.org)
	svc, err := os.Service(ctx, j.service)
	if err != nil {
		return err
	}
	if svc.Kind != core.ServiceKindStatic || svc.Deleting {
		return nil
	}
	env, err := productionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		return err
	}
	var auto *bool
	short := false
	if cfg := svc.Static; cfg != nil {
		auto = cfg.AutoEvumi
		short = cfg.ExpiresAt != nil && !cfg.ExpiresAt.After(s.now().Add(24*time.Hour))
	}
	binding, err := os.AnalyticsBinding(ctx, svc.ID, env.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	disabled := auto != nil && !*auto
	if !svc.IsWeb() || disabled || (auto == nil && short) {
		if j.afterConnect || binding == nil {
			return nil
		}
		if !svc.IsWeb() {
			// Untrack requires a public service. Private routes are already withdrawn.
			return os.DeleteAnalyticsBinding(ctx, svc.ID, env.ID)
		}
		if auto == nil && binding.ConnectionID != "" {
			return nil
		}
		return s.d.Analytics.Untrack(ctx, j.org, j.user, svc.ID, env.ID, s.d.Routes)
	}
	if svc.Paused || svc.StaticExpired(s.now()) || !s.evumiAvailable(ctx, os) {
		return nil
	}
	if binding == nil {
		if j.afterConnect {
			return nil
		}
		caps, err := os.ProjectCapabilities(ctx, svc.ProjectID)
		if err != nil {
			return err
		}
		if !slices.Contains(caps, core.CapabilityAnalytics) {
			if !j.canEnableProject {
				return nil
			}
			if err := os.SetProjectCapability(ctx, svc.ProjectID, core.CapabilityAnalytics, true, j.user, s.now()); err != nil {
				return err
			}
			if err := audit.Record(ctx, os, j.user, "project.capability", "project:"+svc.ProjectID, map[string]any{"name": core.CapabilityAnalytics, "enabled": true, "automatic": true}); err != nil {
				return err
			}
		}
		return s.d.Analytics.Track(ctx, j.org, j.user, svc.ID, env.ID)
	}
	// Only fresh consent may start collection. A retained OAuth connection
	// with collection off can be a deliberate opt-out, even after a resume.
	if !j.afterConnect || binding.ConnectionID == "" || binding.CollectionMode == core.AnalyticsCollectionSelf || binding.CollectionMode == core.AnalyticsCollectionHost {
		return nil
	}
	domain, allowed, err := s.analyticsDomains(ctx, os, svc, env)
	if err != nil {
		return err
	}
	return s.d.Analytics.SetCollection(ctx, analytics.CollectionRequest{
		OrgID: j.org, UserID: j.user, ServiceID: svc.ID, EnvironmentID: env.ID, DataDomain: domain, AllowedDomains: allowed, Enabled: true,
	}, s.d.Routes)
}
