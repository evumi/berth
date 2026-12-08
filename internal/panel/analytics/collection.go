package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Router re-renders and pushes edge routes; the analytics profile of a host is part of them.
type Router interface {
	RefreshRoutes(ctx context.Context) error
}

var (
	ErrAlreadyCollecting = errors.New("analytics_already_collecting")
	ErrScopeRequired     = errors.New("analytics_scope_required")
	ErrSiteConflict      = errors.New("analytics_site_conflict")
	// ErrSiteDomain: the site is not the one for the service's domain.
	ErrSiteDomain = errors.New("analytics_site_domain")
)

const (
	collectionIdle    = "idle"
	collectionPending = "pending"
	collectionActive  = "active"
	collectionFailed  = "failed"
)

// CollectionRequest turns Berth's collection on or off for a service's production environment.
// DataDomain and AllowedDomains name the service's eligible production domains decided by the panel.
type CollectionRequest struct {
	OrgID          string
	UserID         string
	ServiceID      string
	EnvironmentID  string
	DataDomain     string
	AllowedDomains []string
	// Timezone (IANA, validated) is used only when Berth creates the site.
	Timezone string
	Enabled  bool
}

// SetCollection turns collection on or off. Turning it on creates or reuses the Evumi site for the
// data domain and then adds the script to the edge. Each step can be repeated: a step that failed
// leaves the binding pending, and ReconcileCollections finishes it later. routes is refreshed
// whenever the edge profile of the host changes.
func (s *Service) SetCollection(ctx context.Context, req CollectionRequest, routes Router) error {
	s.collect.Lock()
	defer s.collect.Unlock()
	org := s.cfg.Store.Org(req.OrgID)
	b, err := tracked(ctx, org, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return err
	}
	action := "analytics.collection_disable"
	if req.Enabled {
		action = "analytics.collection_enable"
		err = s.enableCollection(ctx, org, req, b, routes)
	} else {
		err = s.disableCollection(ctx, org, b, routes)
	}
	if err != nil {
		return err
	}
	return audit.Record(ctx, org, req.UserID, action, "analytics_binding:"+req.ServiceID, nil)
}

func (s *Service) disableCollection(ctx context.Context, org store.OrgStore, b *core.AnalyticsBinding, routes Router) error {
	if b == nil || (b.CollectionMode == core.AnalyticsCollectionOff && (b.CollectionState == "" || b.CollectionState == collectionIdle)) {
		return nil
	}
	wasHost := b.CollectionMode == core.AnalyticsCollectionHost
	setCollection(b, core.AnalyticsCollectionOff, collectionIdle, "", s.now())
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return err
	}
	if wasHost {
		return refreshRoutes(ctx, routes)
	}
	return nil
}

func (s *Service) enableCollection(ctx context.Context, org store.OrgStore, req CollectionRequest, b *core.AnalyticsBinding, routes Router) error {
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return err
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		return ErrNotBound
	}
	if b != nil && b.CollectionMode == core.AnalyticsCollectionHost && b.CollectionState == collectionActive {
		return nil
	}
	if b == nil || b.CollectionMode != core.AnalyticsCollectionHost {
		collecting, err := s.siteAlreadyCollecting(ctx, org, req, conn, b)
		if err != nil {
			return err
		}
		if collecting {
			nb := bindingOrNew(b, req)
			setCollection(nb, core.AnalyticsCollectionSelf, collectionIdle, "", s.now())
			if err := org.PutAnalyticsBinding(ctx, nb); err != nil {
				return err
			}
			return ErrAlreadyCollecting
		}
	}
	if (b == nil || b.SiteID == "") && !hasScope(conn.Scopes, scopeSites) {
		return ErrScopeRequired
	}
	domains := effectiveDomains(req.DataDomain, req.AllowedDomains)
	if b != nil && b.SiteID != "" {
		if len(domains) == 0 {
			return ErrSiteDomain
		}
		prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
		if err != nil {
			return err
		}
		meta, err := providerMetaOf(prov)
		if err != nil {
			return err
		}
		access, err := s.token(ctx, req.OrgID, conn.ID, false)
		if err != nil {
			return err
		}
		grant, err := s.fetchGrant(ctx, prov, meta, access)
		if err != nil {
			return err
		}
		if grant.InstanceID != prov.InstanceID {
			return ErrProviderUnavailable
		}
		// Check directly against the live grant (never falling back to b.SiteDomain when empty).
		matched := false
		for _, d := range domains {
			if site, ok := pickSite(grant.Sites, d); ok && site.ID == b.SiteID {
				matched = true
				break
			}
		}
		if !matched {
			return ErrSiteDomain
		}
	}
	nb := bindingOrNew(b, req)
	nb.ConnectionID = conn.ID
	if nb.SiteID == "" {
		nb.SiteDomain = normalizeDomainName(req.DataDomain)
		if len(domains) > 0 && (nb.SiteDomain == "" || !slices.Contains(domains, nb.SiteDomain)) {
			nb.SiteDomain = domains[0]
		}
		nb.SiteTimezone = req.Timezone
	}
	setCollection(nb, nb.CollectionMode, collectionPending, "", s.now())
	if err := org.PutAnalyticsBinding(ctx, nb); err != nil {
		return err
	}
	return s.reconcileCollection(ctx, org, nb, routes)
}

