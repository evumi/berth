package sqlite

import (
	"context"

	"github.com/evumi/berth/internal/panel/store"
)

// Deployment rows are never deleted, so RetainedImages must not rank them all.
//
// retainedRunningImages finds the deployments that are live or in progress, and those with an
// instance still up. No index leads with status, so the first half remains one plain scan.
const retainedRunningImages = `SELECT image FROM deployments
		WHERE image != '' AND status NOT IN ('failed','rolled_back','superseded','cancelled')
	UNION SELECT d.image FROM instances i JOIN deployments d ON d.org_id = i.org_id AND d.id = i.deployment_id
		WHERE d.image != '' AND i.state IN ('starting','healthy','draining')`

// The rollback targets are read newest first from deployments_org, a few per service and
// environment. PostgreSQL needs LATERAL to do that; SQLite does not have it.
const (
	retainedScopes = `SELECT d.image FROM services s
		JOIN environments e ON e.org_id = s.org_id AND e.project_id = s.project_id `
	retainedNewest = ` FROM deployments
		WHERE org_id = s.org_id AND service_id = s.id AND environment_id = e.id AND status = 'superseded' AND image != ''
		ORDER BY created_at DESC, rowid DESC LIMIT ?`
	retainedRollbackImages   = retainedScopes + `JOIN deployments d ON d.id IN (SELECT id` + retainedNewest + `)`
	retainedRollbackImagesPG = retainedScopes + `CROSS JOIN LATERAL (SELECT image` + retainedNewest + `) d`
)

func (s *systemStore) RetainedImages(ctx context.Context, keep int) ([]string, error) {
	rollback := retainedRollbackImages
	if s.d.pg {
		rollback = retainedRollbackImagesPG
	}
	rows, err := s.d.q.QueryContext(ctx, retainedRunningImages+` UNION `+rollback+` ORDER BY image`, max(keep, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var img string
		if err := rows.Scan(&img); err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, rows.Err()
}

func (s *systemStore) VolumeScopes(ctx context.Context) ([]store.DeployScope, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT s.org_id, s.id, e.id FROM services s
		JOIN environments e ON e.org_id = s.org_id AND e.project_id = s.project_id
		WHERE s.deleting_at = 0 AND e.status NOT IN ('deleted','archiving','archived')
		ORDER BY s.org_id, s.id, e.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DeployScope
	for rows.Next() {
		var sc store.DeployScope
		if err := rows.Scan(&sc.OrgID, &sc.ServiceID, &sc.EnvironmentID); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
