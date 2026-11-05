package analytics

import (
	"context"
	"net/http"
	"net/url"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
)

// RemoveProvider revokes the tokens of every connection of a provider at Evumi, then deletes the
// provider with its connections. Bindings of those connections are removed with them.
func (s *Service) RemoveProvider(ctx context.Context, orgID, userID, providerID string, routes Router) error {
	org := s.cfg.Store.Org(orgID)
	prov, err := org.AnalyticsProvider(ctx, providerID)
	if err != nil {
		return err
	}
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return err
	}
	var total, revoked int
	for i := range conns {
		if conns[i].ProviderID != providerID {
			continue
		}
		total++
		if s.revoke(ctx, orgID, &conns[i], prov) {
			revoked++
		}
	}
	if err := org.DeleteAnalyticsProvider(ctx, providerID); err != nil {
		return err
	}
	if err := audit.Record(ctx, org, userID, "analytics.provider_remove", "analytics_provider:"+providerID,
		map[string]any{"connections": total, "revoked": revoked}); err != nil {
		return err
	}
	// The removed bindings may have injected the script at the edge.
	return refreshRoutes(ctx, routes)
}

// DeleteConnection revokes a connection at Evumi and deletes it. Its bindings stay, unlinked, and
// report needs_connection. The result says whether Evumi confirmed the revocation; a connection
// Evumi did not confirm is still deleted here.
func (s *Service) DeleteConnection(ctx context.Context, orgID, userID, connID string, routes Router) (bool, error) {
	org := s.cfg.Store.Org(orgID)
	conn, err := org.AnalyticsConnection(ctx, connID)
	if err != nil {
		return false, err
	}
	prov, err := org.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return false, err
	}
	revoked := s.revoke(ctx, orgID, conn, prov)
	if err := org.DeleteAnalyticsConnection(ctx, connID); err != nil {
		return false, err
	}
	if err := audit.Record(ctx, org, userID, "analytics.disconnect", "analytics_connection:"+connID,
		map[string]any{"revoked": revoked}); err != nil {
		return false, err
	}
	// The unlinked bindings stopped collecting; edge drops the script with the next routes.
	return revoked, refreshRoutes(ctx, routes)
}

// revoke asks Evumi to revoke the connection's refresh token (RFC 7009). It reports whether Evumi
// confirmed; a missing endpoint or a failed call is false.
func (s *Service) revoke(ctx context.Context, orgID string, conn *core.AnalyticsConnection, prov *core.AnalyticsProvider) bool {
	meta, err := providerMetaOf(prov)
	if err != nil || meta.RevocationEndpoint == "" {
		return false
	}
	refresh, err := s.open(ctx, orgID, purposeRefresh, conn.ID, conn.RefreshCipher, conn.RefreshNonce)
	if err != nil {
		return false
	}
	status, _, err := s.clientPost(ctx, orgID, prov, meta.RevocationEndpoint, url.Values{
		"token":           {refresh},
		"token_type_hint": {"refresh_token"},
	})
	return err == nil && status == http.StatusOK
}