// siteAlreadyCollecting reports whether the bound production site already receives data from a
// tracker the site installed itself. A binding in host mode is Berth's own script, so it is not
// counted.
func (s *Service) siteAlreadyCollecting(ctx context.Context, org store.OrgStore, req CollectionRequest, conn *core.AnalyticsConnection, b *core.AnalyticsBinding) (bool, error) {
	if b == nil || b.SiteID == "" || b.ConnectionID != conn.ID {
		return false, nil
	}
	prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return false, err
	}
	// An unknown status may hide a site that collects by itself; injecting then would count every
	// visit twice, so the enable waits until Evumi answers.
	switch s.dataStatus(ctx, req.OrgID, conn, prov, b.SiteID) {
	case dataStatusReceiving:
		return true, nil
	case "":
		return false, fmt.Errorf("analytics data status unknown: %w", ErrProviderUnavailable)
	}
	return false, nil
}

// ReconcileCollections finishes the pending collection bindings of every organization. It is the
// background path for enables whose request ended before every step completed.
func (s *Service) ReconcileCollections(ctx context.Context, routes Router) error {
	s.collect.Lock()
	defer s.collect.Unlock()
	orgs, err := s.cfg.Store.System().ListOrgs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range orgs {
		org := s.cfg.Store.Org(o.ID)
		bs, err := org.AnalyticsBindings(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for i := range bs {
			if bs[i].CollectionState != collectionPending {
				continue
			}
			if err := s.reconcileCollection(ctx, org, &bs[i], routes); err != nil && !permanentCollectionError(err) {
				errs = append(errs, fmt.Errorf("collection of service %s: %w", bs[i].ServiceID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// reconcileCollection runs the steps of turning collection on for a pending binding. The site is
// created with an external reference, so repeating the call finds the site an earlier attempt made.
// A permanent failure is stored on the binding and returned; a transient one leaves it pending.
func (s *Service) reconcileCollection(ctx context.Context, org store.OrgStore, b *core.AnalyticsBinding, routes Router) error {
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return err
	}
	conn := activeConnection(b, conns)
	if conn == nil {
		return failCollection(ctx, org, b, ErrNotBound)
	}
	if b.SiteID == "" && !hasScope(conn.Scopes, scopeSites) {
		return failCollection(ctx, org, b, ErrScopeRequired)
	}
	prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return err
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return err
	}
	var site evumiSite
	if b.SiteID != "" {
		access, err := s.token(ctx, b.OrgID, conn.ID, false)
		if err != nil {
			return failCollection(ctx, org, b, err)
		}
		grant, err := s.fetchGrant(ctx, prov, meta, access)
		if err != nil {
			return err
		}
		if grant.InstanceID != prov.InstanceID {
			return ErrProviderUnavailable
		}
		granted, ok := grantSiteByID(grant.Sites, b.SiteID)
		if !ok {
			return failCollection(ctx, org, b, ErrNotBound)
		}
		site = evumiSite{ID: granted.ID, Domain: granted.Domain}
	} else {
		site, err = s.ensureSite(ctx, conn, prov, meta, b)
		if err != nil {
			return failCollection(ctx, org, b, err)
		}
	}
	b.ConnectionID = conn.ID
	b.SiteID = site.ID
	if site.Domain != "" {
		b.SiteDomain = site.Domain
	}
	setCollection(b, core.AnalyticsCollectionHost, collectionPending, "", s.now())
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return err
	}
	if err := refreshRoutes(ctx, routes); err != nil {
		return err
	}
	setCollection(b, core.AnalyticsCollectionHost, collectionActive, "", s.now())
	return org.PutAnalyticsBinding(ctx, b)
}

type evumiSite struct {
	ID     string `json:"id"`
	Domain string `json:"domain"`
}

// ensureSite returns the Evumi site for the binding's data domain, creating it on first use.
func (s *Service) ensureSite(ctx context.Context, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider, meta providerMeta, b *core.AnalyticsBinding) (evumiSite, error) {
	in := map[string]string{
		"domain":      b.SiteDomain,
		"externalRef": "berth:" + b.OrgID + ":" + b.ServiceID,
	}
	if b.SiteTimezone != "" {
		in["timezone"] = b.SiteTimezone
	}
	body, err := json.Marshal(in)
	if err != nil {
		return evumiSite{}, err
	}
	resp, err := s.call(ctx, b.OrgID, conn, prov, http.MethodPost, meta.SDKBase+"/sites", body)
	if err != nil {
		return evumiSite{}, err
	}
	switch resp.Status {
	case http.StatusOK, http.StatusCreated:
	case http.StatusForbidden:
		return evumiSite{}, ErrScopeRequired
	case http.StatusConflict:
		return evumiSite{}, ErrSiteConflict
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return evumiSite{}, fmt.Errorf("evumi site request: %w", core.ErrInvalid)
	default:
		return evumiSite{}, fmt.Errorf("evumi site request: status %d: %w", resp.Status, ErrProviderUnavailable)
	}
	var site evumiSite
	if err := json.Unmarshal(resp.Body, &site); err != nil || site.ID == "" {
		return evumiSite{}, fmt.Errorf("evumi site response: %w", ErrProviderUnavailable)
	}
	return site, nil
}

// failCollection records a permanent failure on the binding. A transient error is returned as is,
// so the binding stays pending and is retried.
func failCollection(ctx context.Context, org store.OrgStore, b *core.AnalyticsBinding, cause error) error {
	if !permanentCollectionError(cause) {
		return cause
	}
	setCollection(b, b.CollectionMode, collectionFailed, collectionProblemCode(cause), time.Time{})
	b.UpdatedAt = time.Now().UTC()
	if err := org.PutAnalyticsBinding(ctx, b); err != nil {
		return err
	}
	return cause
}

func collectionProblemCode(err error) string {
	switch {
	case errors.Is(err, ErrScopeRequired):
		return "analytics_scope_required"
	case errors.Is(err, ErrSiteConflict):
		return "analytics_site_conflict"
	case errors.Is(err, ErrNotBound):
		return "analytics_not_bound"
	case errors.Is(err, ErrReauthRequired):
		return "analytics_reauth_required"
	}
	return "analytics_site_invalid"
}

func permanentCollectionError(err error) bool {
	for _, p := range []error{ErrNotBound, ErrReauthRequired, ErrScopeRequired, ErrSiteConflict, core.ErrInvalid} {
		if errors.Is(err, p) {
			return true
		}
	}
	return false
}

func refreshRoutes(ctx context.Context, routes Router) error {
	if routes == nil {
		return nil
	}
	if err := routes.RefreshRoutes(ctx); err != nil {
		return fmt.Errorf("refresh routes: %w", err)
	}
	return nil
}

// bindingOrNew returns the binding of the request's environment, or a new one with collection off.
func bindingOrNew(b *core.AnalyticsBinding, req CollectionRequest) *core.AnalyticsBinding {
	if b != nil {
		return b
	}
	return &core.AnalyticsBinding{
		ID:              ids.New(ids.AnalyticsBinding),
		OrgID:           req.OrgID,
		ServiceID:       req.ServiceID,
		EnvironmentID:   req.EnvironmentID,
		CollectionMode:  core.AnalyticsCollectionOff,
		CollectionState: collectionIdle,
		CreatedBy:       req.UserID,
	}
}

func setCollection(b *core.AnalyticsBinding, mode, state, problem string, now time.Time) {
	b.CollectionMode, b.CollectionState, b.CollectionProblem = mode, state, problem
	if !now.IsZero() {
		b.UpdatedAt = now
	}
}

func hasScope(scopes, want string) bool {
	return slices.Contains(strings.Fields(scopes), want)
}
