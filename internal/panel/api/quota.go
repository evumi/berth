package api

import (
	"context"
	"errors"

	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *server) quotaChecker() quotapkg.Checker {
	c := quotapkg.Checker{Defaults: s.d.DefaultQuotas}
	if s.d.Capacity != nil {
		c.Capacity = s.d.Capacity.Defaults
	}
	return c
}

// lockQuota serializes an org's quota check with the insert it guards (service create,
// database create, compose/template import), so concurrent creates cannot all pass a check
// against the same count. Call the result once the rows are committed.
func lockQuota(orgID string) func() { return quotapkg.Lock(orgID) }

// quotaError turns a quota violation into the API error with its explanation.
func quotaError(err error) error {
	var qe *quotapkg.Error
	if errors.As(err, &qe) {
		return quota(qe.Msg)
	}
	return err
}

// checkDeployQuota runs before a deployment is queued (create, rollback, redeploys).
func (s *server) checkDeployQuota(ctx context.Context, os store.OrgStore, serviceID string) error {
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	return quotaError(s.quotaChecker().CheckDeployment(ctx, os, svc))
}
